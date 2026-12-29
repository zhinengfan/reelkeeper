package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type selectAdapter struct {
	*fakeAdapter
	stoppedAdds, starts, stops, writes int
	ignore, unsupported, hide, unowned bool
	queries                            []SearchQuery
	beforeStart                        func()
}

func (s *selectAdapter) Search(ctx context.Context, q SearchQuery) ([]Candidate, error) {
	s.queries = append(s.queries, q)
	out, err := s.fakeAdapter.Search(ctx, q)
	q.Observe("Test Show S01", len(out), err)
	return out, err
}
func (s *selectAdapter) SelectionSupported(context.Context) (bool, error) { return !s.unsupported, nil }
func (s *selectAdapter) Submit(ctx context.Context, req SubmitRequest) error {
	if req.Stopped {
		s.stoppedAdds++
	}
	if err := s.fakeAdapter.Submit(ctx, req); err != nil {
		return err
	}
	state := s.states[req.Handle.ID]
	if req.Stopped {
		state.State = "stoppedDL"
	}
	if s.unowned {
		state.Tags = []string{"reelkeeper", "job-1"}
	}
	state.Complete = false
	state.Progress = 0
	state.Downloaded = 0
	s.states[req.Handle.ID] = state
	return nil
}
func (s *selectAdapter) Inspect(ctx context.Context, h ExternalHandle) (ExternalState, bool, error) {
	if s.hide {
		return ExternalState{}, false, nil
	}
	if state, ok := s.states[h.ID]; ok && s.submit == 0 && len(state.Tags) > 0 {
		return state, true, nil
	}
	return s.fakeAdapter.Inspect(ctx, h)
}
func (s *selectAdapter) SetFilePriority(_ context.Context, h ExternalHandle, ids []int, v int) error {
	s.writes++
	if !s.ignore {
		for i, f := range s.fileMap[h.ID] {
			if slices.Contains(ids, f.Index) {
				s.fileMap[h.ID][i].Priority = v
			}
		}
	}
	return nil
}
func (s *selectAdapter) Start(_ context.Context, h ExternalHandle) error {
	if s.beforeStart != nil {
		s.beforeStart()
	}
	s.starts++
	state := s.states[h.ID]
	state.State = "downloading"
	s.states[h.ID] = state
	return nil
}
func (s *selectAdapter) Stop(_ context.Context, h ExternalHandle) error {
	s.stops++
	state := s.states[h.ID]
	state.State = "stoppedDL"
	s.states[h.ID] = state
	return nil
}
func (s *selectAdapter) selected(key string) []int {
	var out []int
	for _, f := range s.fileMap[key] {
		if f.Priority > 0 {
			_, ep, _ := bt.ReleaseCoordinates(filepath.Base(f.Name))
			out = append(out, ep)
		}
	}
	slices.Sort(out)
	return out
}

func packFixture(t *testing.T) (*fixture, *selectAdapter) {
	t.Helper()
	f := newFixture(t)
	f.policy.cfg.AllowPack = rules.PackManual
	a := &selectAdapter{fakeAdapter: f.adapter}
	a.candidates = nil
	f.cfg.Adapter = a
	return f, a
}

func (s *selectAdapter) addPack(t *testing.T, f *fixture, key string, first, last int, qualities ...string) string {
	t.Helper()
	root := "Test Show S01 " + key
	if err := os.MkdirAll(filepath.Join(f.savePath, root), 0755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("d4:infod5:filesl")
	var files []ExternalFile
	var total int64
	for ep := first; ep <= last; ep++ {
		if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: ep, AirDate: stringPtr("20200101"), RuntimeMinutes: intPtr(45)}); err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("Test Show S01E%02d.mkv", ep)
		if n := ep - first; n < len(qualities) && qualities[n] != "" {
			name = fmt.Sprintf("Test Show S01E%02d.%s.mkv", ep, qualities[n])
		}
		rel := root + "/" + name
		data := []byte("synthetic-" + key + "-" + name)
		if err := os.WriteFile(filepath.Join(f.savePath, rel), data, 0644); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "d6:lengthi%de4:pathl%d:%see", len(data), len(name), name)
		size := int64(len(data))
		total += size
		files = append(files, ExternalFile{Index: ep - first, Name: rel, Size: size, Priority: 1})
	}
	fmt.Fprintf(&b, "e4:name%d:%s12:piece lengthi16384e6:pieces20:01234567890123456789ee", len(root), root)
	data := []byte(b.String())
	if _, err := bt.TorrentManifest(data); err != nil {
		t.Fatal(err)
	}
	hash, err := bt.InfoHashV1(data)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(files)
	s.fileMap[hash] = files
	s.candidates = append(s.candidates, Candidate{Title: "Test Show S01 Complete 1080p WEB-DL " + key, MediaType: "tv", Quality: "1080p", Size: total, Seeders: 10, ExternalID: hash, PayloadKind: "torrent", Payload: data})
	return hash
}
func packJobs(t *testing.T, f *fixture, eps ...int) []int64 {
	t.Helper()
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: eps})
	if err != nil || len(batch.Plans) != len(eps) {
		t.Fatalf("plan %#v err=%v", batch, err)
	}
	var ids []int64
	for _, p := range batch.Plans {
		if p.Job.ID <= 0 {
			t.Fatalf("missing E%d: %s", p.Episode, p.SkipReason)
		}
		ids = append(ids, p.Job.ID)
	}
	return ids
}
func packStep(t *testing.T, f *fixture, ids []int64, index int) registry.DownloadJob {
	t.Helper()
	j, step, err := f.runner(t).AdvanceJob(f.ctx, ids[index], ids...)
	if err != nil {
		t.Fatalf("advance %d %s → %s %s: %v", ids[index], step.From, step.To, step.Reason, err)
	}
	return j
}
func TestSelectOneFromWholeSeasonBeforeStarting(t *testing.T) {
	f, a := packFixture(t)
	key := a.addPack(t, f, "A", 1, 14)
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12}, DryRun: true})
	if err != nil || len(batch.Candidates) != 1 || !slices.Equal(batch.Candidates[0].Selected, []int{12}) || len(batch.Candidates[0].Confirmed) != 14 || len(f.jobs(t)) != 0 || a.submit != 0 || a.writes != 0 {
		t.Fatalf("preview %+v %v", batch, err)
	}
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 12, Limit: 1})
	if err != nil || q.History != "no_history" {
		t.Fatalf("preview wrote history: %v %+v", err, q)
	}
	ids := packJobs(t, f, 12)
	a.beforeStart = func() {
		if got := a.selected(key); !slices.Equal(got, []int{12}) {
			t.Fatalf("started %v", got)
		}
	}
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if j.State != registry.JobDownloading || a.stoppedAdds != 1 || a.starts != 1 || !a.queries[1].BySeason {
		t.Fatalf("state %s, reason %v, stopped adds %d, starts %d, selected %v", j.State, j.ErrorClass, a.stoppedAdds, a.starts, a.selected(key))
	}
	a.fileMap[key][2].Progress = 1 // reversed E12, the torrent as a whole is still incomplete
	for i := 0; i < 9 && j.State != registry.JobCompleted; i++ {
		j = packStep(t, f, ids, 0)
	}
	if j.State != registry.JobCompleted || a.submit != 1 {
		t.Fatalf("individual file never completed: %+v", j)
	}
	ledger, err := f.st.ListAttemptEpisodes(f.ctx, 1)
	if err != nil || len(ledger) != 1 || ledger[0].SourceFileIndex == nil || *ledger[0].SourceFileIndex != 11 || ledger[0].Episode != 12 {
		t.Fatalf("ledger %+v %v", ledger, err)
	}
}

func TestSelectiveRefusesUnprovenSelection(t *testing.T) {
	cases := map[string]func(*selectAdapter, string){
		"readback":        func(a *selectAdapter, _ string) { a.ignore = true },
		"missing index":   func(a *selectAdapter, h string) { a.fileMap[h][0].Index = -1 },
		"duplicate index": func(a *selectAdapter, h string) { a.fileMap[h][0].Index = 0 },
		"changed path":    func(a *selectAdapter, h string) { a.fileMap[h][0].Name = "elsewhere.mkv" },
		"different size":  func(a *selectAdapter, h string) { a.fileMap[h][0].Size++ },
		"foreign":         func(a *selectAdapter, _ string) { a.unowned = true },
		"unsupported":     func(a *selectAdapter, _ string) { a.unsupported = true },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f, a := packFixture(t)
			h := a.addPack(t, f, "A", 1, 14)
			setup(a, h)
			ids := packJobs(t, f, 12)
			packStep(t, f, ids, 0)
			j := packStep(t, f, ids, 0)
			if a.starts != 0 || a.stoppedAdds != a.submit || j.State == registry.JobDownloading || name == "unsupported" && a.submit > 0 || name == "foreign" && a.writes > 0 {
				t.Fatalf("unsafe add %d/%d start %d writes %d state %s", a.submit, a.stoppedAdds, a.starts, a.writes, j.State)
			}
		})
	}
}

func TestSelectiveOverlappingPacksAndCancel(t *testing.T) {
	f, a := packFixture(t)
	hA := a.addPack(t, f, "A", 8, 12)
	hB := a.addPack(t, f, "B", 12, 14)
	ids := packJobs(t, f, 8, 9, 10, 11, 12, 13, 14)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	if a.submit != 1 || !slices.Equal(a.selected(hA), []int{8, 9, 10, 11, 12}) {
		t.Fatalf("first seed selected=%v added=%d", a.selected(hA), a.submit)
	}
	for i := range ids {
		if i > 0 {
			packStep(t, f, ids, i)
		}
	}
	if a.submit != 2 || a.search != 1 || a.starts != 2 || !slices.Equal(a.selected(hB), []int{13, 14}) {
		t.Fatalf("B selected=%v searched=%d added=%d started=%d", a.selected(hB), a.search, a.submit, a.starts)
	}
	job, err := f.st.GetJob(f.ctx, ids[4])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.selected(hA), []int{8, 9, 10, 11}) || !slices.Equal(a.selected(hB), []int{13, 14}) {
		t.Fatalf("canceled E12: A=%v B=%v", a.selected(hA), a.selected(hB))
	}
	if _, err := f.runner(t).Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	if a.submit != 2 || a.starts != 2 {
		t.Fatal("recovery repeated a side effect")
	}
}

func TestBadFileSwitchesJustOneEpisodeToOtherPack(t *testing.T) {
	for _, reason := range []string{"verification", "invalid_media"} {
		t.Run(reason, func(t *testing.T) { checkSingleEpisodeFallback(t, reason) })
	}
}

func checkSingleEpisodeFallback(t *testing.T, reason string) {
	t.Helper()
	f, a := packFixture(t)
	hA := a.addPack(t, f, "A", 8, 12)
	hB := a.addPack(t, f, "B", 12, 14)
	ids := packJobs(t, f, 8, 9, 10, 11, 12, 13, 14)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	for i := 1; i < len(ids); i++ {
		packStep(t, f, ids, i)
	}
	a.fileMap[hA][0].Progress = 1
	if got := packStep(t, f, ids, 4); got.State != registry.JobVerifying {
		t.Fatal(got.State)
	}
	if reason == "invalid_media" {
		f.verifier.err = &mediaprobe.Error{Class: mediaprobe.ClassTruncated}
	} else {
		f.verifier.verification.Width = 640
	}
	j := packStep(t, f, ids, 4)
	if j.State != registry.JobWaiting || j.ResumeState == nil || *j.ResumeState != "searching" || j.NextAttemptAt == nil {
		t.Fatalf("no bounded retry: %+v", j)
	}
	if !slices.Equal(a.selected(hA), []int{8, 9, 10, 11}) {
		t.Fatalf("A still wants broken E12: %v", a.selected(hA))
	}
	f.cfg.Now = func() time.Time { return time.Unix(*j.NextAttemptAt, 0) }
	f.verifier.err = nil
	f.verifier.verification.Width = 1920
	packStep(t, f, ids, 4)
	if _, err := f.runner(t).Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	got := packStep(t, f, ids, 4)
	if got.State != registry.JobDownloading || a.submit != 2 || !slices.Equal(a.selected(hB), []int{12, 13, 14}) {
		t.Fatalf("state=%s B=%v adds=%d", got.State, a.selected(hB), a.submit)
	}
	for i, id := range ids {
		attempts, err := f.st.ListAttempts(f.ctx, id)
		count := 1
		if i == 4 {
			count = 2
		}
		if err != nil || len(attempts) != count || (i == 4 && *attempts[0].ExternalID != hB) {
			t.Fatalf("job %d attempts %v %v", id, attempts, err)
		}
	}
	a.fileMap[hB][2].Progress = 1
	for i := 0; i < 9 && got.State != registry.JobCompleted; i++ {
		got = packStep(t, f, ids, 4)
	}
	if got.State != registry.JobCompleted {
		t.Fatal(got.State)
	}
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 12, Limit: 6})
	if err != nil || len(q.Rounds) != 2 || len(q.Jobs) != 1 || len(q.Jobs[0].Attempts) != 2 {
		t.Fatalf("history %+v err %v", q, err)
	}
	chosen, bad := q.Jobs[0].Attempts[0], q.Jobs[0].Attempts[1]
	if chosen.SelectionState != "running" || chosen.FileState != "registered" ||
		chosen.FileIndex == nil || *chosen.FileIndex != 0 || chosen.MeasuredQuality != "1080p" ||
		bad.FileState != "rejected" || bad.FileError != reason ||
		q.Current.NextStep != "await_scan_confirmation" || len(q.Jobs[0].Ingests) != 1 || !q.Jobs[0].Ingests[0].ScanNotified {
		t.Fatalf("wrong per-file history after retry: %+v", q)
	}
}

func TestManualPauseAndChangedSelectionAreRespected(t *testing.T) {
	for _, mode := range []string{"pause", "priority", "foreign", "hidden"} {
		t.Run(mode, func(t *testing.T) {
			f, a := packFixture(t)
			key := a.addPack(t, f, "A", 1, 14)
			ids := packJobs(t, f, 11, 12)
			packStep(t, f, ids, 0)
			j := packStep(t, f, ids, 0)
			state := a.states[key]
			switch mode {
			case "pause":
				state.State = "pausedDL"
			case "priority":
				a.fileMap[key][0].Priority = 1
			case "foreign":
				state.Tags = []string{"job-1", "reelkeeper"}
			case "hidden":
				a.hide = true
			}
			a.states[key] = state
			writes := a.writes
			out, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version)
			if !errors.Is(err, ErrSelectionPending) || out.State != registry.JobCanceled {
				t.Fatalf("cancellation: %s %v", out.State, err)
			}
			packStep(t, f, ids, 1)
			if _, err := f.runner(t).Recover(f.ctx); err != nil {
				t.Fatal(err)
			}
			if a.writes != writes || a.starts != 1 || a.stops != 0 || a.submit != 1 {
				t.Fatalf("external interference writes=%d/%d starts=%d stops=%d adds=%d", a.writes, writes, a.starts, a.stops, a.submit)
			}
			q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 11, Limit: 1})
			if err != nil || len(q.Jobs) != 1 || q.Jobs[0].Attempts[0].FailureClass != "selection_pending" {
				t.Fatalf("missing warning: %+v %v", q, err)
			}
		})
	}
}

type pathSpace struct {
	blocked string
	calls   map[string]int64
}

func (s *pathSpace) Check(_ context.Context, path string, policy CapacityPolicy) (CapacityResult, error) {
	s.calls[path] = policy.RequiredFreeBytes
	return CapacityResult{Path: path, RequiredBytes: policy.RequiredFreeBytes, Sufficient: path != s.blocked}, nil
}
func TestTransferSpaceCountsOnePreallocationAndEachStagedCopy(t *testing.T) {
	for _, disk := range []string{"save", "staging", "media", "none"} {
		t.Run(disk, func(t *testing.T) {
			f, a := packFixture(t)
			h := a.addPack(t, f, "A", 1, 14)
			monitor := &pathSpace{blocked: map[string]string{"save": f.savePath, "staging": f.stagingDir, "media": f.mediaRoot}[disk], calls: map[string]int64{}}
			f.cfg.Capacity = monitor
			ids := packJobs(t, f, 11, 12)
			packStep(t, f, ids, 0)
			j := packStep(t, f, ids, 0)
			if disk != "none" {
				if j.State != registry.JobWaiting || a.starts != 0 || a.submit != 0 {
					t.Fatalf("no space on %s: %s starts=%d adds=%d", disk, j.State, a.starts, a.submit)
				}
				return
			}
			down, stage, err := f.st.DownloadReservations(f.ctx, "bt", "fake-main", h)
			sizes := a.fileMap[h]
			if err != nil || down != a.candidates[0].Size || stage != sizes[2].Size+sizes[3].Size {
				t.Fatalf("reserved=%d+%d err=%v", down, stage, err)
			}
			for _, path := range []string{f.savePath, f.stagingDir, f.mediaRoot} {
				if monitor.calls[path] != f.policy.cfg.RequiredFreeBytes(down+stage) {
					t.Fatalf("reservations %+v", monitor.calls)
				}
			}
		})
	}
}

type selectionHook func()

func (h selectionHook) Boundary(_ context.Context, point string, _ map[string]any) error {
	if point == "selection_before_start" {
		h()
	}
	return nil
}

func TestFinalSelectionRechecksPermissionsCapacityAndIdentity(t *testing.T) {
	for _, mode := range []string{"withdraw", "permission", "space", "rename", "tag", "reorder"} {
		t.Run(mode, func(t *testing.T) {
			f, a := packFixture(t)
			h := a.addPack(t, f, "A", 1, 14)
			monitor := &pathSpace{calls: map[string]int64{}}
			f.cfg.Capacity = monitor
			f.cfg.Hooks = selectionHook(func() {
				switch mode {
				case "withdraw":
					if _, _, err := f.st.AddWithdrawal(f.ctx, registry.Withdrawal{TMDBID: 101, Scope: "episode", Season: intPtr(1), Episode: intPtr(12)}); err != nil {
						t.Fatal(err)
					}
				case "permission":
					f.policy.cfg.AllowPack = rules.PackOff
				case "space":
					monitor.blocked = f.savePath
				case "rename":
					a.fileMap[h][0].Name = "renamed.mkv"
				case "tag":
					state := a.states[h]
					state.Tags = nil
					a.states[h] = state
				case "reorder":
					slices.Reverse(a.fileMap[h])
				}
			})
			ids := packJobs(t, f, 12)
			packStep(t, f, ids, 0)
			j := packStep(t, f, ids, 0)
			if mode == "reorder" {
				if j.State != registry.JobDownloading || a.starts != 1 || !slices.Equal(a.selected(h), []int{12}) {
					t.Fatalf("reorder blocked exact selection %+v", j)
				}
			} else if a.starts != 0 || j.State == registry.JobDownloading {
				t.Fatalf("started without proof: %s", j.State)
			}
		})
	}
}

func TestReadbackFailureCanUseAnotherPack(t *testing.T) {
	f, a := packFixture(t)
	first := a.addPack(t, f, "A", 1, 14)
	other := a.addPack(t, f, "B", 11, 14)
	a.candidates[0].Seeders = 100
	a.ignore = true
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if j.State != registry.JobWaiting || a.starts != 0 || j.ResumeState == nil || *j.ResumeState != "searching" {
		t.Fatalf("failed confirmation did not switch: %+v", j)
	}
	rejected, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	due := time.Unix(*j.NextAttemptAt, 0)
	f.cfg.Now = func() time.Time { return due }
	a.ignore = false
	packStep(t, f, ids, 0)
	j = packStep(t, f, ids, 0)
	if j.State != registry.JobDownloading || a.starts != 1 || a.submit != 2 || a.states[first].State != "stoppedDL" || !slices.Equal(a.selected(other), []int{12}) {
		t.Fatalf("unsafe fallback job=%s starts=%d adds=%d selected=%v", j.State, a.starts, a.submit, a.selected(other))
	}
	a.fileMap[other][2].Progress = 1 // E12 in reversed file order
	j = f.runUntil(t, f.runner(t), registry.JobCompleted, 9)
	delete(a.states, first)
	if err := f.st.ResolveSubmission(f.ctx, rejected.ID, j.Version, "ended"); err != nil {
		t.Fatalf("cannot retire the stopped pack after replacement: %v", err)
	}
}

func TestPackRestartBetweenSelectionAndStart(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 1, 14)
	ids := packJobs(t, f, 12)
	f.cfg.Hooks = &faultHooks{boundary: "selection_before_start", err: errors.New("interrupted")}
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if a.submit != 1 || a.starts != 0 || !slices.Equal(a.selected(h), []int{12}) || j.State != registry.JobWaiting || j.NextAttemptAt == nil {
		t.Fatalf("before restart state=%v adds=%d starts=%d selected=%v", j.State, a.submit, a.starts, a.selected(h))
	}
	f.cfg.Hooks = nil
	f.cfg.Now = func() time.Time { return time.Unix(*j.NextAttemptAt, 0) }
	if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
		t.Fatalf("recovery %+v: %v", report, err)
	}
	packStep(t, f, ids, 0)
	j = packStep(t, f, ids, 0)
	if j.State != registry.JobDownloading || a.submit != 1 || a.starts != 1 || a.writes != 1 || !slices.Equal(a.selected(h), []int{12}) {
		t.Fatalf("recovered state=%v adds=%d starts=%d selection writes=%d", j.State, a.submit, a.starts, a.writes)
	}
}

func TestHiddenPackRemainsOwnedAfterSubmitterCanceled(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 1, 14)
	ids := packJobs(t, f, 11, 12)
	a.hide = true
	packStep(t, f, ids, 0)
	submitter := packStep(t, f, ids, 0)
	if canceled, err := f.runner(t).Cancel(f.ctx, submitter.ID, submitter.Version); !errors.Is(err, ErrSelectionPending) || canceled.State != registry.JobCanceled {
		t.Fatalf("cancel %+v %v", canceled, err)
	}
	peer := packStep(t, f, ids, 1)
	if a.submit != 1 || a.starts != 0 || peer.NextAttemptAt == nil {
		t.Fatalf("retried uncertain add, count %d", a.submit)
	}
	a.hide = false
	f.cfg.Now = func() time.Time { return time.Unix(*peer.NextAttemptAt, 0) }
	if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
		t.Fatalf("recover %+v %v", report, err)
	}
	packStep(t, f, ids, 1)
	peer = packStep(t, f, ids, 1)
	if a.submit != 1 || a.starts != 1 || peer.State != registry.JobDownloading || !slices.Equal(a.selected(h), []int{12}) {
		t.Fatalf("peer=%s starts=%d adds=%d selected=%v", peer.State, a.starts, a.submit, a.selected(h))
	}
}

func TestPackPermissionCheckedThroughPublication(t *testing.T) {
	for _, phase := range []string{"downloading", "prepared"} {
		t.Run(phase, func(t *testing.T) {
			f, a := packFixture(t)
			h := a.addPack(t, f, "A", 1, 14)
			ids := packJobs(t, f, 12)
			packStep(t, f, ids, 0)
			packStep(t, f, ids, 0)
			if phase == "prepared" {
				a.fileMap[h][2].Progress = 1
				for i := 0; i < 3; i++ {
					packStep(t, f, ids, 0)
				}
			}
			f.policy.cfg.AllowPack = rules.PackOff
			j := packStep(t, f, ids, 0)
			if j.State != registry.JobFailed || (phase == "downloading" && (len(a.selected(h)) > 0 || a.stops != 1)) {
				t.Fatalf("revoked but state=%s, selected=%v, stops=%d", j.State, a.selected(h), a.stops)
			}
		})
	}
}

func TestObservedHumanPauseDoesNotStartOrFail(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 1, 14)
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	state := a.states[h]
	state.State = "pausedDL"
	a.states[h] = state
	j := packStep(t, f, ids, 0)
	if j.State != registry.JobWaiting || j.WaitReason == nil || *j.WaitReason != "manual_pause" || a.starts != 1 || a.stops != 0 {
		t.Fatalf("unexpected pause %+v starts=%d", j, a.starts)
	}
}

func TestSeasonSearchRotatesPastUnhelpfulResults(t *testing.T) {
	f, a := packFixture(t)
	for i := 0; i < 32; i++ {
		a.addPack(t, f, fmt.Sprintf("A%02d", i), 1, 2)
	}
	h := a.addPack(t, f, "Z", 11, 14)
	a.candidates[len(a.candidates)-1].Seeders = 2
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	first := packStep(t, f, ids, 0)
	if first.State != registry.JobWaiting || first.NextAttemptAt == nil || a.hydrate != 32 || a.submit != 0 {
		t.Fatalf("round one %+v hydrated=%d", first, a.hydrate)
	}
	f.cfg.Now = func() time.Time { return time.Unix(*first.NextAttemptAt, 0) }
	packStep(t, f, ids, 0)
	next := packStep(t, f, ids, 0)
	if next.State != registry.JobDownloading || a.search != 2 || a.hydrate > 64 || a.submit != 1 || !slices.Equal(a.selected(h), []int{12}) {
		t.Fatalf("candidate 33 starved: %s, submitted=%d", next.State, a.submit)
	}
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 12, Limit: 2})
	if err != nil || len(q.Rounds) != 2 || !q.Rounds[1].Partial || q.Rounds[0].Outcome != "selected" || q.Rounds[1].Candidates[32].Reason != "search_budget" {
		t.Fatalf("missing search budget explanation: %+v %v", q, err)
	}
}

func TestSeasonCandidateGuardrails(t *testing.T) {
	for _, mode := range []string{"disguised pack with selection off", "wrong season", "unknown magnet", "multi season conflict"} {
		t.Run(mode, func(t *testing.T) {
			f, a := packFixture(t)
			a.addPack(t, f, "A", 1, 14)
			c := &a.candidates[0]
			switch mode {
			case "disguised pack with selection off":
				f.policy.cfg.AllowPack = rules.PackOff
				c.Title = "Test Show S01E12 1080p"
			case "wrong season":
				c.Title = "Test Show S02 Complete 1080p"
			case "multi season conflict":
				c.Title = "Test Show S01E12 S02 1080p"
			case "unknown magnet":
				c.PayloadKind = "magnet"
				c.Payload = []byte("magnet:?xt=urn:btih:" + c.ExternalID)
			}
			ids := packJobs(t, f, 12)
			packStep(t, f, ids, 0)
			j := packStep(t, f, ids, 0)
			if j.State != registry.JobWaiting || a.submit != 0 || a.starts != 0 {
				t.Fatalf("unproven candidate submitted: %s %d", j.State, a.submit)
			}
		})
	}
}

func TestPrivateReleaseFieldsStayOutOfEvidence(t *testing.T) {
	f, a := packFixture(t)
	a.addPack(t, f, "A", 1, 14)
	c := &a.candidates[0]
	c.GUID = "magnet:?xt=urn:btih:" + c.ExternalID + "&tr=PRIVATE"
	c.Indexer = "https://PRIVATE.example"
	c.Attributes = map[string]string{"private": "PRIVATE", "download_url": "https://PRIVATE.example"}
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12}, DryRun: true})
	if err != nil || len(batch.Candidates) != 1 || strings.Contains(batch.Candidates[0].Indexer, "PRIVATE") {
		t.Errorf("leaked private preview: %+v %v", batch, err)
	}
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	attempts, err := f.st.ListAttempts(f.ctx, ids[0])
	if err != nil || len(attempts) != 1 || attempts[0].ProwlarrGUID != nil || strings.Contains(*attempts[0].CandidateSnapshot, "PRIVATE") {
		t.Fatalf("private release fields persisted %v", err)
	}
}

func TestRoundBudgetAppliesAfterPackAllocation(t *testing.T) {
	f, a := packFixture(t)
	hA := a.addPack(t, f, "A", 8, 12)
	hB := a.addPack(t, f, "B", 12, 14)
	ids := packJobs(t, f, 8, 9, 10, 11, 12, 13, 14)
	step := func() {
		t.Helper()
		report, err := f.runner(t).RunDue(f.ctx, 1)
		if err != nil || report.Advanced != 1 || len(report.Errors) > 0 {
			t.Fatalf("scheduler: %+v %v", report, err)
		}
	}
	step()
	step()
	if a.search != 1 || a.submit != 1 || a.starts != 1 || len(a.selected(hA)) != 5 {
		t.Fatalf("round one search=%d submits=%d starts=%d", a.search, a.submit, a.starts)
	}
	for i, id := range ids {
		job, err := f.st.GetJob(f.ctx, id)
		if err != nil || i < 5 && job.State != registry.JobDownloading || i >= 5 && job.State != registry.JobQueued {
			t.Fatalf("after A, E%d state=%v err=%v", i+8, job.State, err)
		}
	}
	report, err := f.runner(t).Recover(f.ctx)
	if err != nil || len(report.Errors) != 0 || a.submit != 1 || a.starts != 1 {
		t.Fatalf("recovery started a fresh transfer: %+v %v adds=%d", report, err, a.submit)
	}
	step()
	if a.search != 1 || a.submit != 2 || a.starts != 2 || !slices.Equal(a.selected(hB), []int{13, 14}) {
		t.Fatalf("round two searches=%d adds=%d starts=%d selected=%v", a.search, a.submit, a.starts, a.selected(hB))
	}
}

func TestExistingForeignPackDoesNotBlockOtherSources(t *testing.T) {
	f, a := packFixture(t)
	first := a.addPack(t, f, "A", 1, 14)
	other := a.addPack(t, f, "B", 11, 14)
	a.candidates[0].Seeders = 99
	a.states[first] = ExternalState{Handle: ExternalHandle{ID: first, InstanceID: a.InstanceID()}, State: "downloading", SavePath: f.savePath, Category: f.cfg.Category, Tags: []string{"someone-else"}}
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if a.submit != 0 || a.stops != 0 || a.writes != 0 || j.ResumeState == nil || *j.ResumeState != "searching" || j.NextAttemptAt == nil {
		t.Fatalf("unexpected adoption or blocked fallback: %+v", j)
	}
	f.cfg.Now = func() time.Time { return time.Unix(*j.NextAttemptAt, 0) }
	packStep(t, f, ids, 0)
	j = packStep(t, f, ids, 0)
	if j.State != registry.JobDownloading || a.submit != 1 || a.stops != 0 || !slices.Equal(a.selected(other), []int{12}) || len(a.selected(first)) != 14 {
		t.Fatalf("foreign changed or fallback failed: %s %v", j.State, a.selected(other))
	}
}

func TestBatchNameRequiresPackGrantAndManifest(t *testing.T) {
	f, a := packFixture(t)
	hash := a.addPack(t, f, "A", 1, 3)
	a.candidates[0].Title = "[Team] Test Show [Batch] [1080p]"
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{2}, DryRun: true}
	f.policy.cfg.AllowPack = rules.PackOff
	off, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(off.Candidates) != 1 || off.Candidates[0].Reason != "not_single_episode" || a.hydrate != 0 {
		t.Fatalf("pack off: %+v %v", off, err)
	}
	f.policy.cfg.AllowPack = rules.PackManual
	ids := packJobs(t, f, 2)
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if j.State != registry.JobDownloading || a.submit != 1 || !slices.Equal(a.selected(hash), []int{2}) {
		t.Fatalf("job=%s adds=%d selected=%v", j.State, a.submit, a.selected(hash))
	}
}

func TestSingleModeRequiresAnExactManifest(t *testing.T) {
	for _, tc := range []struct{ file, reason string }{
		{"magnet", "manifest_unavailable"},
		{"测试剧 S01E02.mkv", "episode_absent_from_manifest"},
		{"测试剧 S01E01–02.1080p.mkv", "multi_episode_file"},
		{"测试剧 S01E01–02END.1080p.mkv", "multi_episode_file"},
		{"测试剧 EP01.mkv", "missing_season"},
		{"测试剧 S01E01.sample.mkv", "sample_or_extra"},
		{"测试剧 S02E01.mkv", "season_mismatch"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			f := newFixture(t)
			c := &f.adapter.candidates[0]
			if tc.file == "magnet" {
				c.PayloadKind = "magnet"
				c.Payload = []byte("magnet:?xt=urn:btih:" + c.ExternalID)
			} else {
				c.PayloadKind = "torrent"
				c.ExternalID, c.Payload = singleTorrent(t, tc.file, c.Size)
			}
			preview, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, DryRun: true})
			if err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].Eligible || preview.Candidates[0].Reason != tc.reason {
				t.Errorf("preview %+v %v, want %s", preview.Candidates, err, tc.reason)
			}
			ids := packJobs(t, f, 1)
			packStep(t, f, ids, 0)
			got := packStep(t, f, ids, 0)
			if got.State != registry.JobWaiting || f.adapter.submit != 0 || f.adapter.inspect != 0 {
				t.Fatalf("unproven release reached downloader: %s adds=%d", got.State, f.adapter.submit)
			}
		})
	}
}

func TestPrivateReleaseTitleCannotEnterQueuedSnapshot(t *testing.T) {
	f, a := packFixture(t)
	a.addPack(t, f, "A", 1, 14)
	good := a.candidates[0]
	for _, suffix := range []string{"https://PRIVATE.example/d", "magnet:?xt=urn:btih:PRIVATE", "api_key=PRIVATE", "access_token=PRIVATE", "refreshToken:PRIVATE", "private_key=PRIVATE", "\nPRIVATE"} {
		bad := good
		bad.Title += " " + suffix
		bad.Seeders = 200
		a.candidates = append(a.candidates, bad)
	}
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12}, DryRun: true}
	view, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(view.Candidates) != len(a.candidates) {
		t.Fatalf("preview %+v %v", view, err)
	}
	for _, c := range view.Candidates {
		if c.Title != good.Title && (c.Eligible || c.Title != "" || c.Reason != "unsafe_title") {
			t.Errorf("unsafe preview %+v", c)
		}
	}
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	attempts, err := f.st.ListAttempts(f.ctx, ids[0])
	if err != nil || len(attempts) != 1 || strings.Contains(*attempts[0].CandidateSnapshot, "PRIVATE") || a.submit != 1 {
		t.Fatalf("private title reached submission or safe result lost: err=%v submit=%d", err, a.submit)
	}
}

func TestRepeatCancelReportsPendingSelectionAfterCommit(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "B", 12, 14)
	ids := packJobs(t, f, 13)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	a.fileMap[h][1].Progress = 1
	runUpgradeTo(t, f, "published")
	cancel := func() error {
		j := f.jobs(t)[0]
		_, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version)
		return err
	}
	a.hide = true
	for n := 0; n < 2; n++ {
		if err := cancel(); !errors.Is(err, ErrSelectionPending) {
			t.Fatalf("cancel %d: %v", n+1, err)
		}
	}
	a.hide = false
	if err := cancel(); err != nil {
		t.Fatal(err)
	}
	pending, err := f.st.PendingSelections(f.ctx, "bt", a.InstanceID(), f.policy.DownloadConfig().MaxAttempts)
	if err != nil || len(pending) != 0 {
		t.Fatal(pending, err)
	}
	a.hide = true
	if err := cancel(); err != nil {
		t.Fatal(err)
	}
}

func TestRepeatCancelPreservesUnregisteredFileWithoutDownloader(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "B", 12, 14)
	ids := packJobs(t, f, 13)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	a.fileMap[h][1].Progress = 1
	published := publishWithoutStagingLink(t, f)
	r := f.runner(t)
	j := f.jobs(t)[0]
	canceled, err := r.Cancel(f.ctx, j.ID, j.Version)
	if err != nil || len(a.selected(h)) != 0 {
		t.Fatal(a.selected(h), err)
	}
	before := a.inspect
	if _, err := r.Cancel(f.ctx, canceled.ID, canceled.Version); err != nil {
		t.Fatal(err)
	}
	if err := checkIngestBytes(published.FinalPath, published); err != nil {
		t.Fatal(err)
	}
	if a.inspect != before || f.scan.count() != 0 || upgradeLedger(t, f, 1).ArtifactID != nil {
		t.Fatalf("extra inspections=%d scans=%d", a.inspect-before, f.scan.count())
	}
}
