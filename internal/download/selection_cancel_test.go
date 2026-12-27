package download

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestSharedAddLastCancellation(t *testing.T) {
	for _, first := range []string{"sibling", "reconcile"} {
		t.Run(first, func(t *testing.T) {
			f, a, b, hash := twoBTDevices(t)
			ids := packJobs(t, f, 2, 3)
			packStep(t, f, ids, 0)
			a.hide = true
			owner := packStep(t, f, ids, 0)
			if _, err := f.runner(t).Cancel(f.ctx, owner.ID, owner.Version); !errors.Is(err, ErrSelectionPending) {
				t.Fatal("missing add receipt was released", err)
			}
			before, err := f.runner(t).latestAttempt(f.ctx, owner.ID)
			if err != nil || before.SubmissionState != registry.SubmissionUnknown || before.Tags == nil || owner.NextAttemptAt == nil {
				t.Fatal("missing original submission", err)
			}
			a.hide = false
			f.cfg.Adapter = b
			f.cfg.Now = func() time.Time { return time.Unix(*owner.NextAttemptAt, 0) }
			r := f.reopen(t)
			if first == "reconcile" {
				if report, err := r.Recover(f.ctx); err != nil || len(report.Errors) != 0 {
					t.Fatal(report.Errors, err)
				}
			}
			peer := packStep(t, f, ids, 1)
			if peer.State != registry.JobDownloading || !slices.Equal(a.selected(hash), []int{3}) {
				t.Fatalf("sibling=%s selected=%v", peer.State, a.selected(hash))
			}
			after, err := f.st.GetAttempt(f.ctx, before.ID)
			if err != nil || after.SubmissionState != registry.SubmissionConfirmed || after.FailureClass != nil || strValue(after.Tags) != *before.Tags {
				t.Errorf("original receipt=%s hold=%s err=%v", after.SubmissionState, strValue(after.FailureClass), err)
			}
			if err := f.st.RecordRecoveryProbe(f.ctx, before, f.now.Unix(), false); !errors.Is(err, store.ErrVersionConflict) {
				t.Fatal("accepted stale add probe", err)
			}
			if _, err := f.reopen(t).Cancel(f.ctx, peer.ID, peer.Version); err != nil {
				t.Error(err)
			}
			held, err := f.st.ListJobs(f.ctx, store.JobFilter{ReservingOnly: true})
			if err != nil || len(held) != 0 || len(a.selected(hash)) != 0 || a.stops != 1 || a.starts != 1 || a.submit != 1 || b.inspect+b.submit != 0 {
				t.Fatalf("held=%d selected=%v starts=%d stops=%d adds=%d second device calls=%d err=%v", len(held), a.selected(hash), a.starts, a.stops, a.submit, b.inspect+b.submit, err)
			}
		})
	}
}

func TestManualSelectionWithPostponedSubmitter(t *testing.T) {
	f, a, hash, ids, _ := mixedSelection(t)
	packStep(t, f, ids, 0)
	a.hide = true
	follow := packStep(t, f, ids, 0)
	if follow.NextAttemptAt == nil || a.stoppedAdds != 1 || a.starts != 0 {
		t.Fatal("expected an unconfirmed stopped add")
	}
	a.hide = false
	f.cfg.Now = func() time.Time { return time.Unix(*follow.NextAttemptAt, 0) }
	day := f.now.AddDate(0, 0, 7).Format("20060102")
	if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 2, AirDate: &day}); err != nil {
		t.Fatal(err)
	}
	manual := packStep(t, f, ids, 1)
	waiting := packStep(t, f, ids, 0)
	if manual.State != registry.JobDownloading || strValue(waiting.WaitReason) != "episode_date_pending" ||
		!slices.Equal(a.selected(hash), []int{3}) || a.submit != 1 || a.starts != 1 {
		t.Fatalf("manual=%s follow=%s selected=%v adds=%d starts=%d", manual.State, strValue(waiting.WaitReason), a.selected(hash), a.submit, a.starts)
	}
	if _, err := f.runner(t).Cancel(f.ctx, manual.ID, manual.Version); err != nil || a.stops != 1 || len(a.selected(hash)) != 0 {
		t.Fatalf("manual cancellation: stops=%d selected=%v err=%v", a.stops, a.selected(hash), err)
	}
}

type failedStop struct {
	*selectAdapter
	err error
}

func (d failedStop) Stop(context.Context, ExternalHandle) error {
	d.stops++
	d.hide = errors.Is(d.err, context.DeadlineExceeded)
	return d.err
}

func TestStopReceiptBudgetAcrossRestarts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		writes int
		short  bool
	}{
		{"rejected", bt.ErrCommandNotSent, 2, false},
		{"unknown", context.DeadlineExceeded, 1, false},
		{"short_rejected", bt.ErrCommandNotSent, 2, true},
		{"short_unknown", context.DeadlineExceeded, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := packFixture(t)
			hash := a.addPack(t, f, "season", 1, 3)
			f.cfg.Adapter = failedStop{a, tc.err}
			f.cfg.Now = func() time.Time { return f.now }
			f.policy.cfg.MaxAttempts = 2
			f.policy.cfg.PollInterval = time.Minute
			ids := packJobs(t, f, 2)
			packStep(t, f, ids, 0)
			job := packStep(t, f, ids, 0)
			if tc.short {
				a.fileMap[hash][1].Progress = 1
				f.verifier.verification.Duration = time.Minute
				for range 4 {
					job = packStep(t, f, ids, 0)
					if job.State == registry.JobWaiting {
						break
					}
				}
				if job.State != registry.JobWaiting || strValue(job.ResumeState) != "searching" || a.stops != 1 {
					t.Fatalf("short file: state=%s stops=%d", job.State, a.stops)
				}
			} else if _, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); !errors.Is(err, ErrSelectionPending) || a.stops != 1 {
				t.Fatal("expected pending stop", a.stops, err)
			}
			a.hide = false
			before := a.inspect
			due := f.now.Add(time.Minute)
			for _, elapsed := range []time.Duration{0, time.Minute - time.Second, time.Second, time.Hour} {
				f.now = f.now.Add(elapsed)
				r, _ := ForService(f.reopen(t))
				if rep, err := r.RunDue(f.ctx, 1); err != nil || len(rep.Errors) != 0 {
					t.Fatal(rep.Errors, err)
				}
				if f.now.Before(due) && (a.stops != 1 || a.inspect != before) {
					t.Fatal("retried before backoff expired")
				}
			}
			receipt, err := f.runner(t).latestAttempt(f.ctx, job.ID)
			if err != nil || receipt.Rechecks != 2 || strValue(receipt.FailureClass) != "selection_pending" ||
				a.stops != tc.writes || a.starts != 1 || a.submit != 1 || !slices.Equal(a.selected(hash), []int{2}) {
				t.Fatalf("stops=%d checks=%d hold=%s selected=%v err=%v", a.stops, receipt.Rechecks, strValue(receipt.FailureClass), a.selected(hash), err)
			}
			before = a.inspect
			r, _ := ForService(f.reopen(t))
			for range 4 {
				f.now = f.now.Add(time.Hour)
				if rep, err := r.RunDue(f.ctx, 1); err != nil || len(rep.Errors) != 0 {
					t.Fatal(rep.Errors, err)
				}
			}
			if a.inspect != before || a.submit != 1 || a.stops != tc.writes {
				t.Fatalf("activity after cap: inspections=%d submits=%d stops=%d", a.inspect-before, a.submit, a.stops)
			}
			if tc.short {
				job, err = f.st.GetJob(f.ctx, job.ID)
				if err != nil || job.State != registry.JobFailed || strValue(job.ErrorClass) != "receipt_required" {
					t.Fatalf("expected operator review, got %s (%s): %v", job.State, strValue(job.ErrorClass), err)
				}
				if err := r.CheckRetry(f.ctx, job); !errors.Is(err, store.ErrExists) {
					t.Fatalf("unconfirmed stop allowed a retry: %v", err)
				}
				if err := f.st.ResolveSubmission(f.ctx, receipt.ID, job.Version, "ended"); err != nil {
					t.Fatal(err)
				}
				if err := r.CheckRetry(f.ctx, job); err != nil {
					t.Fatalf("resolved stop still blocks retry: %v", err)
				}
			}
		})
	}
}
