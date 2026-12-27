package download

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type receiptDevice struct {
	*selectAdapter
	mode   string
	checks int
}

func (d *receiptDevice) Submit(ctx context.Context, q SubmitRequest) error {
	if err := d.selectAdapter.Submit(ctx, q); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

func (d *receiptDevice) Inspect(ctx context.Context, h ExternalHandle) (ExternalState, bool, error) {
	state, ok, err := d.selectAdapter.Inspect(ctx, h)
	if d.submit == 0 {
		return state, ok, err
	}
	d.checks++
	switch d.mode {
	case "missing":
		return ExternalState{}, false, nil
	case "unowned":
		state.Tags = []string{"other"}
	}
	return state, ok, err
}

func receiptFixture(t *testing.T, pack bool, mode string) (*fixture, *receiptDevice, registry.DownloadJob) {
	t.Helper()
	f := newFixture(t)
	a := &selectAdapter{fakeAdapter: f.adapter}
	if pack {
		f, a = packFixture(t)
		a.addPack(t, f, "group", 1, 3)
	}
	d := &receiptDevice{selectAdapter: a, mode: mode}
	f.cfg.Adapter = d
	f.policy.cfg.MaxAttempts = 2
	f.cfg.Now = func() time.Time { return f.now }
	ids := packJobs(t, f, 1)
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if j.State != registry.JobWaiting || j.NextAttemptAt == nil {
		t.Fatalf("expected first wait, state=%s", j.State)
	}
	return f, d, j
}

func TestBTReceiptChecksAreBounded(t *testing.T) {
	for _, tc := range []struct {
		name         string
		pack, cancel bool
		mode         string
	}{
		{"foreign_single", false, false, "unowned"},
		{"foreign_pack", true, false, "unowned"},
		{"canceled_missing", true, true, "missing"},
		{"canceled_foreign", true, true, "unowned"},
		{"unseen_pack", true, false, "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d, j := receiptFixture(t, tc.pack, tc.mode)
			if tc.cancel {
				if c, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); !errors.Is(err, ErrSelectionPending) || c.State != registry.JobCanceled {
					t.Fatal(c.State, err)
				}
			}
			r, _ := ForService(f.reopen(t))
			for i := 0; i < 12; i++ {
				if i == 1 {
					f.now = time.Unix(*j.NextAttemptAt, 0)
				}
				if i > 1 {
					f.now = f.now.Add(time.Hour)
				}
				if rep, err := r.RunDue(f.ctx, 2); err != nil || len(rep.Errors) != 0 {
					t.Fatal(rep.Errors, err)
				}
				if i == 0 && d.checks != 1 {
					t.Errorf("checked before backoff expired: %d", d.checks)
				}
				if i == 5 {
					manual := f.reopen(t)
					if _, err := manual.Recover(f.ctx); err != nil {
						t.Fatal(err)
					}
					r, _ = ForService(manual)
				}
			}
			a, err := r.latestAttempt(f.ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			last := f.jobs(t)[0]
			if a.SubmissionState != registry.SubmissionUnknown || a.Rechecks != 2 || d.checks != 2 || d.submit != 1 || d.writes+d.starts+d.stops != 0 ||
				tc.cancel && last.State != registry.JobCanceled || !tc.cancel && (last.State != registry.JobFailed || strValue(last.ErrorClass) != "receipt_required") {
				t.Fatalf("state=%s error=%s receipt=%s checked=%d stored=%d submitted=%d writes=%d", last.State, strValue(last.ErrorClass), a.SubmissionState, d.checks, a.Rechecks, d.submit, d.writes)
			}
			if ids, err := f.st.UnresolvedSubmissions(f.ctx, true); err != nil || len(ids) != 1 || ids[0] != a.ID {
				t.Fatalf("lost unsettled attempt: %v %v", ids, err)
			}
		})
	}
}

func TestBTClosedSelectionUsesLateReceipt(t *testing.T) {
	f, d, j := receiptFixture(t, true, "missing")
	if c, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); !errors.Is(err, ErrSelectionPending) || c.State != registry.JobCanceled {
		t.Fatal(c.State, err)
	}
	d.mode = "visible"
	f.now = time.Unix(*j.NextAttemptAt, 0)
	r, _ := ForService(f.reopen(t))
	for range 6 {
		if report, err := r.RunDue(f.ctx, 1); err != nil || len(report.Errors) > 0 {
			t.Fatal(report, err)
		}
	}
	a, err := r.latestAttempt(f.ctx, j.ID)
	if err != nil || a.SubmissionState != registry.SubmissionConfirmed || a.FailureClass != nil || a.ExternalID == nil || len(d.selected(*a.ExternalID)) != 0 || d.submit != 1 || d.starts+d.stops != 0 {
		t.Fatalf("receipt=%s failure=%s checks=%d submission=%d writes=%d err=%v", a.SubmissionState, strValue(a.FailureClass), d.checks, d.submit, d.writes, err)
	}
}

func TestBTSharedSelectionHasOneReceiptBudget(t *testing.T) {
	for _, mode := range []string{"unowned", "missing"} {
		t.Run(mode, func(t *testing.T) {
			f, a := packFixture(t)
			a.addPack(t, f, "paired", 1, 3)
			d := &receiptDevice{selectAdapter: a, mode: mode}
			f.cfg.Adapter = d
			f.policy.cfg.MaxAttempts = 2
			f.cfg.Now = func() time.Time { return f.now }
			ids := packJobs(t, f, 1, 2)
			packStep(t, f, ids, 0)
			first := packStep(t, f, ids, 0)
			if first.State != registry.JobWaiting || d.checks != 1 {
				t.Fatal(first.State, d.checks)
			}
			r, _ := ForService(f.reopen(t))
			for range 24 {
				f.now = f.now.Add(time.Hour)
				if rep, err := r.RunDue(f.ctx, 2); err != nil || len(rep.Errors) != 0 {
					t.Fatal(rep.Errors, err)
				}
			}
			owner, err := r.latestAttempt(f.ctx, first.ID)
			if err != nil || owner.SubmissionState != registry.SubmissionUnknown || owner.Rechecks != 2 || d.checks != 2 || d.submit != 1 || d.writes+d.starts+d.stops != 0 {
				t.Fatalf("receipt=%s checks=%d stored=%d adds=%d writes=%d err=%v", owner.SubmissionState, d.checks, owner.Rechecks, d.submit, d.writes, err)
			}
		})
	}
}
