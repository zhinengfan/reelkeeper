package download

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type followFavoriteStore struct {
	Store
	intent registry.LocalSaveIntent
}

func (s *followFavoriteStore) ListSaveIntents(context.Context, int64, bool) ([]registry.LocalSaveIntent, error) {
	return []registry.LocalSaveIntent{s.intent}, nil
}
func (s *followFavoriteStore) GetSaveIntent(_ context.Context, id int64) (registry.LocalSaveIntent, error) {
	if id == s.intent.ID {
		return s.intent, nil
	}
	return s.Store.GetSaveIntent(context.Background(), id)
}

type fakePolicy struct {
	cfg       rules.DownloadRules
	decisions map[int64]rules.RouteDecision
}

func (p *fakePolicy) DownloadConfig() rules.DownloadRules          { return p.cfg.Effective() }
func (p *fakePolicy) CurrentPolicy() (rules.DownloadPolicy, error) { return p, nil }
func (p *fakePolicy) RouteFor(title *registry.Title, _ bool, _ rules.RouteMode) rules.RouteDecision {
	if decision, ok := p.decisions[title.TMDBID]; ok {
		return decision
	}
	return rules.RouteDecision{Action: rules.ActionDownload, TargetQuality: "1080p", RuleIndex: 0, Download: true, DownloadKinds: []string{rules.SourceKindBT}}
}

type fakeAdapter struct {
	mu                                                      sync.Mutex
	search, submit, inspect, files, hydrate, cancel, delete int
	candidates                                              []Candidate
	states                                                  map[string]ExternalState
	fileMap                                                 map[string][]ExternalFile
	submitErr                                               error
	inspectErr                                              error
	hydrateErr                                              error
	autoState                                               bool
	savePath, category                                      string
}

func newFakeAdapter() *fakeAdapter {
	return &fakeAdapter{states: map[string]ExternalState{}, fileMap: map[string][]ExternalFile{}}
}
func (a *fakeAdapter) Kind() string       { return "bt" }
func (a *fakeAdapter) InstanceID() string { return "fake-main" }
func (a *fakeAdapter) Capabilities() Capabilities {
	return Capabilities{Search: true, Hydrate: true, Submit: true, Inspect: true, ListFiles: true, Cancel: true, Delete: false, ExternalReuse: false}
}
func (a *fakeAdapter) Search(context.Context, SearchQuery) ([]Candidate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.search++
	return append([]Candidate(nil), a.candidates...), nil
}
func (a *fakeAdapter) Hydrate(_ context.Context, candidate *Candidate) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hydrate++
	if a.hydrateErr != nil {
		return a.hydrateErr
	}
	return normalizeHydratedCandidate(candidate)
}
func (a *fakeAdapter) Submit(_ context.Context, request SubmitRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.submit++
	state, found := a.states[request.Handle.ID]
	if !found && a.autoState && a.submitErr == nil {
		state = ExternalState{Handle: request.Handle, State: "uploading", SavePath: request.SavePath, Category: request.Category, Progress: 1, Complete: true, Size: int64(len(request.Payload)) + 1000, Downloaded: int64(len(request.Payload)) + 1000}
		found = true
	}
	if found {
		if len(state.Tags) == 0 {
			state.Tags = append([]string(nil), request.Tags...)
		}
		a.states[request.Handle.ID] = state
	}
	return a.submitErr
}
func (a *fakeAdapter) Inspect(_ context.Context, handle ExternalHandle) (ExternalState, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inspect++
	if a.inspectErr != nil {
		return ExternalState{}, false, a.inspectErr
	}
	if a.submit == 0 {
		return ExternalState{}, false, nil
	}
	state, ok := a.states[handle.ID]
	if !ok {
		return ExternalState{}, false, nil
	}
	state.Handle = handle
	return state, true, nil
}
func (a *fakeAdapter) ListFiles(_ context.Context, handle ExternalHandle) ([]ExternalFile, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.files++
	return append([]ExternalFile(nil), a.fileMap[handle.ID]...), nil
}
func (a *fakeAdapter) Cancel(context.Context, ExternalHandle) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancel++
	return nil
}
func (a *fakeAdapter) Delete(context.Context, ExternalHandle) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.delete++
	return nil
}
func (a *fakeAdapter) counts() (int, int, int, int, int, int, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.search, a.submit, a.inspect, a.files, a.hydrate, a.cancel, a.delete
}
func (a *fakeAdapter) countArray() [7]int {
	search, submit, inspect, files, hydrate, cancel, deleteCount := a.counts()
	return [7]int{search, submit, inspect, files, hydrate, cancel, deleteCount}
}

type fakeCapacity struct {
	sufficient bool
	free       int64
}

func (c fakeCapacity) Check(_ context.Context, path string, policy CapacityPolicy) (CapacityResult, error) {
	return CapacityResult{Path: path, FreeBytes: c.free, RequiredBytes: policy.RequiredFreeBytes, Sufficient: c.sufficient}, nil
}

type fakeVerifier struct {
	mu           sync.Mutex
	verification Verification
	err          error
	calls        int
}

func (v *fakeVerifier) Verify(_ context.Context, path string, policy VerifyPolicy) (Verification, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	if v.err != nil {
		return Verification{}, v.err
	}
	out := v.verification
	if out.SHA256 == "" {
		digest, bytes, err := libraryfile.HashLocalFile(context.Background(), path)
		if err != nil {
			return Verification{}, err
		}
		out.Bytes, out.SHA256 = bytes, digest
	} else if out.Bytes == 0 {
		info, err := os.Stat(path)
		if err != nil {
			return Verification{}, err
		}
		out.Bytes = info.Size()
	}
	out.Complete = true
	return out, nil
}

type fakeScan struct {
	mu    sync.Mutex
	paths []string
}

func (s *fakeScan) Notify(_ context.Context, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = append(s.paths, path)
	return nil
}
func (s *fakeScan) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.paths) }

type fakeLocks struct{}

func (fakeLocks) LockWork(context.Context, string) (func(), error) { return func() {}, nil }
func (fakeLocks) LockScheduler(context.Context) (func(), error)    { return func() {}, nil }
func (fakeLocks) LockLibrary(context.Context) (func(), error)      { return func() {}, nil }

type faultHooks struct {
	mu       sync.Mutex
	boundary string
	err      error
	fired    bool
}

func (h *faultHooks) Boundary(_ context.Context, boundary string, _ map[string]any) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.boundary == boundary && !h.fired {
		h.fired = true
		return h.err
	}
	return nil
}

type fixture struct {
	t                                                          *testing.T
	ctx                                                        context.Context
	st                                                         *store.Store
	policy                                                     *fakePolicy
	adapter                                                    *fakeAdapter
	capacity                                                   fakeCapacity
	verifier                                                   *fakeVerifier
	scan                                                       *fakeScan
	root, mediaRoot, savePath, privateDir, stagingDir, lockDir string
	sourcePath, strmPath, finalPath                            string
	hash                                                       string
	payload                                                    []byte
	cfg                                                        Config
	now                                                        time.Time
}

func singleTorrent(t *testing.T, name string, size int64) (string, []byte) {
	t.Helper()
	payload := []byte(fmt.Sprintf("d4:infod6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces20:01234567890123456789ee", size, len(name), name, max(16384, size)))
	hash, err := bt.InfoHashV1(payload)
	if err != nil {
		t.Fatal(err)
	}
	return hash, payload
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	mediaRoot := filepath.Join(root, "media")
	savePath := filepath.Join(root, "downloads")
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
	title := &registry.Title{TMDBID: 101, MediaType: "tv", NameZH: stringPtr("测试剧"), NameEN: stringPtr("Test Show"), Year: &year, State: registry.StateAvailable}
	if err := st.CreateTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	runtime := 45
	episode := &registry.Episode{TMDBID: 101, Season: 1, Episode: 1, Name: stringPtr("第一集"), AirDate: stringPtr("20200101"), RuntimeMinutes: &runtime, State: statePtr(registry.State(store.EpisodeStateSourced))}
	if err := st.UpsertEpisode(ctx, episode); err != nil {
		t.Fatal(err)
	}
	intent, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: intPtr(1), Episode: intPtr(1), Mode: registry.SaveModeOn, TargetQuality: "1080p"})
	if err != nil {
		t.Fatal(err)
	}
	_ = intent
	sourceBytes := []byte("not-real-video-but-exact-staged-bytes")
	sourcePath := filepath.Join(savePath, "测试剧 S01E01.mkv")
	if err := os.WriteFile(sourcePath, sourceBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(sourceBytes)
	hash := hex.EncodeToString(sum[:])
	infohash, payload := singleTorrent(t, filepath.Base(sourcePath), int64(len(sourceBytes)))
	payloadSum := sha256.Sum256(payload)
	candidate := Candidate{Title: "测试剧 S01E01 1080p WEB-DL", GUID: "guid-1", MediaType: "tv", Quality: "1080p", Size: int64(len(sourceBytes)), Seeders: 5, ExternalID: infohash, PayloadKind: "torrent", PayloadSHA256: hex.EncodeToString(payloadSum[:]), Payload: payload}
	adapter := newFakeAdapter()
	adapter.candidates = []Candidate{candidate}
	adapter.fileMap[infohash] = []ExternalFile{{Index: 0, Name: filepath.Base(sourcePath), Size: int64(len(sourceBytes)), Completed: int64(len(sourceBytes)), Progress: 1, Priority: 1}}
	adapter.autoState = true
	adapter.savePath, adapter.category = savePath, "rk-tv"
	// The fake state's size is the selected file size, not the payload size.
	adapter.states[infohash] = ExternalState{State: "uploading", SavePath: savePath, Category: "rk-tv", Size: int64(len(sourceBytes)), Downloaded: int64(len(sourceBytes)), Progress: 1, Complete: true}
	verifier := &fakeVerifier{verification: Verification{Width: 1920, Height: 1080, Duration: 45 * time.Minute, VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1}}
	cfg := Config{
		Policy: &fakePolicy{cfg: rules.DownloadRules{Auto: true, Kinds: []string{"bt"}, Verify: rules.DownloadVerifyRules{EnforceQualityFloor: true}, Repair: rules.DownloadRepairRules{AutoRedownload: true}}, decisions: map[int64]rules.RouteDecision{}},
		Store:  st, Adapter: adapter, Capacity: fakeCapacity{sufficient: true, free: 1 << 50},
		Verifier: verifier, ScanNotifier: &fakeScan{}, Locks: fakeLocks{},
		MediaRoot: mediaRoot, PrivateDir: privateDir, StagingDir: stagingDir, LockDir: lockDir,
		SavePath: savePath, Category: "rk-tv", Now: func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) },
	}
	f := &fixture{t: t, ctx: ctx, st: st, policy: cfg.Policy.(*fakePolicy), adapter: adapter, capacity: cfg.Capacity.(fakeCapacity), verifier: verifier, scan: cfg.ScanNotifier.(*fakeScan), root: root, mediaRoot: mediaRoot, savePath: savePath, privateDir: privateDir, stagingDir: stagingDir, lockDir: lockDir, sourcePath: sourcePath, hash: hash, payload: payload, cfg: cfg, now: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	f.finalPath = filepath.Join(mediaRoot, "tv", "测试剧 (2024)", "测试剧 S01E01.1080p.mkv")
	return f
}

func statePtr(state registry.State) *registry.State { return &state }

func (f *fixture) reopen(t *testing.T) *Runner {
	t.Helper()
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(f.root, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st, f.cfg.Store = st, st
	return f.runner(t)
}

func (f *fixture) runner(t *testing.T) *Runner {
	t.Helper()
	runner, err := New(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func (f *fixture) plan(t *testing.T) PlanReport {
	t.Helper()
	report, err := f.runner(t).Plan(f.ctx, f.now)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func (f *fixture) jobs(t *testing.T) []registry.DownloadJob {
	t.Helper()
	jobs, err := f.st.ListJobs(f.ctx, store.JobFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

func (f *fixture) runUntil(t *testing.T, runner *Runner, state registry.JobState, max int) registry.DownloadJob {
	t.Helper()
	for i := 0; i < max; i++ {
		jobs := f.jobs(t)
		if len(jobs) == 1 && jobs[0].State == state {
			return jobs[0]
		}
		if _, err := runner.RunDue(f.ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	jobs := f.jobs(t)
	if len(jobs) != 1 || jobs[0].State != state {
		t.Fatalf("jobs = %+v, want state %s", jobs, state)
	}
	return jobs[0]
}

func (f *fixture) addStrm(t *testing.T) []byte {
	t.Helper()
	body := []byte("/hls?tmdb=101&type=tv&season=1&ep=1\n")
	f.strmPath = filepath.Join(f.mediaRoot, "tv", "测试剧 (2024)", "测试剧 S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(f.strmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.strmPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	written := f.now.Unix()
	kind := "strm"
	if err := f.st.WriteArtifact(f.ctx, &registry.Artifact{TMDBID: int64Ptr(101), Season: intPtr(1), Episode: intPtr(1), Path: &f.strmPath, Kind: &kind, WrittenAt: &written}); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestPlanExplicitIntentAndDuplicate(t *testing.T) {
	f := newFixture(t)
	first := f.plan(t)
	if len(first.Created) != 1 || first.Created[0].State != registry.JobRequested {
		t.Fatalf("first plan = %+v", first)
	}
	second := f.plan(t)
	if len(second.Created) != 0 || len(f.jobs(t)) != 1 {
		t.Fatalf("duplicate plan = %+v jobs=%+v", second, f.jobs(t))
	}
	search, submit, inspect, files, hydrate, cancel, deleteCount := f.adapter.counts()
	if search != 0 || submit != 0 || inspect != 0 || files != 0 || hydrate != 0 || cancel != 0 || deleteCount != 0 {
		t.Fatalf("planner external counts = %d/%d/%d/%d/%d/%d/%d", search, submit, inspect, files, hydrate, cancel, deleteCount)
	}
}

func TestPlanPermissionAndIntentGates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fixture)
	}{
		{"no intent", func(f *fixture) {
			intent, _ := f.st.GetSaveIntent(f.ctx, 1)
			if _, err := f.st.CancelSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
				t.Fatal(err)
			}
		}},
		{"paused", func(f *fixture) {
			intent, _ := f.st.GetSaveIntent(f.ctx, 1)
			if _, err := f.st.PauseSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
				t.Fatal(err)
			}
		}},
		{"canceled", func(f *fixture) {
			intent, _ := f.st.GetSaveIntent(f.ctx, 1)
			if _, err := f.st.CancelSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
				t.Fatal(err)
			}
		}},
		{"auto false", func(f *fixture) { f.policy.cfg.Auto = false }},
		{"bt not allowed", func(f *fixture) {
			f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionDownload, Download: true, DownloadKinds: []string{"pan"}}
		}},
		{"rule stream", func(f *fixture) {
			f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream, RuleIndex: 0}
		}},
		{"withdrawal", func(f *fixture) {
			if _, _, err := f.st.AddWithdrawal(f.ctx, registry.Withdrawal{TMDBID: 101, MediaType: stringPtr("tv"), Scope: "episode", Season: intPtr(1), Episode: intPtr(1)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"exclusion", func(f *fixture) {
			if _, _, err := f.st.AddExclusion(f.ctx, registry.LocalSaveExclusion{TMDBID: 101, MediaType: "tv", Season: intPtr(1), Episode: intPtr(1), Reason: "owner"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"unaired", func(f *fixture) {
			ep, _ := f.st.GetEpisode(f.ctx, 101, 1, 1)
			ep.AirDate = stringPtr("20261130")
			if err := f.st.UpsertEpisode(f.ctx, &ep); err != nil {
				t.Fatal(err)
			}
		}},
		{"unsupported reuse", func(f *fixture) { f.policy.cfg.ExternalTorrentReuse = true }},
		{"unsupported pack", func(f *fixture) { f.policy.cfg.AllowPack = rules.PackLegacy }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			report := f.plan(t)
			if len(report.Created) != 0 || len(f.jobs(t)) != 0 {
				t.Fatalf("report=%+v jobs=%+v", report, f.jobs(t))
			}
			search, submit, _, _, _, _, deleteCount := f.adapter.counts()
			if search != 0 || submit != 0 || deleteCount != 0 {
				t.Fatalf("external side effects")
			}
		})
	}
}

func TestFavoriteAloneAndFollowFavoriteNeverPlan(t *testing.T) {
	t.Run("favorite only", func(t *testing.T) {
		f := newFixture(t)
		intent, _ := f.st.GetSaveIntent(f.ctx, 1)
		if _, err := f.st.CancelSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", filepath.Join(f.root, "registry.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.ExecContext(f.ctx, `INSERT INTO user_state (tmdb_id, favorited) VALUES (101, 1)`); err != nil {
			t.Fatal(err)
		}
		report := f.plan(t)
		if len(report.Created) != 0 || len(f.jobs(t)) != 0 {
			t.Fatalf("report=%+v", report)
		}
	})
	t.Run("follow favorite", func(t *testing.T) {
		f := newFixture(t)
		wrapped := &followFavoriteStore{Store: f.st, intent: registry.LocalSaveIntent{ID: 99, TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: intPtr(1), Episode: intPtr(1), Mode: registry.SaveModeFollowFavorite, TargetQuality: "1080p", State: registry.SaveIntentActive, Revision: 1}}
		f.cfg.Store = wrapped
		report := f.plan(t)
		if len(report.Created) != 0 || len(f.jobs(t)) != 0 {
			t.Fatalf("report=%+v", report)
		}
	})
}

func TestPlanLocalFirstAndRepair(t *testing.T) {
	t.Run("registered local file", func(t *testing.T) {
		f := newFixture(t)
		path := f.sourcePath
		kind := "mp4"
		written := f.now.Unix()
		if err := f.st.WriteArtifact(f.ctx, &registry.Artifact{TMDBID: int64Ptr(101), Season: intPtr(1), Episode: intPtr(1), Path: &path, Kind: &kind, WrittenAt: &written}); err != nil {
			t.Fatal(err)
		}
		report := f.plan(t)
		if len(report.Created) != 0 {
			t.Fatalf("report=%+v", report)
		}
	})
	t.Run("missing artifact waits grace", func(t *testing.T) {
		f := newFixture(t)
		path := filepath.Join(f.mediaRoot, "gone.mkv")
		kind := "mp4"
		written := f.now.Unix()
		if err := f.st.WriteArtifact(f.ctx, &registry.Artifact{TMDBID: int64Ptr(101), Season: intPtr(1), Episode: intPtr(1), Path: &path, Kind: &kind, WrittenAt: &written}); err != nil {
			t.Fatal(err)
		}
		report := f.plan(t)
		if len(report.Created) != 0 || len(report.Waiting) == 0 {
			t.Fatalf("report=%+v", report)
		}
	})
	t.Run("missing artifact repairs after grace", func(t *testing.T) {
		f := newFixture(t)
		path := filepath.Join(f.mediaRoot, "gone.mkv")
		kind := "mp4"
		written := f.now.Add(-25 * time.Hour).Unix()
		if err := f.st.WriteArtifact(f.ctx, &registry.Artifact{TMDBID: int64Ptr(101), Season: intPtr(1), Episode: intPtr(1), Path: &path, Kind: &kind, WrittenAt: &written}); err != nil {
			t.Fatal(err)
		}
		report := f.plan(t)
		if len(report.Created) != 1 {
			t.Fatalf("report=%+v", report)
		}
	})
}

func TestPlanIntentPrecedenceAndAiredScope(t *testing.T) {
	f := newFixture(t)
	// Add a broader title intent; the episode intent must win and create one job.
	if _, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeTitle, Mode: registry.SaveModeOn, TargetQuality: "2160p"}); err != nil {
		t.Fatal(err)
	}
	runtime := 45
	if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 2, AirDate: stringPtr("20200102"), RuntimeMinutes: &runtime}); err != nil {
		t.Fatal(err)
	}
	report := f.plan(t)
	if len(report.Created) != 2 {
		t.Fatalf("report=%+v", report)
	}
	qualities := map[string]bool{}
	for _, job := range report.Created {
		qualities[job.TargetQuality] = true
	}
	if !qualities["1080p"] || !qualities["2160p"] {
		t.Fatalf("qualities=%v", qualities)
	}
}

func TestPlanCanceledAndPausedIntentPrecedence(t *testing.T) {
	t.Run("canceled episode does not suppress active title", func(t *testing.T) {
		f := newFixture(t)
		intent, err := f.st.GetSaveIntent(f.ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		canceled, err := f.st.CancelSaveIntent(f.ctx, intent.ID, intent.Revision)
		if err != nil {
			t.Fatal(err)
		}
		if canceled.State != registry.SaveIntentCanceled || canceled.CanceledAt == nil {
			t.Fatalf("canceled intent=%+v", canceled)
		}
		if _, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeTitle, Mode: registry.SaveModeOn, TargetQuality: "1080p"}); err != nil {
			t.Fatal(err)
		}
		report := f.plan(t)
		if len(report.Created) != 1 || len(f.jobs(t)) != 1 {
			t.Fatalf("canceled episode suppressed title intent: report=%+v jobs=%+v", report, f.jobs(t))
		}
		if report.Created[0].TargetQuality != "1080p" {
			t.Fatalf("job=%+v", report.Created[0])
		}
	})
	t.Run("paused episode remains authoritative and suppresses title", func(t *testing.T) {
		f := newFixture(t)
		intent, err := f.st.GetSaveIntent(f.ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.PauseSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeTitle, Mode: registry.SaveModeOn, TargetQuality: "1080p"}); err != nil {
			t.Fatal(err)
		}
		report := f.plan(t)
		if len(report.Created) != 0 || len(f.jobs(t)) != 0 {
			t.Fatalf("paused episode did not suppress title: report=%+v", report)
		}
		found := false
		for _, skip := range report.Skipped {
			if skip.Reason == "intent_not_active_on" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing intent_not_active_on skip: %+v", report.Skipped)
		}
	})
	t.Run("canceled intent alone plans nothing", func(t *testing.T) {
		f := newFixture(t)
		intent, err := f.st.GetSaveIntent(f.ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.CancelSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
			t.Fatal(err)
		}
		report := f.plan(t)
		if len(report.Created) != 0 || len(f.jobs(t)) != 0 {
			t.Fatalf("canceled intent created work: report=%+v", report)
		}
	})
}

func TestPlanCapacityWaiting(t *testing.T) {
	f := newFixture(t)
	f.capacity = fakeCapacity{sufficient: false, free: 1}
	f.cfg.Capacity = f.capacity
	report := f.plan(t)
	if len(report.Created) != 1 || report.Created[0].State != registry.JobWaiting || report.Created[0].ResumeState == nil || *report.Created[0].ResumeState != "requested" {
		t.Fatalf("report=%+v", report)
	}
	search, submit, _, _, _, _, _ := f.adapter.counts()
	if search != 0 || submit != 0 {
		t.Fatal("capacity wait reached adapter")
	}
}

// faultStore injects fact-write failures at chosen seams; everything else
// passes through to the real store. It exists so the planner/executor paths
// that append events or mark attempts unknown can be tested against a store
// that loses those facts.
type faultStore struct {
	Store
	appendFail      map[string]bool
	markFail        bool
	markCleanedFail bool
}

func (s *faultStore) AppendEvent(ctx context.Context, topic string, payload any) error {
	if s.appendFail[topic] {
		return errors.New("injected event append failure")
	}
	return s.Store.AppendEvent(ctx, topic, payload)
}

func (s *faultStore) MarkDownloadUnknown(ctx context.Context, id int64, at int64, class string) (registry.DownloadAttempt, error) {
	if s.markFail {
		return registry.DownloadAttempt{}, errors.New("injected mark-unknown failure")
	}
	return s.Store.MarkDownloadUnknown(ctx, id, at, class)
}

// MarkIngestCleaned fails once: the retry after the injected fault must see a
// working store, so the flag clears itself instead of failing every round.
func (s *faultStore) MarkIngestCleaned(ctx context.Context, id, version, at int64) (registry.LibraryIngest, error) {
	if s.markCleanedFail {
		s.markCleanedFail = false
		return registry.LibraryIngest{}, errors.New("injected mark-cleaned failure")
	}
	return s.Store.MarkIngestCleaned(ctx, id, version, at)
}

// TestPlanSurfacesEventAppendFailures: the waiting job and its state are
// durable; when the fact rows describing them cannot be appended, the report
// must carry the loss instead of swallowing it, and nothing rolls back.
func TestPlanSurfacesEventAppendFailures(t *testing.T) {
	f := newFixture(t)
	f.capacity = fakeCapacity{sufficient: false, free: 1}
	f.cfg.Capacity = f.capacity

	// A registered artifact whose file is gone, past the repair grace: the
	// planner records a repair request for it as well.
	written := f.now.Add(-48 * time.Hour).Unix()
	kind := "mp4"
	missingPath := f.finalPath // registered but never created on disk
	if err := f.st.WriteArtifact(f.ctx, &registry.Artifact{
		TMDBID: int64Ptr(101), Season: intPtr(1), Episode: intPtr(1),
		Path: &missingPath, Kind: &kind, WrittenAt: &written,
	}); err != nil {
		t.Fatal(err)
	}

	f.cfg.Store = &faultStore{
		Store:      f.st,
		appendFail: map[string]bool{"download.capacity.waiting": true, "download.repair.requested": true},
	}

	report, err := f.runner(t).Plan(f.ctx, f.now)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(report.Waiting) != 1 || report.Waiting[0].Reason != "capacity" {
		t.Fatalf("report = %+v, want one capacity wait", report)
	}
	joined := strings.Join(report.Errors, "\n")
	if !strings.Contains(joined, "capacity waiting event") || !strings.Contains(joined, "repair requested event") {
		t.Errorf("Errors = %v, want both event append failures to be visible", report.Errors)
	}
	// The job is durable and waiting: a lost event never rolls the state back.
	jobs := f.jobs(t)
	if len(jobs) != 1 || jobs[0].State != registry.JobWaiting {
		t.Fatalf("jobs = %+v, want one waiting job", jobs)
	}
}

// TestRunDueSurfacesMarkUnknownFailure: reconcileAfterSubmit must report a
// failed MarkDownloadUnknown instead of advancing on a false premise. The job
// stays queued and the attempt stays submitted-but-unreconciled; round 3
// recovers the store and heals: the submitted torrent is confirmed into
// Downloading without a second Submit.
func TestRunDueSurfacesMarkUnknownFailure(t *testing.T) {
	f := newFixture(t)
	// Nothing pre-seeded and no auto-state: after Submit, Inspect finds nothing,
	// so reconcileAfterSubmit takes the not-found branch.
	f.adapter.autoState = false
	f.adapter.states = map[string]ExternalState{}
	f.adapter.submitErr = context.DeadlineExceeded
	f.plan(t)
	f.cfg.Store = &faultStore{Store: f.st, markFail: true}
	runner := f.runner(t)

	// Round 1 moves requested → searching; round 2 searches, submits and
	// reconciles, where the mark fails.
	var report RunReport
	var err error
	for i := 0; i < 2; i++ {
		report, err = runner.RunDue(f.ctx, 1)
		if err != nil {
			t.Fatalf("RunDue: %v", err)
		}
	}
	joined := strings.Join(report.Errors, "\n")
	if !strings.Contains(joined, "mark attempt") || !strings.Contains(joined, "injected mark-unknown failure") {
		t.Errorf("Errors = %v, want the mark-unknown failure to be visible", report.Errors)
	}
	jobs := f.jobs(t)
	if len(jobs) != 1 || jobs[0].State != registry.JobQueued {
		t.Fatalf("jobs = %+v, want the job to stay queued (no advance on a false premise)", jobs)
	}
	// The attempt was submitted but never marked unknown: the fact is missing,
	// which is exactly what the report now says out loud.
	attempts, err := f.st.ListAttempts(f.ctx, jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 || attempts[0].SubmissionState != registry.SubmissionSubmitted {
		t.Fatalf("attempts = %+v, want the attempt submitted-but-unreconciled", attempts)
	}

	// Round 3 heals: the store fault is recovered, and the torrent submitted in
	// round 2 — invisible to that round's Inspect — is now found. The job
	// confirms into Downloading and the submit is NOT repeated: the retry
	// observes the existing torrent instead of submitting the same payload again.
	infohash := f.adapter.candidates[0].ExternalID // the fixture candidate's ExternalID
	tags := []string{"reelkeeper", fmt.Sprintf("job-%d", jobs[0].ID)}
	if attempts[0].Tags != nil {
		tags = append(tags, *attempts[0].Tags)
	}
	f.adapter.mu.Lock()
	f.adapter.states[infohash] = ExternalState{
		Handle:   ExternalHandle{InstanceID: "fake-main", ID: infohash},
		State:    "uploading",
		SavePath: f.savePath,
		Category: "rk-tv",
		Tags:     tags,
	}
	f.adapter.mu.Unlock()
	f.cfg.Store = f.st // recovered: the mark-unknown fault is gone
	runner = f.runner(t)

	report, err = runner.RunDue(f.ctx, 1)
	if err != nil {
		t.Fatalf("RunDue round 3: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v, want none after recovery", report.Errors)
	}
	jobs = f.jobs(t)
	if len(jobs) != 1 || jobs[0].State != registry.JobDownloading {
		t.Fatalf("jobs = %+v, want the job confirmed into downloading", jobs)
	}
	if _, submit, _, _, _, _, _ := f.adapter.counts(); submit != 1 {
		t.Errorf("submit calls = %d, want 1: the retry must not re-submit", submit)
	}
}

func TestCandidatePolicyVersionedEpisodes(t *testing.T) {
	for _, tc := range []struct{ title, reason string }{
		{"Test Show S01E01-E03v2 1080p", "not_single_episode"},
		{"Test Show S01E01v2-E03 1080p", "not_single_episode"},
		{"Test Show S01E01v2E02v3E04v2 1080p", "not_single_episode"},
		{"Test Show S01E01v2 1080p", ""},
		{"Test Show E01v2 1080p", ""},
		{"Test Show 1x01v2 1080p", ""},
		{"Test Show S01E01-1080p", ""},
		{"Test Show S01E01-720p", ""},
		{"Test Show S01E01v2Origins 1080p", "wrong_title"},
		{"[Group] Test Show - 01v2 [1080p]", ""},
		{"[Group] Test Show - 02 [1080p]", "wrong_coordinates"},
		{"[Group] Test Show [01-12] [1080p]", "not_single_episode"},
		{"[Group] Test Show [01][02] [1080p]", "not_single_episode"},
		{"[Group] Test Show [01]Origins [1080p]", "wrong_title"},
		{"[Group] Test Show - 01-12 [1080p]", "not_single_episode"},
		{"[Group] Test Show [Batch] [1080p]", "not_single_episode"},
		{"Test Show S01 Complete 1080p", "not_single_episode"},
		{"Test Show Origins [Batch] [1080p]", "wrong_title"},
	} {
		candidate := Candidate{Title: tc.title, Size: 1 << 30, Seeders: 5, Quality: bt.ReleaseResolution(tc.title)}
		reason := candidateFilterReason(candidate, []string{"Test Show"}, nil, 1, 1, rules.QualityPolicy{Minimum: "720p"}, rules.DownloadRules{})
		if reason != tc.reason {
			t.Errorf("candidateFilterReason(%q) = %q, want %q", tc.title, reason, tc.reason)
		}
	}
}

func TestCandidatePolicyAndPrivatePayload(t *testing.T) {
	t.Run("candidate too large", func(t *testing.T) {
		f := newFixture(t)
		f.adapter.candidates[0].Size = f.policy.cfg.Effective().MaxEpisodeBytes() + 1
		f.plan(t)
		f.runUntil(t, f.runner(t), registry.JobWaiting, 3)
		_, submit, _, _, _, _, _ := f.adapter.counts()
		if submit != 0 {
			t.Fatal("oversize candidate submitted")
		}
	})
	t.Run("min seeders", func(t *testing.T) {
		f := newFixture(t)
		f.adapter.candidates[0].Seeders = 0
		f.plan(t)
		f.runUntil(t, f.runner(t), registry.JobWaiting, 3)
		_, submit, _, _, _, _, _ := f.adapter.counts()
		if submit != 0 {
			t.Fatal("dead candidate submitted")
		}
	})
	t.Run("unknown hash", func(t *testing.T) {
		f := newFixture(t)
		f.adapter.hydrateErr = ErrUnknownHash
		f.plan(t)
		job := f.runUntil(t, f.runner(t), registry.JobWaiting, 3)
		if job.WaitReason == nil || *job.WaitReason != "hash_unknown" {
			t.Fatalf("job=%+v", job)
		}
		_, submit, _, _, _, _, _ := f.adapter.counts()
		if submit != 0 {
			t.Fatal("unknown hash submitted")
		}
	})
	t.Run("payload private and snapshot exact", func(t *testing.T) {
		f := newFixture(t)
		f.plan(t)
		job := f.runUntil(t, f.runner(t), registry.JobDownloading, 4)
		attempts, err := f.st.ListAttempts(f.ctx, job.ID)
		if err != nil || len(attempts) != 1 {
			t.Fatalf("attempts=%+v err=%v", attempts, err)
		}
		attempt := attempts[0]
		if attempt.PayloadRef == nil || attempt.PayloadSHA256 == nil || *attempt.PayloadRef != *attempt.PayloadSHA256+".payload" {
			t.Fatal("attempt did not save a portable payload reference")
		}
		path := filepath.Join(f.privateDir, *attempt.PayloadRef)
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatal("payload is not private", err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != string(f.payload) {
			t.Fatal("payload bytes changed")
		}
		sum := sha256.Sum256(data)
		if *attempt.PayloadSHA256 != hex.EncodeToString(sum[:]) {
			t.Fatal("payload digest mismatch")
		}
		if strings.Contains(*attempt.CandidateSnapshot, "magnet_url") || strings.Contains(*attempt.CandidateSnapshot, string(f.payload)) {
			t.Fatalf("snapshot leaked payload: %s", *attempt.CandidateSnapshot)
		}
	})
}

func TestSharedPayloadPreservesModeAndChecksContent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s, err := NewFilePayloadStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	raw := []byte("same input")
	p, err := s.Put(ctx, "", raw)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, p.Ref)
	for _, name := range []string{dir, path} {
		if err := os.Chmod(name, 0777); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Put(ctx, "", raw); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{dir, path} {
		if info, err := os.Stat(name); err != nil || info.Mode().Perm() != 0777 {
			t.Fatal("payload permissions changed")
		}
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(ctx, p.Ref, p.SHA256); err == nil {
		t.Fatal("accepted modified payload")
	}
}

func TestExecutorHappyPathAndNoDuplicateArtifact(t *testing.T) {
	f := newFixture(t)
	strm := f.addStrm(t)
	f.plan(t)
	runner := f.runner(t)
	job := f.runUntil(t, runner, registry.JobCompleted, 10)
	if job.State != registry.JobCompleted {
		t.Fatalf("job=%+v", job)
	}
	artifacts, err := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101})
	if err != nil {
		t.Fatal(err)
	}
	var local int
	for _, artifact := range artifacts {
		if artifact.Kind != nil && *artifact.Kind == "mp4" {
			local++
			if artifact.Format == nil || *artifact.Format != "mkv" || artifact.Bytes == nil || *artifact.Bytes != int64(len("not-real-video-but-exact-staged-bytes")) {
				t.Fatalf("artifact=%+v", artifact)
			}
		}
	}
	if local != 1 {
		t.Fatalf("artifacts=%+v", artifacts)
	}
	gotStrm, err := os.ReadFile(f.strmPath)
	if err != nil || string(gotStrm) != string(strm) {
		t.Fatal("strm changed")
	}
	if _, err := os.Stat(f.finalPath); err != nil {
		t.Fatal(err)
	}
	episode, err := f.st.GetEpisode(f.ctx, 101, 1, 1)
	if err != nil || episode.State == nil || string(*episode.State) != store.EpisodeStateMaterialized {
		t.Fatalf("episode=%+v err=%v", episode, err)
	}
	if f.scan.count() != 1 {
		t.Fatalf("scan count=%d", f.scan.count())
	}
	before := f.adapter.countArray()
	for i := 0; i < 3; i++ {
		if _, err := runner.RunDue(f.ctx, 2); err != nil {
			t.Fatal(err)
		}
	}
	after := f.adapter.countArray()
	if before != after {
		t.Fatalf("completed job caused external calls: %v -> %v", before, after)
	}
	search, submit, inspect, files, hydrate, cancel, deleteCount := f.adapter.counts()
	t.Logf("fake side effects: search=%d submit=%d inspect=%d files=%d hydrate=%d cancel=%d delete=%d", search, submit, inspect, files, hydrate, cancel, deleteCount)
	if search != 1 || submit != 1 || inspect < 3 || files < 2 || hydrate != 1 || cancel != 0 || deleteCount != 0 {
		t.Fatalf("counts=%d/%d/%d/%d/%d/%d/%d", search, submit, inspect, files, hydrate, cancel, deleteCount)
	}
}

func TestSubmissionOutcomesReconcile(t *testing.T) {
	for _, tc := range []struct {
		name      string
		submitErr error
		mismatch  bool
		want      registry.JobState
	}{
		{"success", nil, false, registry.JobDownloading},
		{"explicit error", errors.New("boom"), false, registry.JobDownloading},
		{"timeout", context.DeadlineExceeded, false, registry.JobDownloading},
		{"qB Fails", bt.ErrAddRejected, false, registry.JobDownloading},
		{"external mismatch", nil, true, registry.JobWaiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.adapter.submitErr = tc.submitErr
			if tc.mismatch {
				f.adapter.autoState = false
				state := f.adapter.states[f.adapter.candidates[0].ExternalID]
				state.Category = "other"
				f.adapter.states[f.adapter.candidates[0].ExternalID] = state
			}
			f.plan(t)
			job := f.runUntil(t, f.runner(t), tc.want, 4)
			if tc.mismatch {
				attempts, _ := f.st.ListAttempts(f.ctx, job.ID)
				torrent, err := f.st.GetDownloadTorrentByIdentity(f.ctx, "bt", "fake-main", f.adapter.candidates[0].ExternalID)
				if err != nil {
					t.Fatal(err)
				}
				if torrent.Ownership == registry.TorrentOwnershipManaged {
					t.Fatal("external same-hash task adopted")
				}
				if attempts[0].SubmissionState == registry.SubmissionConfirmed {
					t.Fatal("mismatch confirmed")
				}
			}
			_, submit, inspect, _, _, _, deleteCount := f.adapter.counts()
			t.Logf("outcome=%s submit=%d inspect=%d delete=%d state=%s", tc.name, submit, inspect, deleteCount, job.State)
			if submit != 1 || deleteCount != 0 {
				t.Fatalf("submit=%d delete=%d", submit, deleteCount)
			}
		})
	}
}

func TestUnknownAddRemainsReservedAfterBackoff(t *testing.T) {
	f := newFixture(t)
	f.adapter.autoState = false
	f.adapter.states = map[string]ExternalState{}
	f.adapter.submitErr = context.DeadlineExceeded
	f.plan(t)
	runner := f.runner(t)
	job := f.runUntil(t, runner, registry.JobWaiting, 4)
	if job.ResumeState == nil || *job.ResumeState != "queued" || job.WaitReason == nil || *job.WaitReason != "add_unknown" {
		t.Fatalf("job=%+v", job)
	}
	_, submit, _, _, _, _, _ := f.adapter.counts()
	if submit != 1 {
		t.Fatalf("submit=%d", submit)
	}
	// A restart Inspects first and still cannot repeat before the persisted backoff.
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	} // resume queued
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	} // inspect, wait again
	_, submit, _, _, _, _, _ = f.adapter.counts()
	if submit != 1 {
		t.Fatalf("early repeated submit=%d", submit)
	}
	f.cfg.Now = func() time.Time { return f.now.Add(10 * time.Minute) }
	runner = f.runner(t)
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	}
	_, submit, _, _, _, _, _ = f.adapter.counts()
	if submit != 1 {
		t.Fatalf("unknown submission was replayed %d times", submit)
	}
	after := f.jobs(t)[0]
	if after.State != registry.JobWaiting || after.NextAttemptAt == nil || *after.NextAttemptAt <= runner.now().Unix() {
		t.Fatalf("missing persisted recheck: %+v", after)
	}
}

func TestRestartAfterSubmittedInspectsBeforeAdd(t *testing.T) {
	f := newFixture(t)
	f.adapter.autoState = false
	f.adapter.states = map[string]ExternalState{}
	f.cfg.Hooks = &faultHooks{boundary: "submitted_before", err: errors.New("crash")}
	f.plan(t)
	runner := f.runner(t)
	f.runUntil(t, runner, registry.JobQueued, 3)
	_, submit, _, _, _, _, _ := f.adapter.counts()
	if submit != 0 {
		t.Fatal("hook did not stop before Submit")
	}
	f.cfg.Hooks = noopHooks{}
	runner = f.runner(t)
	if _, err := runner.Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, submit, inspect, _, _, _, _ := f.adapter.counts()
	if submit != 0 || inspect == 0 {
		t.Fatalf("submit=%d inspect=%d", submit, inspect)
	}
}

func TestTorrentFileAndStallGates(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeAdapter, *fixture)
		want   registry.JobState
	}{
		{"incomplete", func(a *fakeAdapter, f *fixture) {
			s := a.states[f.adapter.candidates[0].ExternalID]
			s.Progress = .5
			s.Complete = false
			a.states[f.adapter.candidates[0].ExternalID] = s
		}, registry.JobDownloading},
		{"file progress", func(a *fakeAdapter, f *fixture) {
			fs := a.fileMap[f.adapter.candidates[0].ExternalID]
			fs[0].Progress = .9
			a.fileMap[f.adapter.candidates[0].ExternalID] = fs
		}, registry.JobFailed},
		{"priority zero", func(a *fakeAdapter, f *fixture) {
			fs := a.fileMap[f.adapter.candidates[0].ExternalID]
			fs[0].Priority = 0
			a.fileMap[f.adapter.candidates[0].ExternalID] = fs
		}, registry.JobFailed},
		{"size mismatch", func(a *fakeAdapter, f *fixture) {
			fs := a.fileMap[f.adapter.candidates[0].ExternalID]
			fs[0].Size++
			a.fileMap[f.adapter.candidates[0].ExternalID] = fs
		}, registry.JobFailed},
		{"sample", func(a *fakeAdapter, f *fixture) {
			fs := a.fileMap[f.adapter.candidates[0].ExternalID]
			fs[0].Name = "sample.mkv"
			a.fileMap[f.adapter.candidates[0].ExternalID] = fs
		}, registry.JobFailed},
		{"extra", func(a *fakeAdapter, f *fixture) {
			fs := a.fileMap[f.adapter.candidates[0].ExternalID]
			fs[0].Name = "extras/trailer.mkv"
			a.fileMap[f.adapter.candidates[0].ExternalID] = fs
		}, registry.JobFailed},
		{"traversal", func(a *fakeAdapter, f *fixture) {
			fs := a.fileMap[f.adapter.candidates[0].ExternalID]
			fs[0].Name = "../../escape.mkv"
			a.fileMap[f.adapter.candidates[0].ExternalID] = fs
		}, registry.JobFailed},
		{"ambiguous", func(a *fakeAdapter, f *fixture) {
			fs := a.fileMap[f.adapter.candidates[0].ExternalID]
			fs = append(fs, ExternalFile{Index: 1, Name: "测试剧 S01E02.mkv", Size: 1, Progress: 1, Priority: 1})
			a.fileMap[f.adapter.candidates[0].ExternalID] = fs
		}, registry.JobFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.mutate(f.adapter, f)
			f.plan(t)
			job := f.runUntil(t, f.runner(t), tc.want, 4)
			if tc.want == registry.JobFailed && (job.ErrorClass == nil || *job.ErrorClass != "invalid_torrent_file") {
				t.Fatalf("job=%+v", job)
			}
			_, submit, _, _, _, _, deleteCount := f.adapter.counts()
			if submit != 1 || deleteCount != 0 {
				t.Fatal("unexpected submit/delete")
			}
		})
	}
}

func TestStallAfterNoProgress(t *testing.T) {
	f := newFixture(t)
	f.policy.cfg.StallAfter = time.Hour
	f.plan(t)
	runner := f.runner(t)
	f.runUntil(t, runner, registry.JobDownloading, 3)
	job, _ := f.st.GetJob(f.ctx, 1)
	attempt, _ := f.st.ListAttempts(f.ctx, job.ID)
	state := f.adapter.states[f.adapter.candidates[0].ExternalID]
	state.Progress = .5
	state.Complete = false
	f.adapter.states[f.adapter.candidates[0].ExternalID] = state
	old := f.now.Add(-2 * time.Hour).Unix()
	attempt[0].StallSince = &old
	attempt[0].LastDownloaded = state.Downloaded
	if _, err := f.st.UpdateAttempt(f.ctx, attempt[0]); err != nil {
		t.Fatal(err)
	}
	f.runUntil(t, runner, registry.JobWaiting, 2)
	job, _ = f.st.GetJob(f.ctx, 1)
	if job.WaitReason == nil || *job.WaitReason != "stall" || job.ResumeState == nil || *job.ResumeState != "downloading" {
		t.Fatalf("job=%+v", job)
	}
}

func TestVerificationFailuresLeaveStrmAndEpisode(t *testing.T) {
	cases := []struct {
		name   string
		verify Verification
		err    error
	}{
		{"missing tools", Verification{}, errors.New("ffprobe missing")},
		{"header only", Verification{Width: 1920, Height: 1080, Duration: 45 * time.Minute, VideoStreams: 1, AudioStreams: 1, DecodedFrames: 0}, nil},
		{"truncated", Verification{Width: 1920, Height: 1080, Duration: 45 * time.Minute, VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1}, errors.New("truncated")},
		{"audio only", Verification{Width: 1920, Height: 1080, Duration: 45 * time.Minute, VideoStreams: 0, AudioStreams: 1, DecodedFrames: 1}, nil},
		{"video only", Verification{Width: 1920, Height: 1080, Duration: 45 * time.Minute, VideoStreams: 1, AudioStreams: 0, DecodedFrames: 1}, nil},
		{"resolution", Verification{Width: 640, Height: 360, Duration: 45 * time.Minute, VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1}, nil},
		{"duration", Verification{Width: 1920, Height: 1080, Duration: time.Minute, VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1}, nil},
		{"hash", Verification{Width: 1920, Height: 1080, Duration: 45 * time.Minute, VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1, SHA256: strings.Repeat("0", 64)}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			strm := f.addStrm(t)
			f.policy.cfg.MaxAttempts = 1
			f.verifier.verification = tc.verify
			f.verifier.err = tc.err
			f.plan(t)
			runner := f.runner(t)
			f.runUntil(t, runner, registry.JobVerifying, 4)
			if _, err := runner.RunDue(f.ctx, 1); err != nil {
				t.Fatal(err)
			}
			job, _ := f.st.GetJob(f.ctx, 1)
			if job.State != registry.JobFailed {
				t.Fatalf("job=%+v", job)
			}
			got, _ := os.ReadFile(f.strmPath)
			if string(got) != string(strm) {
				t.Fatal("strm changed")
			}
			episode, _ := f.st.GetEpisode(f.ctx, 101, 1, 1)
			if episode.State == nil || string(*episode.State) != store.EpisodeStateSourced {
				t.Fatalf("episode=%+v", episode)
			}
			artifacts, _ := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
			if len(artifacts) != 0 {
				t.Fatal("verification failure registered artifact")
			}
		})
	}
}

func TestCrashRecoveryMatrix(t *testing.T) {
	for _, boundary := range []string{"staging", "prepared", "published", "transaction_b_before", "transaction_b_after"} {
		t.Run(boundary, func(t *testing.T) {
			f := newFixture(t)
			strm := f.addStrm(t)
			f.cfg.Hooks = &faultHooks{boundary: boundary, err: errors.New("crash")}
			f.plan(t)
			runner := f.runner(t)
			for i := 0; i < 8; i++ {
				jobs := f.jobs(t)
				if len(jobs) == 1 && jobs[0].State == registry.JobFailed {
					t.Fatalf("failed before recovery: %+v", jobs[0])
				}
				if _, err := runner.RunDue(f.ctx, 1); err != nil { /* expected hook error */
				}
				hooks := f.cfg.Hooks.(*faultHooks)
				hooks.mu.Lock()
				fired := hooks.fired
				hooks.mu.Unlock()
				if fired {
					break
				}
			}
			f.cfg.Hooks = noopHooks{}
			runner = f.runner(t)
			jobAtCrash, _ := f.st.GetJob(f.ctx, 1)
			recoverReport, err := runner.Recover(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("crash=%s job_state=%s recover_ingests=%d recover_reconciled=%d", boundary, jobAtCrash.State, recoverReport.Ingests, recoverReport.Reconciled)
			f.runUntil(t, runner, registry.JobCompleted, 10)
			artifacts, _ := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
			if len(artifacts) != 1 {
				t.Fatalf("artifacts=%+v", artifacts)
			}
			got, _ := os.ReadFile(f.strmPath)
			if string(got) != string(strm) {
				t.Fatal("strm changed")
			}
			_, submit, _, _, _, _, deleteCount := f.adapter.counts()
			if submit != 1 || deleteCount != 0 {
				t.Fatalf("submit=%d delete=%d", submit, deleteCount)
			}
		})
	}
}

func TestCancellationStagesKeepExternalAndIngestedMedia(t *testing.T) {
	for _, stage := range []registry.JobState{registry.JobRequested, registry.JobDownloading, registry.JobVerifying, registry.JobIngesting} {
		t.Run(string(stage), func(t *testing.T) {
			f := newFixture(t)
			strm := f.addStrm(t)
			f.plan(t)
			runner := f.runner(t)
			job := f.runUntil(t, runner, stage, 6)
			if stage == registry.JobIngesting { // advance once to prepared, then cancel
				if _, err := runner.RunDue(f.ctx, 1); err != nil {
					t.Fatal(err)
				}
				job, _ = f.st.GetJob(f.ctx, job.ID)
			}
			if _, err := runner.Cancel(f.ctx, job.ID, job.Version); err != nil {
				t.Fatal(err)
			}
			state := f.adapter.states[f.adapter.candidates[0].ExternalID]
			if state.Handle.ID == "" && state.SavePath == "" {
				t.Fatal("qB state removed")
			}
			got, _ := os.ReadFile(f.strmPath)
			if string(got) != string(strm) {
				t.Fatal("strm changed")
			}
			if _, err := os.Stat(f.finalPath); !os.IsNotExist(err) {
				t.Fatal("pre-publish cancellation published media")
			}
			_, _, _, _, _, cancel, deleteCount := f.adapter.counts()
			if cancel != 0 || deleteCount != 0 {
				t.Fatalf("cancel=%d delete=%d", cancel, deleteCount)
			}
		})
	}
	t.Run("after publish holds for review", func(t *testing.T) {
		f := newFixture(t)
		strm := f.addStrm(t)
		f.plan(t)
		runner := f.runner(t)
		f.runUntil(t, runner, registry.JobIngesting, 5)
		if _, err := runner.RunDue(f.ctx, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := runner.RunDue(f.ctx, 1); err != nil {
			t.Fatal(err)
		}
		job, _ := f.st.GetJob(f.ctx, 1)
		ingests, _ := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
		if len(ingests) != 1 || ingests[0].State != registry.IngestPublished {
			t.Fatalf("ingests=%+v", ingests)
		}
		if _, err := runner.Cancel(f.ctx, job.ID, job.Version); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(f.finalPath); err != nil {
			t.Fatal(err)
		}
		artifacts, _ := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
		if len(artifacts) != 0 || f.scan.count() != 0 {
			t.Fatal("canceled file was registered or scanned")
		}
		j, err := f.st.GetJob(f.ctx, job.ID)
		if err != nil || j.State != registry.JobCanceled {
			t.Fatalf("cancellation lost: %v %v", j.State, err)
		}
		if _, err := f.st.CreateJob(f.ctx, registry.DownloadJob{MediaType: "tv", TMDBID: 101, Season: intPtr(1), Episode: intPtr(1), Authorization: registry.JobAuthorizationManual, TargetQuality: "1080p"}); !errors.Is(err, store.ErrExists) {
			t.Fatalf("published file did not reserve episode: %v", err)
		}
		got, _ := os.ReadFile(f.strmPath)
		if string(got) != string(strm) {
			t.Fatal("strm changed")
		}
		job, _ = f.st.GetJob(f.ctx, 1)
		if job.State != registry.JobCanceled {
			t.Fatalf("job=%+v", job)
		}
		_, _, _, _, _, _, deleteCount := f.adapter.counts()
		if deleteCount != 0 {
			t.Fatal("delete called")
		}
	})
}

func TestSchedulerOwnerAndMaxTasksPerRound(t *testing.T) {
	t.Run("one owner", func(t *testing.T) {
		f := newFixture(t)
		f.plan(t)
		f.cfg.Locks = fileLocks{dir: f.lockDir}
		a, b := f.runner(t), f.runner(t)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, runner := range []*Runner{a, b} {
			wg.Add(1)
			go func(r *Runner) { defer wg.Done(); _, err := r.RunDue(f.ctx, 2); errs <- err }(runner)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		search, submit, _, _, _, _, _ := f.adapter.counts()
		if search != 1 || submit != 1 {
			t.Fatalf("search=%d submit=%d", search, submit)
		}
	})
	t.Run("limit two", func(t *testing.T) {
		f := newFixture(t)
		f.policy.cfg.MaxTasksPerRound = 2
		f.plan(t)
		intent, _ := f.st.GetSaveIntent(f.ctx, 1)
		if _, err := f.st.CreateJob(f.ctx, registry.DownloadJob{MediaType: "tv", TMDBID: 101, Season: intPtr(1), Episode: intPtr(2), TargetQuality: "2160p", Authorization: registry.JobAuthorizationIntent, IntentID: int64Ptr(intent.ID), IntentRevision: int64Ptr(intent.Revision)}); err != nil {
			t.Fatal(err)
		}
		report, err := f.runner(t).RunDue(f.ctx, 99)
		if err != nil {
			t.Fatal(err)
		}
		if report.Advanced != 2 {
			t.Fatalf("advanced=%d", report.Advanced)
		}
	})
}
