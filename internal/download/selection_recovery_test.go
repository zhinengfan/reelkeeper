package download

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type versionProbeAdapter struct {
	*selectAdapter
	qb *bt.QBClient
}

func (a versionProbeAdapter) Start(ctx context.Context, h ExternalHandle) error {
	if err := a.qb.Start(ctx, h.ID); err != nil {
		return err
	}
	return a.selectAdapter.Start(ctx, h)
}

func (a versionProbeAdapter) Stop(ctx context.Context, h ExternalHandle) error {
	if err := a.qb.Stop(ctx, h.ID); err != nil {
		return err
	}
	return a.selectAdapter.Stop(ctx, h)
}

func TestRetryOnlyWhenVersionProbePreventedCommand(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 11, 14)
	var probes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			fmt.Fprint(w, "Ok.")
		case "/api/v2/app/version":
			probes++
			if probes%2 == 1 {
				http.Error(w, "version unavailable", 503)
				return
			}
			fmt.Fprint(w, "v5.1.0")
		case "/api/v2/torrents/start", "/api/v2/torrents/stop":
			if r.FormValue("hashes") != h || r.Method != "POST" {
				t.Error("wrong command")
			}
			fmt.Fprint(w, "Ok.")
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()
	qb, err := bt.NewQB(bt.QBConfig{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Adapter = versionProbeAdapter{a, qb}
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	job := packStep(t, f, ids, 0)
	if job.State != registry.JobWaiting || job.NextAttemptAt == nil || a.starts != 0 {
		t.Fatalf("after failed version lookup: %+v", job)
	}
	next := time.Unix(*job.NextAttemptAt, 0)
	f.cfg.Now = func() time.Time { return next }
	packStep(t, f, ids, 0)
	job = packStep(t, f, ids, 0)
	if job.State != registry.JobDownloading || a.starts != 1 || a.submit != 1 {
		t.Fatalf("lost start: %s starts=%d adds=%d", job.State, a.starts, a.submit)
	}
	if canceled, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); !errors.Is(err, ErrSelectionPending) || canceled.State != registry.JobCanceled || a.stops != 0 {
		t.Fatalf("lost cancellation: %+v %v", canceled, err)
	}
	before := a.inspect
	if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) > 0 || a.inspect != before || a.stops != 0 {
		t.Fatalf("retried during stop backoff: checks=%d stops=%d errors=%v err=%v", a.inspect-before, a.stops, report.Errors, err)
	}
	next = next.Add(f.policy.DownloadConfig().PollInterval)
	for i := 0; i < 2; i++ {
		if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) > 0 {
			t.Fatalf("recovery: %+v %v", report, err)
		}
	}
	if a.stops != 1 || a.starts != 1 || len(a.selected(h)) != 0 {
		t.Fatalf("stop not recovered: %d %v", a.stops, a.selected(h))
	}
}

func TestAddingThenCancelingNeverStrandsPriorSelection(t *testing.T) {
	for _, when := range []string{"before stop", "after stop", "retry after cancel"} {
		t.Run(when, func(t *testing.T) {
			f, a := packFixture(t)
			h := a.addPack(t, f, "A", 11, 14)
			monitor := &pathSpace{calls: map[string]int64{}}
			f.cfg.Capacity = monitor
			original := packJobs(t, f, 13, 14)
			packStep(t, f, original, 0)
			packStep(t, f, original, 0)
			more := packJobs(t, f, 12)
			packStep(t, f, more, 0)
			if when == "before stop" {
				monitor.blocked = f.savePath
			} else {
				f.cfg.Hooks = selectionHook(func() { monitor.blocked = f.savePath })
			}
			adding := packStep(t, f, more, 0)
			if adding.State != registry.JobWaiting || a.starts != 1 || when == "before stop" && a.stops != 0 {
				t.Fatalf("unexpected disruption state=%s stops=%d starts=%d", adding.State, a.stops, a.starts)
			}
			f.cfg.Hooks = nil
			if when != "retry after cancel" {
				monitor.blocked = ""
			}
			cancel, err := f.runner(t).Cancel(f.ctx, adding.ID, adding.Version)
			if cancel.State != registry.JobCanceled || when == "retry after cancel" && !errors.Is(err, ErrSelectionPending) || when != "retry after cancel" && err != nil {
				t.Fatalf("cancel=%s %v", cancel.State, err)
			}
			monitor.blocked = ""
			for i := 0; i < 2; i++ {
				if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) > 0 {
					t.Fatalf("recover: %+v %v", report, err)
				}
			}
			if a.starts != 1+a.stops || a.submit != 1 || !torrentRunning(a.states[h].State) || !slices.Equal(a.selected(h), []int{13, 14}) {
				t.Fatalf("prior transfer not restored: starts=%d stops=%d selected=%v state=%s", a.starts, a.stops, a.selected(h), a.states[h].State)
			}
			for i := range original {
				if j := packStep(t, f, original, i); j.State != registry.JobDownloading {
					t.Fatalf("stranded E%d, state %s", 13+i, j.State)
				}
			}
		})
	}
}

type rejectedAdd struct{ *selectAdapter }

func (a rejectedAdd) Submit(context.Context, SubmitRequest) error {
	return bt.ErrCommandNotSent
}

func TestStoppedAddPreflightDoesNotLeaveUnknownSubmission(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 11, 14)
	f.cfg.Adapter = rejectedAdd{a}
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	job := packStep(t, f, ids, 0)
	attempt, err := f.runner(t).latestAttempt(f.ctx, job.ID)
	if err != nil || attempt.SubmittedAt != nil || attempt.SubmitCount != 0 || job.NextAttemptAt == nil || a.submit != 0 {
		t.Fatalf("preflight consumed submission: count=%d %v", attempt.SubmitCount, err)
	}
	f.cfg.Adapter = a
	next := time.Unix(*job.NextAttemptAt, 0)
	f.cfg.Now = func() time.Time { return next }
	packStep(t, f, ids, 0)
	job = packStep(t, f, ids, 0)
	if job.State != registry.JobDownloading || a.submit != 1 || a.starts != 1 || !slices.Equal(a.selected(h), []int{12}) {
		t.Fatalf("not retried: %s adds=%d starts=%d", job.State, a.submit, a.starts)
	}
}

func TestSharedReadbackConfirmsSubmitterWaitingForVisibility(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 11, 14)
	ids := packJobs(t, f, 12, 13)
	packStep(t, f, ids, 0)
	a.hide = true
	got := packStep(t, f, ids, 0)
	if got.State != registry.JobWaiting || got.NextAttemptAt == nil {
		t.Fatal(got.State)
	}
	a.hide = false
	if sibling := packStep(t, f, ids, 1); sibling.State != registry.JobWaiting || sibling.NextAttemptAt == nil || *sibling.NextAttemptAt != *got.NextAttemptAt || a.starts != 0 {
		t.Fatal("sibling bypassed original receipt backoff")
	}
	f.cfg.Now = func() time.Time { return time.Unix(*got.NextAttemptAt, 0) }
	packStep(t, f, ids, 1)
	packStep(t, f, ids, 1)
	for _, job := range f.jobs(t) {
		if job.State != registry.JobDownloading || a.submit != 1 || a.starts != 1 || !slices.Equal(a.selected(h), []int{12, 13}) {
			t.Fatalf("stale confirmation E%d=%s adds=%d starts=%d", *job.Episode, job.State, a.submit, a.starts)
		}
	}
}

func TestFailedInitialReadbackDoesNotStrandSiblings(t *testing.T) {
	f, a := packFixture(t)
	first := a.addPack(t, f, "A", 1, 14)
	other := a.addPack(t, f, "B", 11, 14)
	a.candidates[0].Seeders = 100
	a.ignore = true
	ids := packJobs(t, f, 12, 13)
	packStep(t, f, ids, 0)
	for i := range ids {
		j := packStep(t, f, ids, i)
		if j.ResumeState == nil || *j.ResumeState != "searching" || a.starts != 0 {
			t.Fatalf("no fallback for E%d state=%s", 12+i, j.State)
		}
	}
	a.ignore = false
	next := f.now.Add(24 * time.Hour)
	f.cfg.Now = func() time.Time { return next }
	for i := range ids {
		packStep(t, f, ids, i)
	}
	packStep(t, f, ids, 0)
	pending, err := f.st.PendingSelections(f.ctx, "bt", a.InstanceID(), f.policy.DownloadConfig().MaxAttempts)
	if err != nil || len(pending) != 0 || a.submit != 2 || a.starts != 1 || a.states[first].State != "stoppedDL" || !slices.Equal(a.selected(other), []int{12, 13}) {
		t.Fatalf("pending=%v err=%v adds=%d starts=%d selected=%v", pending, err, a.submit, a.starts, a.selected(other))
	}
}

func TestAddingAfterPublicationRetainsCompletedSiblings(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "B", 12, 14)
	ids := packJobs(t, f, 13, 14)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	a.fileMap[h][0].Progress, a.fileMap[h][1].Progress = 1, 1
	for i := range ids {
		for step := 0; step < 4; step++ {
			packStep(t, f, ids, i)
		}
		if state := upgradeLedger(t, f, int64(i+1)).State; state != registry.AttemptEpisodePublished {
			t.Fatalf("before adding another episode: %s", state)
		}
	}
	more := packJobs(t, f, 12)
	packStep(t, f, more, 0)
	j := packStep(t, f, more, 0)
	if j.State != registry.JobDownloading || a.submit != 1 || !slices.Equal(a.selected(h), []int{12, 13, 14}) {
		t.Fatalf("append during publication: %s adds=%d selected=%v", j.State, a.submit, a.selected(h))
	}
	for i := range ids {
		for step := 0; step < 2; step++ {
			if packStep(t, f, ids, i).State == registry.JobCompleted {
				break
			}
		}
		if state := upgradeLedger(t, f, int64(i+1)).State; state != registry.AttemptEpisodeRegistered {
			t.Fatalf("sibling after append: %s", state)
		}
	}
}

type delayedSelection struct {
	*selectAdapter
	stale      []ExternalFile
	rejections int
}

func (a *delayedSelection) SetFilePriority(ctx context.Context, h ExternalHandle, ids []int, priority int) error {
	if a.writes > 0 {
		a.rejections++
		return bt.ErrCommandNotSent
	}
	a.stale = slices.Clone(a.fileMap[h.ID])
	return a.selectAdapter.SetFilePriority(ctx, h, ids, priority)
}

func (a *delayedSelection) ListFiles(ctx context.Context, h ExternalHandle) ([]ExternalFile, error) {
	if a.stale != nil {
		files := a.stale
		a.stale = nil
		return files, nil
	}
	return a.selectAdapter.ListFiles(ctx, h)
}

func TestDelayedSelectionWithdrawal(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 11, 14)
	f.policy.cfg.MaxAttempts = 2
	f.policy.cfg.PollInterval = time.Minute
	f.cfg.Now = func() time.Time { return f.now }
	d := &delayedSelection{selectAdapter: a}
	f.cfg.Adapter = d
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if j.State != registry.JobWaiting || strValue(j.ResumeState) != "searching" || d.rejections != 1 {
		t.Fatalf("fallback=%s resume=%s withdrawals=%d", j.State, strValue(j.ResumeState), d.rejections)
	}
	for _, advance := range []time.Duration{0, time.Minute, time.Hour, time.Hour} {
		f.now = f.now.Add(advance)
		r := f.reopen(t)
		if report, err := r.Recover(f.ctx); err != nil || len(report.Errors) > 0 {
			t.Fatal(report.Errors, err)
		}
		if advance == 0 && d.rejections != 1 {
			t.Fatal("retried the withdrawal before backoff expired")
		}
	}
	receipt, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil || receipt.SubmissionState != registry.SubmissionConfirmed || receipt.Rechecks != 2 || strValue(receipt.FailureClass) != "selection_pending" {
		t.Fatalf("add=%s checks=%d hold=%s err=%v", receipt.SubmissionState, receipt.Rechecks, strValue(receipt.FailureClass), err)
	}
	if d.rejections != 2 || a.starts != 0 || a.submit != 1 || !torrentStopped(a.states[h].State) {
		t.Fatalf("withdrawals=%d starts=%d adds=%d", d.rejections, a.starts, a.submit)
	}
}
