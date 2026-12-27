package download

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type changedDriveTarget struct{ *testDriveClient }

func (c changedDriveTarget) InspectTransfer(ctx context.Context, files []drive.OfficialFile, receipt drive.OfficialTransfer) ([]drive.OfficialTarget, error) {
	targets, err := c.testDriveClient.InspectTransfer(ctx, files, receipt)
	if len(targets) > 0 {
		targets[0].ID = "unrelated"
	}
	return targets, err
}

func TestDriveRetryAfterOperatorResolution(t *testing.T) {
	for _, tc := range []struct {
		boundary, outcome string
		changed           bool
	}{
		{"transfer_reserved", "not_sent", false},
		{"fetch_reserved", "not_sent", false},
		{"fetch_timeout", "ended", false},
		{"changed_target", "ended", true},
	} {
		t.Run(tc.boundary, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "baidu")
			f.policy.cfg.MaxAttempts = 2
			if tc.outcome == "not_sent" {
				f.cfg.Hooks = &faultHooks{boundary: tc.boundary, err: context.Canceled}
			} else {
				c.fetchError = context.DeadlineExceeded
			}
			f.plan(t)
			now := f.now
			f.cfg.Now = func() time.Time { return now }
			run := func(r *Runner) registry.DownloadJob {
				t.Helper()
				for i := 0; i < 14; i++ {
					now = now.Add(time.Hour)
					report, err := r.RunDue(f.ctx, 1)
					if err != nil || f.cfg.Hooks == nil && len(report.Errors) != 0 {
						t.Fatal("could not advance job", err, report.Errors)
					}
					if job := f.jobs(t)[0]; job.State.ClosesCoordinate() {
						return job
					}
				}
				t.Fatal("delivery failed to settle")
				return registry.DownloadJob{}
			}
			j := run(f.runner(t))
			attempts, err := f.st.ListAttempts(f.ctx, j.ID)
			if err != nil || len(attempts) != 1 || j.State != registry.JobFailed || attempts[0].SubmissionState != registry.SubmissionUnknown {
				t.Fatal("expected one failed job with an unknown receipt", err)
			}
			old := attempts[0]
			transfer, err := f.st.DeliveryStep(f.ctx, old.ID, registry.DeliveryTransfer)
			if err != nil || tc.boundary != "transfer_reserved" && transfer.State != registry.SubmissionConfirmed {
				t.Fatal("expected a durable transfer step", err)
			}
			if tc.outcome == "not_sent" && (c.fetches != 0 || tc.boundary == "transfer_reserved" && c.sent != 0) {
				t.Fatal("test hook missed the pre-send boundary")
			}
			retry := func() error {
				_, err := f.st.TransitionJob(f.ctx, j.ID, j.Version, registry.JobRequested, registry.JobTransition{})
				return err
			}
			if err := retry(); !errors.Is(err, store.ErrExists) {
				t.Fatal("unresolved attempt must still reserve this episode", err)
			}
			if err := f.st.ResolveSubmission(f.ctx, old.ID, j.Version, tc.outcome); err != nil {
				t.Fatal(err)
			}
			c.fetchError = nil
			f.cfg.Hooks = nil
			if tc.changed {
				f.cfg.Drives[1].Client = changedDriveTarget{c}
			}
			if err := retry(); err != nil {
				t.Fatal(err)
			}
			checks, fetches := c.checked, c.fetches
			got := run(f.reopen(t))
			attempts, err = f.st.ListAttempts(f.ctx, j.ID)
			if err != nil || len(attempts) != 2 || got.AttemptNo != 2 || attempts[1].ID != old.ID || attempts[1].SubmissionState != registry.SubmissionFailed || strValue(attempts[1].FailureClass) != "operator_"+tc.outcome {
				t.Fatal("retry must create a new generation and preserve the resolved one", got.State, err)
			}
			if c.sent != 1 || c.checked <= checks || f.adapter.submit != 0 {
				t.Fatalf("expected one transfer with a fresh identity check, got sends=%d checks=%d BT=%d", c.sent, c.checked-checks, f.adapter.submit)
			}
			if transfer.State == registry.SubmissionConfirmed {
				saved, err := f.st.DeliveryStep(f.ctx, old.ID, registry.DeliveryTransfer)
				if err != nil || saved != transfer {
					t.Fatal("lost the original confirmed transfer", err)
				}
			}
			if tc.changed {
				if got.State != registry.JobFailed || c.fetches != fetches || f.scan.count() != 0 {
					t.Fatal("accepted a different target after retry")
				}
			} else if got.State != registry.JobCompleted || c.fetches != fetches+1 || f.scan.count() != 1 {
				t.Fatal("expected exactly one fetch and publication after retry", got.State, c.fetches-fetches)
			}
		})
	}
}
