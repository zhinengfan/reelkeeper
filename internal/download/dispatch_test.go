package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type heldAction chan struct{}

func (entered heldAction) wait(ctx context.Context) error {
	select {
	case entered <- struct{}{}:
		<-ctx.Done()
	case <-ctx.Done():
	}
	return ctx.Err()
}

func (entered heldAction) Verify(ctx context.Context, _ string, _ VerifyPolicy) (Verification, error) {
	return Verification{}, entered.wait(ctx)
}

func (entered heldAction) Notify(ctx context.Context, _ string) error {
	return entered.wait(ctx)
}

type heldDrive struct {
	*testDriveClient
	entered heldAction
}

type heldProgress struct {
	*fakeAdapter
	entered heldAction
}

func (a heldProgress) Inspect(ctx context.Context, _ ExternalHandle) (ExternalState, bool, error) {
	return ExternalState{}, false, a.entered.wait(ctx)
}

func (d heldDrive) Transfer(ctx context.Context, _ drive.OfficialShare, _ []drive.OfficialFile, _ string) (drive.OfficialTransfer, error) {
	return drive.OfficialTransfer{State: drive.Unknown}, d.entered.wait(ctx)
}

func (d heldDrive) Fetch(ctx context.Context, _ drive.OfficialTarget, _ string) (drive.OfficialFetch, error) {
	return drive.OfficialFetch{State: drive.Unknown}, d.entered.wait(ctx)
}

func startHeldRound(t *testing.T, r *Runner, entered ...<-chan struct{}) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan error, 1)
	go func() {
		_, err := r.RunDue(ctx, 0)
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("interrupted round: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("interrupted worker did not release its lock")
		}
	})
	for _, started := range entered {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("slow operation did not start")
		}
	}
	return ctx
}

func neighborDownloading(t *testing.T, f *fixture) registry.DownloadJob {
	t.Helper()
	seedPlanTitleNeighbor(t, f, 202, registry.SaveModeOn)
	name := "邻剧 S01E01.mkv"
	c := f.adapter.candidates[0]
	c.Title = "邻剧 S01E01 1080p WEB-DL"
	c.ExternalID, c.Payload = singleTorrent(t, name, c.Size)
	c.PayloadSHA256 = ""
	data := make([]byte, c.Size)
	if err := os.WriteFile(filepath.Join(f.savePath, name), data, 0600); err != nil {
		t.Fatal(err)
	}
	f.adapter.mu.Lock()
	f.adapter.candidates = []Candidate{c}
	f.adapter.fileMap[c.ExternalID] = []ExternalFile{{Name: name, Size: c.Size, Progress: 1, Priority: 1}}
	f.adapter.mu.Unlock()
	r := f.runner(t)
	report, err := r.PlanTitle(f.ctx, f.now, 202)
	if err != nil || len(report.Created) != 1 {
		t.Fatal(report, err)
	}
	job := report.Created[0]
	for i := 0; i < 2; i++ {
		job, _, err = r.AdvanceJob(f.ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if job.State != registry.JobDownloading {
		t.Fatalf("neighbor state=%s reason=%s", job.State, strValue(job.ErrorClass))
	}
	return job
}

func TestBackgroundProgressDuringSlowWork(t *testing.T) {
	for _, kind := range []string{"search", "verify", "transfer", "fetch", "scan"} {
		t.Run(kind, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			var f *fixture
			var client *testDriveClient
			if kind == "fetch" || kind == "transfer" {
				f, client, _ = remoteFixture(t, "quark")
			} else {
				f = newFixture(t)
			}
			f.cfg.Locks = fileLocks{dir: f.lockDir}
			f.plan(t)
			cfg := f.cfg
			switch kind {
			case "search":
				f.runUntil(t, f.runner(t), registry.JobSearching, 2)
				cfg.Indexer = blockedSearch{f.adapter, entered, make(chan struct{})}
			case "verify":
				f.runUntil(t, f.runner(t), registry.JobVerifying, 4)
				cfg.Verifier = heldAction(entered)
			case "fetch", "transfer":
				target := registry.JobQueued
				if kind == "fetch" {
					target = registry.JobDownloading
				}
				driveRun(t, f, target)
				cfg.Drives[1].Client = heldDrive{client, entered}
			case "scan":
				f.cfg.ScanNotifier = nil
				f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
				cfg.ScanNotifier = heldAction(entered)
			}
			r, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			r, _ = ForService(r)
			startup, stopStartup := context.WithTimeout(f.ctx, time.Second)
			rec, err := r.Recover(startup)
			stopStartup()
			if err != nil || len(rec.Errors) != 0 || len(entered) != 0 {
				t.Fatalf("startup ran slow work: errors=%d entered=%d err=%v", len(rec.Errors), len(entered), err)
			}
			ctx := startHeldRound(t, r, entered)
			other := neighborDownloading(t, f)
			guard, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			report, err := r.RunDue(guard, 0)
			if err != nil || len(report.Errors) != 0 || report.Advanced != 1 || len(report.Steps) != 1 ||
				report.Steps[0].JobID != other.ID || report.Steps[0].To != registry.JobVerifying {
				t.Fatalf("second download did not progress while %s was blocked: steps=%+v errors=%d err=%v", kind, report.Steps, len(report.Errors), err)
			}
		})
	}
}

func TestBackgroundSkipsBusyTorrent(t *testing.T) {
	f, selector := packFixture(t)
	f.cfg.Locks = fileLocks{dir: f.lockDir}
	hash := selector.addPack(t, f, "A", 11, 14)
	ids := packJobs(t, f, 12, 13)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	selector.fileMap[hash][2].Progress = 1
	if job := packStep(t, f, ids, 0); job.State != registry.JobVerifying {
		t.Fatal(job.State)
	}
	if job := packStep(t, f, ids, 1); job.State != registry.JobDownloading {
		t.Fatal(job.State)
	}
	var now atomic.Int64
	now.Store(f.now.Unix())
	f.cfg.Now = func() time.Time { return time.Unix(now.Load(), 0) }
	entered := make(chan struct{}, 1)
	f.cfg.Verifier = heldAction(entered)
	r, _ := ForService(f.runner(t))
	ctx := startHeldRound(t, r, entered)
	now.Store(f.now.Add(f.policy.DownloadConfig().PollInterval).Unix())
	seedPlanTitleNeighbor(t, f, 202, registry.SaveModeOn)
	plan, err := r.PlanTitle(ctx, f.now, 202)
	if err != nil || len(plan.Created) != 1 {
		t.Fatal(plan, err)
	}
	guard, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	rep, err := r.RunDue(guard, 0)
	if err != nil || len(rep.Errors) != 0 || len(rep.Steps) != 1 || rep.Steps[0].JobID != plan.Created[0].ID {
		t.Fatalf("a sibling on the busy torrent held up another title: steps=%+v err=%v", rep.Steps, err)
	}
}

func TestBackgroundOneTickStartsProgressAndSearch(t *testing.T) {
	f := newFixture(t)
	f.cfg.Locks = fileLocks{dir: f.lockDir}
	f.policy.cfg.MaxTasksPerRound = 2
	f.plan(t)
	r := f.runner(t)
	f.runUntil(t, r, registry.JobDownloading, 3)
	seedPlanTitleNeighbor(t, f, 202, registry.SaveModeOn)
	plan, err := r.PlanTitle(f.ctx, f.now, 202)
	if err != nil || len(plan.Created) != 1 {
		t.Fatal(plan, err)
	}
	if job, _, err := r.AdvanceJob(f.ctx, plan.Created[0].ID); err != nil || job.State != registry.JobSearching {
		t.Fatal(job.State, err)
	}
	search, progress := make(chan struct{}, 1), make(chan struct{}, 1)
	f.cfg.Indexer = blockedSearch{f.adapter, search, make(chan struct{})}
	f.cfg.Adapter = heldProgress{f.adapter, progress}
	r, _ = ForService(f.runner(t))
	ctx := startHeldRound(t, r, search, progress)
	guard, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if more, err := r.RunDue(guard, 0); err != nil || more.Advanced != 0 || len(more.Errors) != 0 {
		t.Fatal("an overlapping tick repeated work", err)
	}
}

func TestBackgroundSharesRoundBudget(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			f := newFixture(t)
			f.cfg.ScanNotifier = nil
			f.plan(t)
			f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
			progress := neighborDownloading(t, f)
			seedPlanTitleNeighbor(t, f, 303, registry.SaveModeOn)
			plan, err := f.runner(t).PlanTitle(f.ctx, f.now, 303)
			if err != nil || len(plan.Created) != 1 {
				t.Fatal(plan, err)
			}
			f.cfg.ScanNotifier = f.scan
			f.policy.cfg.MaxTasksPerRound = limit
			r, _ := ForService(f.runner(t))
			if rec, err := r.Recover(f.ctx); err != nil || len(rec.Errors) != 0 {
				t.Fatal(rec, err)
			}
			first, err := r.RunDue(f.ctx, 99)
			if err != nil || len(first.Errors) != 0 || first.Advanced != limit || f.scan.count() != 1 {
				t.Fatalf("first tick advanced=%d scans=%d errors=%d err=%v", first.Advanced, f.scan.count(), len(first.Errors), err)
			}
			want := registry.JobDownloading
			if limit == 2 {
				want = registry.JobVerifying
			}
			if job, err := f.st.GetJob(f.ctx, progress.ID); err != nil || job.State != want {
				t.Fatalf("first tick progress=%s want %s err=%v", job.State, want, err)
			}
			if job, err := f.st.GetJob(f.ctx, plan.Created[0].ID); err != nil || job.State != registry.JobRequested {
				t.Fatalf("exceeded budget: search=%s err=%v", job.State, err)
			}
			for i := limit; i < 3; i++ {
				rep, err := r.RunDue(f.ctx, 1)
				if err != nil || rep.Advanced != 1 || len(rep.Errors) != 0 {
					t.Fatal(rep, err)
				}
			}
			if job, err := f.st.GetJob(f.ctx, plan.Created[0].ID); err != nil || job.State != registry.JobSearching || f.scan.count() != 1 {
				t.Fatalf("starved search=%s scans=%d err=%v", job.State, f.scan.count(), err)
			}
		})
	}
}

func TestBackgroundRechecksCanceledSubmission(t *testing.T) {
	f := newFixture(t)
	f.adapter.autoState = false
	f.adapter.states = map[string]ExternalState{}
	f.adapter.submitErr = context.DeadlineExceeded
	r := f.runner(t)
	f.plan(t)
	job := f.runUntil(t, r, registry.JobWaiting, 4)
	if _, err := r.Cancel(f.ctx, job.ID, job.Version); err != nil {
		t.Fatal(err)
	}
	f.cfg.Now = func() time.Time { return f.now.Add(time.Hour) }
	before := f.adapter.inspect
	r = f.runner(t)
	if rep, err := r.RunDue(f.ctx, 0); err != nil || rep.Advanced != 0 || f.adapter.inspect != before {
		t.Fatal("manual run checked a canceled job", err)
	}
	r, _ = ForService(r)
	initial, err := r.latestAttempt(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := r.RunDue(f.ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	a, err := r.latestAttempt(f.ctx, job.ID)
	if err != nil || a.Rechecks != initial.Rechecks+1 || f.adapter.inspect != before+1 || f.adapter.submit != 1 {
		t.Fatalf("rechecks=%d probes=%d submits=%d err=%v", a.Rechecks, f.adapter.inspect-before, f.adapter.submit, err)
	}
}

func TestBackgroundFinishesCommitAfterDeviceChange(t *testing.T) {
	f := newFixture(t)
	hook := &faultHooks{boundary: "transaction_b_after", err: errors.New("interrupted")}
	f.cfg.Hooks = hook
	f.plan(t)
	r := f.runner(t)
	for i := 0; i < 10 && !hook.fired; i++ {
		if _, err := r.RunDue(f.ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	if !hook.fired || f.scan.count() != 0 || f.jobs(t)[0].State != registry.JobIngesting {
		t.Fatal("expected interruption after commit but before completion")
	}
	other := otherDevice{newFakeAdapter()}
	f.cfg.Adapter = other
	f.cfg.Hooks = nil
	r, _ = ForService(f.runner(t))
	if _, err := r.Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if rep, err := r.RunDue(f.ctx, 0); err != nil || len(rep.Errors) > 0 {
			t.Fatal(rep, err)
		}
	}
	if f.jobs(t)[0].State != registry.JobCompleted || f.scan.count() != 1 || other.inspect != 0 || other.submit != 0 {
		t.Fatal("committed file still depended on the old device or contacted the replacement")
	}
}

func TestBackgroundFinishesCommittedIngest(t *testing.T) {
	f := newFixture(t)
	f.cfg.ScanNotifier = nil
	f.cfg.Store = &faultStore{Store: f.st, markCleanedFail: true}
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	before, err := f.st.ListIngests(f.ctx, store.IngestFilter{})
	if err != nil || len(before) != 1 || before[0].CleanedAt != nil || before[0].ScanNotifiedAt != nil {
		t.Fatal("expected unfinished cleanup and notification", err)
	}
	f.cfg.ScanNotifier = f.scan
	r, _ := ForService(f.runner(t))
	for i := 0; i < 2; i++ {
		if _, err := r.RunDue(f.ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	after, err := f.st.GetIngest(f.ctx, before[0].ID)
	if err != nil || after.State != registry.IngestCommitted || after.CleanedAt == nil || after.ScanNotifiedAt == nil ||
		f.scan.count() != 1 || f.adapter.submit != 1 {
		t.Fatalf("cleanup=%t notified=%t scans=%d adds=%d err=%v", after.CleanedAt != nil, after.ScanNotifiedAt != nil, f.scan.count(), f.adapter.submit, err)
	}
}

type staleJobList struct {
	Store
	job registry.DownloadJob
}

func (s staleJobList) ListJobs(context.Context, store.JobFilter) ([]registry.DownloadJob, error) {
	return []registry.DownloadJob{s.job}, nil
}

func TestBackgroundDoesNotAdvanceStaleVersion(t *testing.T) {
	f := newFixture(t)
	initial := f.plan(t).Created[0]
	updated, _, err := f.runner(t).AdvanceJob(f.ctx, initial.ID)
	if err != nil || updated.State != registry.JobSearching || updated.Version != initial.Version+1 {
		t.Fatal(updated.State, err)
	}
	f.cfg.Store = staleJobList{f.st, initial}
	r, _ := ForService(f.runner(t))
	rep, err := r.RunDue(f.ctx, 0)
	if err != nil || rep.Advanced != 0 || len(rep.Errors) != 0 || f.adapter.submit != 0 {
		t.Fatalf("stale tick: advanced=%d adds=%d errors=%d err=%v", rep.Advanced, f.adapter.submit, len(rep.Errors), err)
	}
	if current := f.jobs(t)[0]; current.Version != updated.Version || current.State != registry.JobSearching {
		t.Fatal("stale tick changed a newer job")
	}
}

func TestBackgroundReleasesPendingSelection(t *testing.T) {
	f, a := packFixture(t)
	hash := a.addPack(t, f, "A", 11, 14)
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	job := packStep(t, f, ids, 0)
	a.hide = true
	if canceled, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); !errors.Is(err, ErrSelectionPending) || canceled.State != registry.JobCanceled {
		t.Fatal(canceled.State, err)
	}
	a.hide = false
	r, _ := ForService(f.runner(t))
	for i := 0; i < 2; i++ {
		if rep, err := r.RunDue(f.ctx, 0); err != nil || len(rep.Errors) > 0 || rep.Advanced > 1 {
			t.Fatal(rep, err)
		}
	}
	pending, err := f.st.PendingSelections(f.ctx, "bt", a.InstanceID(), f.policy.DownloadConfig().MaxAttempts)
	if err != nil || len(pending) != 0 || len(a.selected(hash)) != 0 || a.stops != 1 || a.submit != 1 {
		t.Fatalf("pending=%d stops=%d adds=%d err=%v", len(pending), a.stops, a.submit, err)
	}
}

type failingScan string

func (bad failingScan) Notify(_ context.Context, path string) error {
	if path == string(bad) {
		return errors.New("scan failed")
	}
	return nil
}

func TestBackgroundFailedScanDoesNotStarveNextFile(t *testing.T) {
	f := newFixture(t)
	f.cfg.ScanNotifier = nil
	f.plan(t)
	r := f.runner(t)
	f.runUntil(t, r, registry.JobCompleted, 10)
	other := neighborDownloading(t, f)
	for i := 0; i < 8 && other.State != registry.JobCompleted; i++ {
		var err error
		other, _, err = r.AdvanceJob(f.ctx, other.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.st.ListIngests(f.ctx, store.IngestFilter{States: []registry.IngestState{registry.IngestCommitted}})
	if err != nil || len(rows) != 2 || rows[0].ScanNotifiedAt != nil || rows[1].ScanNotifiedAt != nil {
		t.Fatal("expected two pending notifications", err)
	}
	f.cfg.ScanNotifier = failingScan(rows[0].FinalPath)
	r, _ = ForService(f.runner(t))
	for _, wantErrors := range []int{1, 0} {
		rep, err := r.RunDue(f.ctx, 0)
		if err != nil || rep.Advanced != 1 || len(rep.Errors) != wantErrors {
			t.Fatalf("advanced=%d errors=%d want=%d err=%v", rep.Advanced, len(rep.Errors), wantErrors, err)
		}
	}
	rows, err = f.st.ListIngests(f.ctx, store.IngestFilter{})
	if err != nil || len(rows) != 2 || rows[0].ScanNotifiedAt != nil || rows[1].ScanNotifiedAt == nil {
		t.Fatal("a failed notification prevented another file from being scanned", err)
	}
}
