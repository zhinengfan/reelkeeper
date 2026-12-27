package download

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func reopenBTRegistry(t *testing.T, f *fixture) *Runner {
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

func interruptBTAdd(t *testing.T, f *fixture, ids []int64) (registry.DownloadJob, registry.DownloadAttempt) {
	t.Helper()
	packStep(t, f, ids, 0)
	crash := errors.New("power loss before add")
	f.cfg.Hooks = &faultHooks{boundary: "submitted_before", err: crash}
	j, _, err := f.runner(t).AdvanceJob(f.ctx, ids[0], ids...)
	f.cfg.Hooks = nil
	if !errors.Is(err, crash) || j.State != registry.JobQueued || f.adapter.submit != 0 {
		t.Fatalf("interrupted job=%s adds=%d err=%v", j.State, f.adapter.submit, err)
	}
	attempts, err := f.st.ListAttempts(f.ctx, j.ID)
	if err != nil || len(attempts) != 1 || attempts[0].SubmissionState != registry.SubmissionSubmitted || attempts[0].SubmittedAt == nil || attempts[0].Tags == nil {
		t.Fatal("missing durable send marker", err)
	}
	return j, attempts[0]
}

func TestBTNotSentRetriesAfterRestart(t *testing.T) {
	for _, mode := range []string{"single", "pack", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			var f *fixture
			var drive *testDriveClient
			var pack *selectAdapter
			switch mode {
			case "single":
				f = newFixture(t)
			case "pack":
				f, pack = packFixture(t)
				pack.addPack(t, f, "retry", 1, 3)
			case "mixed":
				f, drive = btFirstFixture(t)
			}
			f.policy.cfg.MaxAttempts = 1
			ids := packJobs(t, f, 1)
			job, old := interruptBTAdd(t, f, ids)
			r := reopenBTRegistry(t, f)
			failed, _, err := r.AdvanceJob(f.ctx, job.ID)
			if (err != nil && !errors.Is(err, ErrSelectionPending)) || failed.State != registry.JobFailed || f.adapter.submit != 0 {
				t.Fatalf("unknown add state=%s adds=%d err=%v", failed.State, f.adapter.submit, err)
			}
			retry := func() error {
				_, err := f.st.TransitionJob(f.ctx, failed.ID, failed.Version, registry.JobRequested, registry.JobTransition{})
				return err
			}
			if err := retry(); !errors.Is(err, store.ErrExists) {
				t.Fatalf("unresolved retry: %v", err)
			}
			if err := f.st.ResolveSubmission(f.ctx, old.ID, failed.Version, "not_sent"); err != nil {
				t.Fatal(err)
			}
			if err := retry(); err != nil {
				t.Fatal(err)
			}
			download, staging, err := f.st.DownloadReservations(f.ctx, "bt", old.DownloaderInstanceID, *old.ExternalID)
			if err != nil || download != 0 || staging != 0 {
				t.Fatalf("resolved generation still reserves space: download=%d staging=%d err=%v", download, staging, err)
			}
			if pack != nil {
				// A search that finds nothing must not reopen the old selection.
				candidates := pack.candidates
				pack.candidates = nil
				failed = driveRun(t, f, registry.JobFailed)
				if err := retry(); err != nil {
					t.Fatalf("old pack blocked a second retry: %v", err)
				}
				pack.candidates = candidates
			}
			if drive != nil {
				f.adapter.candidates = nil
			}
			packStep(t, f, ids, 0)
			r = reopenBTRegistry(t, f)
			if report, err := r.Recover(f.ctx); err != nil || len(report.Errors) != 0 {
				t.Fatalf("recover: %v %v", report, err)
			}
			wantState, wantBT := registry.JobDownloading, 1
			if drive != nil {
				wantState, wantBT = registry.JobCompleted, 0
			}
			driveRun(t, f, wantState)
			attempts, err := f.st.ListAttempts(f.ctx, job.ID)
			if err != nil || len(attempts) != 2 || attempts[0].Generation != old.Generation+1 || attempts[0].SubmissionState != registry.SubmissionConfirmed || f.adapter.submit != wantBT {
				t.Fatalf("retry attempts=%d adds=%d err=%v", len(attempts), f.adapter.submit, err)
			}
			prior := attempts[1]
			if prior.ID != old.ID || prior.SubmissionState != registry.SubmissionFailed || strValue(prior.FailureClass) != "operator_not_sent" ||
				prior.SubmittedAt == nil || *prior.SubmittedAt != *old.SubmittedAt || strValue(prior.Tags) != *old.Tags || strValue(attempts[0].Tags) == *old.Tags {
				t.Fatal("old send evidence lost or reused")
			}
			if events, err := f.st.CountEventsByTopic(f.ctx, "download.attempt.resolved"); err != nil || events != 1 {
				t.Fatalf("resolution events=%d err=%v", events, err)
			}
			if drive != nil && (attempts[0].Channel() != "pan" || drive.sent != 1 || drive.fetches != 1) {
				t.Fatal("retry did not follow the originally authorized channels")
			}
			if pack != nil && (pack.starts != 1 || !slices.Equal(pack.selected(*old.ExternalID), []int{1})) {
				t.Fatal("retry did not start only the authorized episode")
			}
		})
	}
}

func TestBTNotSentReleasesCanceledPackOnlyAfterResolution(t *testing.T) {
	f, a := packFixture(t)
	hash := a.addPack(t, f, "shared", 1, 3)
	ids := packJobs(t, f, 1, 2)
	j, old := interruptBTAdd(t, f, ids)
	canceled, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version)
	if !errors.Is(err, ErrSelectionPending) || canceled.State != registry.JobCanceled {
		t.Fatalf("cancel=%s err=%v", canceled.State, err)
	}
	reopenBTRegistry(t, f)
	sibling := packStep(t, f, ids, 1)
	if sibling.State != registry.JobWaiting || sibling.NextAttemptAt == nil || a.submit != 0 {
		t.Fatalf("sibling bypassed unknown add: state=%s adds=%d", sibling.State, a.submit)
	}
	if err := f.st.ResolveSubmission(f.ctx, old.ID, canceled.Version, "not_sent"); err != nil {
		t.Fatal(err)
	}
	reopenBTRegistry(t, f)
	replacement := packJobs(t, f, 1)
	packStep(t, f, replacement, 0)
	retried := packStep(t, f, replacement, 0)
	if retried.State != registry.JobDownloading || a.submit != 1 || a.starts != 1 || !slices.Equal(a.selected(hash), []int{1, 2}) {
		t.Fatalf("replacement=%s wait=%s adds=%d starts=%d selected=%v", retried.State, strValue(retried.WaitReason), a.submit, a.starts, a.selected(hash))
	}
	f.cfg.Now = func() time.Time { return time.Unix(*sibling.NextAttemptAt, 0) }
	if report, err := reopenBTRegistry(t, f).Recover(f.ctx); err != nil || len(report.Errors) != 0 || a.submit != 1 {
		t.Fatalf("recovery repeated add: %v %v adds=%d", report, err, a.submit)
	}
}
