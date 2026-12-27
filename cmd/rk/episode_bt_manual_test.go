package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// These tests drive the real Runner through its seams (fake adapter/policy/
// verifier, real SQLite registry). They replace the old command-level tests
// that built their own Prowlarr/qB clients and called bt.MaterializeWithOptions.

type manualFakePolicy struct {
	cfg    rules.DownloadRules
	denied bool
	noBT   bool
}

func (p *manualFakePolicy) DownloadConfig() rules.DownloadRules          { return p.cfg.Effective() }
func (p *manualFakePolicy) CurrentPolicy() (rules.DownloadPolicy, error) { return p, nil }
func (p *manualFakePolicy) RouteFor(*registry.Title, bool, rules.RouteMode) rules.RouteDecision {
	if p.denied {
		return rules.RouteDecision{Action: rules.ActionStream, Download: false}
	}
	kinds := []string{rules.SourceKindBT}
	if p.noBT {
		kinds = []string{"pan"}
	}
	return rules.RouteDecision{Action: rules.ActionDownload, Download: true, DownloadKinds: kinds, TargetQuality: "1080p"}
}

type manualFakeAdapter struct {
	mu                                                      sync.Mutex
	search, submit, inspect, files, hydrate, cancel, delete int
	candidates                                              []download.Candidate
	states                                                  map[string]download.ExternalState
	fileMap                                                 map[string][]download.ExternalFile
	complete                                                bool
}

func (a *manualFakeAdapter) Kind() string       { return "bt" }
func (a *manualFakeAdapter) InstanceID() string { return "fake-bt" }
func (a *manualFakeAdapter) Capabilities() download.Capabilities {
	return download.Capabilities{Search: true, Hydrate: true, Submit: true, Inspect: true, ListFiles: true}
}
func (a *manualFakeAdapter) Search(context.Context, download.SearchQuery) ([]download.Candidate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.search++
	return append([]download.Candidate(nil), a.candidates...), nil
}
func (a *manualFakeAdapter) Hydrate(_ context.Context, c *download.Candidate) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hydrate++
	return nil
}
func (a *manualFakeAdapter) Submit(_ context.Context, r download.SubmitRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.submit++
	state, found := a.states[r.Handle.ID]
	if !found && a.complete {
		state = download.ExternalState{
			Handle: r.Handle, State: "uploading", SavePath: r.SavePath, Category: r.Category,
			Size: 17, Downloaded: 17, Progress: 1, Complete: true,
		}
		found = true
	}
	if found {
		state.Tags = append([]string(nil), r.Tags...)
		a.states[r.Handle.ID] = state
	}
	return nil
}
func (a *manualFakeAdapter) Inspect(_ context.Context, h download.ExternalHandle) (download.ExternalState, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inspect++
	if a.submit == 0 {
		return download.ExternalState{}, false, nil
	}
	state, ok := a.states[h.ID]
	if ok {
		state.Handle = h
	}
	return state, ok, nil
}
func (a *manualFakeAdapter) ListFiles(_ context.Context, h download.ExternalHandle) ([]download.ExternalFile, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.files++
	return append([]download.ExternalFile(nil), a.fileMap[h.ID]...), nil
}
func (a *manualFakeAdapter) Cancel(context.Context, download.ExternalHandle) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancel++
	return nil
}
func (a *manualFakeAdapter) Delete(context.Context, download.ExternalHandle) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.delete++
	return nil
}
func (a *manualFakeAdapter) counts() (int, int, int, int, int, int, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.search, a.submit, a.inspect, a.files, a.hydrate, a.cancel, a.delete
}
func (a *manualFakeAdapter) setState(state download.ExternalState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.states[state.Handle.ID] = state
}

type manualFakeCapacity struct{ sufficient bool }

func (c manualFakeCapacity) Check(_ context.Context, path string, p download.CapacityPolicy) (download.CapacityResult, error) {
	return download.CapacityResult{Path: path, Sufficient: c.sufficient, RequiredBytes: p.RequiredFreeBytes, FreeBytes: 1 << 40}, nil
}

type manualFakeVerifier struct{}

func (manualFakeVerifier) Verify(_ context.Context, path string, _ download.VerifyPolicy) (download.Verification, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return download.Verification{}, err
	}
	sum := sha256.Sum256(raw)
	digest, bytes := hex.EncodeToString(sum[:]), int64(len(raw))
	return download.Verification{
		Complete: true, Width: 1920, Height: 1080, Duration: 45 * time.Minute,
		VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1, Bytes: bytes, SHA256: digest,
	}, nil
}

type manualFakeLocks struct{}

func (manualFakeLocks) LockWork(context.Context, string) (func(), error) { return func() {}, nil }
func (manualFakeLocks) LockScheduler(context.Context) (func(), error)    { return func() {}, nil }
func (manualFakeLocks) LockLibrary(context.Context) (func(), error)      { return func() {}, nil }

type manualFakeScan struct{}

func (manualFakeScan) Notify(context.Context, string) error { return nil }

type manualTestStack struct {
	rt        *manualBTRuntime
	st        *store.Store
	adapter   *manualFakeAdapter
	policy    *manualFakePolicy
	capacity  *manualFakeCapacity
	hash      string
	source    string
	mediaRoot string
	ctx       context.Context
}

func newManualTestStack(t *testing.T) *manualTestStack {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	mediaRoot := filepath.Join(root, "media")
	savePath := filepath.Join(root, "qb")
	privateDir := filepath.Join(root, "private")
	stagingDir := filepath.Join(root, "staging")
	lockDir := filepath.Join(root, "locks")
	for _, dir := range []string{mediaRoot, savePath, privateDir, stagingDir, lockDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	year := 2024
	runtime := 45
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID: 101, MediaType: "tv", NameEN: manualStrPtr("Fake Show"), Year: &year,
		State: registry.StateAvailable,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 101, Season: 1, Episode: 1, AirDate: manualStrPtr("20200101"), RuntimeMinutes: &runtime,
	}); err != nil {
		t.Fatal(err)
	}

	sourceBytes := []byte("manual-bt-exact-source-bytes")
	sourceName := "Fake.Show.S01E01.1080p.WEB-DL.mkv"
	source := filepath.Join(savePath, sourceName)
	if err := os.WriteFile(source, sourceBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	payload := []byte(fmt.Sprintf("d4:infod6:lengthi%de4:name%d:%s12:piece lengthi16384e6:pieces20:01234567890123456789ee", len(sourceBytes), len(sourceName), sourceName))
	manualTestHash, err := bt.InfoHashV1(payload)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	adapter := &manualFakeAdapter{
		states: map[string]download.ExternalState{},
		fileMap: map[string][]download.ExternalFile{
			manualTestHash: {{Index: 0, Name: sourceName, Size: int64(len(sourceBytes)), Progress: 1, Priority: 1}},
		},
	}
	adapter.candidates = []download.Candidate{{
		Title: "Fake Show S01E01 1080p WEB-DL", Indexer: "fake", MediaType: "tv", Quality: "1080p",
		Size: int64(len(sourceBytes)), Seeders: 20, ExternalID: manualTestHash,
		PayloadKind: "torrent", Payload: payload, PayloadSHA256: hex.EncodeToString(sum[:]),
	}}
	adapter.complete = true
	adapter.setState(download.ExternalState{
		Handle: download.ExternalHandle{InstanceID: "fake-bt", ID: manualTestHash},
		State:  "uploading", SavePath: savePath, Category: "rk-tv", Progress: 1, Complete: true,
		Size: int64(len(sourceBytes)), Downloaded: int64(len(sourceBytes)),
	})

	policy := &manualFakePolicy{cfg: rules.DownloadRules{Kinds: []string{"bt"}}}
	capacity := &manualFakeCapacity{sufficient: true}
	runner, err := download.New(download.Config{
		Policy: policy, Store: st, Adapter: adapter,
		Capacity: capacity, Verifier: manualFakeVerifier{},
		Locks: manualFakeLocks{}, ScanNotifier: manualFakeScan{},
		MediaRoot: mediaRoot, PrivateDir: privateDir, StagingDir: stagingDir, LockDir: lockDir,
		SavePath: savePath, Category: "rk-tv", AdapterKind: "bt", AdapterInstanceID: "fake-bt",
	})
	if err != nil {
		t.Fatal(err)
	}
	rt := &manualBTRuntime{
		st: st, runner: runner, closeFn: func() {},
		wiring: downloadWiringResult{InstanceID: "fake-bt", SavePath: savePath, Category: "rk-tv"},
	}
	stack := &manualTestStack{rt: rt, st: st, adapter: adapter, policy: policy, capacity: capacity, hash: manualTestHash, source: source, mediaRoot: mediaRoot, ctx: ctx}
	old := manualBTRuntimeResolver
	manualBTRuntimeResolver = func(*globalOptions, *episodeFetchOptions) (*manualBTRuntime, error) { return rt, nil }
	t.Cleanup(func() { manualBTRuntimeResolver = old })
	return stack
}

func manualStrPtr(value string) *string { return &value }
func manualIntPtr(value int) *int       { return &value }

func manualOpts() *episodeFetchOptions {
	return &episodeFetchOptions{
		tmdbID: 101, season: 1, seasonSet: true, episodes: "1", mediaType: "tv",
		poll: time.Millisecond, timeout: 30 * time.Second,
	}
}

func TestManualBTFetchCreatesOneManualJobWithoutSearch(t *testing.T) {
	s := newManualTestStack(t)
	first, err := fetchBTEpisodes(s.ctx, &globalOptions{}, manualOpts())
	if err != nil {
		t.Fatal(err)
	}
	if first.JobID <= 0 || first.Authorization != "manual" || first.State != "requested" || first.TargetQuality != "1080p" {
		t.Fatalf("result = %+v", first)
	}
	second, err := fetchBTEpisodes(s.ctx, &globalOptions{}, manualOpts())
	if err != nil {
		t.Fatal(err)
	}
	if second.JobID != first.JobID {
		t.Fatalf("duplicate command created job %d, want %d", second.JobID, first.JobID)
	}
	jobs, err := s.st.ListJobs(s.ctx, store.JobFilter{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v err=%v, want one", jobs, err)
	}
	if jobs[0].Authorization != registry.JobAuthorizationManual || jobs[0].IntentID != nil {
		t.Fatalf("job = %+v, want manual with no intent", jobs[0])
	}
	search, submit, inspect, files, hydrate, cancel, deleteCount := s.adapter.counts()
	if search != 0 || submit != 0 || inspect != 0 || files != 0 || hydrate != 0 || cancel != 0 || deleteCount != 0 {
		t.Fatalf("non-wait command touched adapter: %d/%d/%d/%d/%d/%d/%d",
			search, submit, inspect, files, hydrate, cancel, deleteCount)
	}
}

func TestManualBTFetchGatesBlockBeforeSubmit(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(*manualTestStack)
		wantInErr string
	}{
		{"route_denied", func(s *manualTestStack) { s.policy.denied = true }, "route permission denied"},
		{"bt_not_allowed", func(s *manualTestStack) { s.policy.noBT = true }, "route permission denied"},
		{"withdrawal", func(s *manualTestStack) {
			if _, _, err := s.st.AddWithdrawal(s.ctx, registry.Withdrawal{TMDBID: 101, Scope: "episode", Season: manualIntPtr(1), Episode: manualIntPtr(1)}); err != nil {
				t.Fatal(err)
			}
		}, "withdrawal"},
		{"exclusion", func(s *manualTestStack) {
			if _, _, err := s.st.AddExclusion(s.ctx, registry.LocalSaveExclusion{TMDBID: 101, MediaType: "tv", Season: manualIntPtr(1), Episode: manualIntPtr(1), Reason: "owner"}); err != nil {
				t.Fatal(err)
			}
		}, "exclusion"},
		{"local_file", func(s *manualTestStack) {
			path := filepath.Join(s.mediaRoot, "tv", "Fake Show (2024)", "Fake Show S01E01.1080p.mkv")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("exists"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "local media"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newManualTestStack(t)
			tc.setup(s)
			_, err := fetchBTEpisodes(s.ctx, &globalOptions{}, manualOpts())
			if err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantInErr)
			}
			jobs, _ := s.st.ListJobs(s.ctx, store.JobFilter{})
			if len(jobs) != 0 {
				t.Fatalf("jobs = %+v, want none", jobs)
			}
			search, submit, _, _, _, _, _ := s.adapter.counts()
			if search != 0 || submit != 0 {
				t.Fatalf("search=%d submit=%d, want zero", search, submit)
			}
		})
	}
}

func TestManualBTFetchCapacityBlocksBeforeSubmit(t *testing.T) {
	s := newManualTestStack(t)
	s.capacity.sufficient = false
	opts := manualOpts()
	opts.wait = true
	opts.timeout = 120 * time.Millisecond
	result, err := fetchBTEpisodes(s.ctx, &globalOptions{}, opts)
	if err != nil {
		t.Fatalf("capacity wait should not fail the command: %v", err)
	}
	if result.JobID == 0 || result.Timeout != true {
		t.Fatalf("result = %+v, want a timeout with a job id", result)
	}
	_, submit, _, _, _, _, _ := s.adapter.counts()
	if submit != 0 {
		t.Fatalf("submit=%d, want zero under insufficient capacity", submit)
	}
}

func TestManualBTFetchWaitAdvancesOnlyTargetAndPublishes(t *testing.T) {
	s := newManualTestStack(t)
	// An unrelated lower-id intent job must not be advanced by --wait.
	unrelated, err := s.st.CreateJob(s.ctx, registry.DownloadJob{
		TMDBID: 101, MediaType: "tv", Season: manualIntPtr(1), Episode: manualIntPtr(2),
		TargetQuality: "720p", State: registry.JobRequested,
		Authorization: registry.JobAuthorizationIntent, IntentID: int64PtrCLI(1), IntentRevision: int64PtrCLI(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := manualOpts()
	opts.wait = true
	result, err := fetchBTEpisodes(s.ctx, &globalOptions{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != "completed" || result.Timeout {
		t.Fatalf("result = %+v, want completed", result)
	}
	other, err := s.st.GetJob(s.ctx, unrelated.ID)
	if err != nil || other.State != registry.JobRequested {
		t.Fatalf("unrelated job changed: %+v err=%v", other, err)
	}
	if len(result.Artifacts) != 1 || result.Artifacts[0].TaskID != result.JobID || result.Artifacts[0].Bytes <= 0 || result.Artifacts[0].Format == "" {
		t.Fatalf("artifacts = %+v, want one registered artifact with provenance", result.Artifacts)
	}
	if len(result.Ingests) == 0 || len(result.Attempts) == 0 {
		t.Fatalf("evidence missing: attempts=%+v ingests=%+v", result.Attempts, result.Ingests)
	}
	if _, err := os.Stat(result.Artifacts[0].Path); err != nil {
		t.Fatalf("final artifact missing: %v", err)
	}
	search, submit, inspect, files, hydrate, cancel, deleteCount := s.adapter.counts()
	t.Logf("fake adapter counts search/submit/inspect/files/hydrate/cancel/delete = %d/%d/%d/%d/%d/%d/%d",
		search, submit, inspect, files, hydrate, cancel, deleteCount)
	if search < 1 || submit < 1 || inspect < 1 || files < 1 || hydrate < 1 || cancel != 0 || deleteCount != 0 {
		t.Fatalf("counts = %d/%d/%d/%d/%d/%d/%d", search, submit, inspect, files, hydrate, cancel, deleteCount)
	}
}

func TestManualBTFetchTimeoutKeepsJobAndQBState(t *testing.T) {
	s := newManualTestStack(t)
	s.adapter.complete = false
	s.adapter.setState(download.ExternalState{
		Handle: download.ExternalHandle{InstanceID: "fake-bt", ID: s.hash},
		State:  "downloading", SavePath: s.rt.wiring.SavePath, Category: "rk-tv",
		Progress: 0.5, Complete: false,
	})
	// Get the job into the downloader-visible state first, so the timeout
	// assertion proves that an existing qB task survives untouched.
	created, err := fetchBTEpisodes(s.ctx, &globalOptions{}, manualOpts())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		job, _, stepErr := s.rt.runner.AdvanceJob(s.ctx, created.JobID)
		if stepErr != nil {
			t.Fatalf("prepare downloading state: %v", stepErr)
		}
		if job.State == "downloading" {
			break
		}
	}
	opts := manualOpts()
	opts.wait = true
	opts.timeout = 60 * time.Millisecond
	result, err := fetchBTEpisodes(s.ctx, &globalOptions{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Timeout || result.JobID == 0 || result.State == "" {
		t.Fatalf("result = %+v, want timeout with job id/state", result)
	}
	job, err := s.st.GetJob(s.ctx, result.JobID)
	if err != nil || job.State == registry.JobCompleted {
		t.Fatalf("job after timeout = %+v err=%v", job, err)
	}
	_, submit, _, _, _, cancel, deleteCount := s.adapter.counts()
	if submit == 0 || cancel != 0 || deleteCount != 0 {
		t.Fatalf("submit=%d cancel=%d delete=%d", submit, cancel, deleteCount)
	}
}

func TestManualBTFetchDryRunCreatesNothing(t *testing.T) {
	s := newManualTestStack(t)
	opts := manualOpts()
	opts.dryRun = true
	result, err := fetchBTEpisodes(s.ctx, &globalOptions{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.JobID != 0 || result.Authorization != "manual" || result.TargetQuality != "1080p" {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Candidates) != 1 || !result.Candidates[0].Eligible {
		t.Fatalf("candidates = %+v", result.Candidates)
	}
	jobs, _ := s.st.ListJobs(s.ctx, store.JobFilter{})
	if len(jobs) != 0 {
		t.Fatalf("jobs = %+v, want none", jobs)
	}
	search, submit, _, _, _, _, _ := s.adapter.counts()
	if search != 1 || submit != 0 {
		t.Fatalf("search=%d submit=%d, want 1/0", search, submit)
	}
}

func TestManualBTFetchJSONAndHumanOutput(t *testing.T) {
	s := newManualTestStack(t)
	result, err := fetchBTEpisodes(s.ctx, &globalOptions{}, manualOpts())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := captureMainStdout(t, func() error { return printBTFetchResult(result, true) })
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(doc), &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"job_id", "authorization", "state", "target_quality", "tmdb_id", "season", "episode"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("JSON missing %q: %s", key, doc)
		}
	}
	if decoded["authorization"] != "manual" {
		t.Errorf("authorization = %v", decoded["authorization"])
	}
	text, err := captureMainStdout(t, func() error { return printBTFetchResult(result, false) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "authorization=manual") || !strings.Contains(text, "retained for seeding") {
		t.Fatalf("human output missing authorization/seeding hint: %s", text)
	}
}

func TestManualBTCommandHasNoSecondExternalPath(t *testing.T) {
	for _, name := range []string{"episode.go", "episode_bt_manual.go"} {
		body, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{
			"bt.NewProwlarr(", "bt.NewQB(", "qb.Wait(", "bt.MaterializeWithOptions(",
			"addBTRelease(", "addBTMagnet(", "addBTTorrentFile(",
		} {
			if strings.Contains(string(body), forbidden) {
				t.Errorf("%s still contains %q", name, forbidden)
			}
		}
	}
}

func TestManualBTBatchIsOneExplicitSnapshot(t *testing.T) {
	for _, spec := range []string{"all", "1,1-3,3,4,5"} {
		t.Run(spec, func(t *testing.T) {
			s := newManualTestStack(t)
			add := func(ep int, date string) {
				if err := s.st.UpsertEpisode(s.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: ep, AirDate: &date, RuntimeMinutes: manualIntPtr(45)}); err != nil {
					t.Fatal(err)
				}
			}
			add(2, "20200101")
			add(3, "20990101")
			add(4, "20200101")
			_, _, err := s.st.AddExclusion(s.ctx, registry.LocalSaveExclusion{TMDBID: 101, MediaType: "tv", Season: manualIntPtr(1), Episode: manualIntPtr(4), Reason: "skip"})
			if err != nil {
				t.Fatal(err)
			}
			opts := manualOpts()
			opts.episodes = spec
			opts.dryRun = true
			preview, err := fetchBTEpisodes(s.ctx, &globalOptions{}, opts)
			if err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].Reasons[2] != "wrong_coordinates" {
				t.Fatalf("preview: %+v %v", preview, err)
			}
			if jobs, err := s.st.ListJobs(s.ctx, store.JobFilter{}); err != nil || len(jobs) > 0 {
				t.Fatal("preview created a job", err)
			}
			opts.dryRun = false
			result, err := fetchBTEpisodes(s.ctx, &globalOptions{}, opts)
			if err != nil {
				t.Fatal(err)
			}
			items := result.Episodes
			n := 4
			if spec != "all" {
				n++
			}
			if len(items) != n || items[0].JobID == 0 || items[1].JobID == 0 || items[0].JobID == items[1].JobID || items[2].SkipReason != "episode_unaired_or_unknown" || items[3].SkipReason != "exclusion" || n == 5 && items[4].SkipReason != "episode_unregistered" {
				t.Fatalf("batch decisions: %+v", items)
			}
			add(5, "20200101")
			if jobs, err := s.st.ListJobs(s.ctx, store.JobFilter{}); err != nil || len(jobs) != 2 || jobs[0].IntentID != nil || jobs[1].IntentID != nil {
				t.Fatalf("jobs=%+v err=%v", jobs, err)
			}
			if plans, err := s.st.ListSaveIntents(s.ctx, 101, true); err != nil || len(plans) != 0 {
				t.Fatalf("plans=%v err=%v", plans, err)
			}
			search, submit, _, _, _, _, _ := s.adapter.counts()
			if search != 1 || submit != 0 {
				t.Fatalf("search=%d submit=%d", search, submit)
			}
		})
	}
}

func TestManualBTUpgradeNeverExpandsAuthorization(t *testing.T) {
	s := newManualTestStack(t)
	for _, spec := range []string{"all", "1-1", "1-2", "1,2", "1,1"} {
		opts := manualOpts()
		opts.episodes, opts.upgrade = spec, "2160p"
		if err := validateManualBTOpts(opts); err == nil {
			t.Errorf("accepted upgrade with %q", spec)
		}
	}
	for _, source := range []string{"cms", "pan"} {
		opts := manualOpts()
		opts.source, opts.upgrade = source, "2160p"
		if source == "pan" {
			opts.episodes = ""
		}
		if err := runEpisodeFetch(s.ctx, nil, &globalOptions{}, opts); err == nil || !strings.Contains(err.Error(), "--upgrade") {
			t.Errorf("source %s accepted upgrade: %v", source, err)
		}
	}
	opts := manualOpts()
	opts.source, opts.upgrade = "pan", "2160p"
	if err := runEpisodeFetch(s.ctx, nil, &globalOptions{}, opts); !errors.Is(err, download.ErrAuthorization) {
		t.Fatalf("BT authorization expanded to a drive: %v", err)
	}
	opts = manualOpts()
	opts.upgrade = "2160p"
	result, err := fetchBTEpisodes(s.ctx, &globalOptions{}, opts)
	if err == nil || result == nil || result.SkipReason != "local_missing" || result.JobID != 0 {
		t.Fatalf("upgrade without existing video: %+v %v", result, err)
	}
	if jobs, err := s.st.ListJobs(s.ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatalf("unexpected job on missing video: %+v %v", jobs, err)
	}
}
