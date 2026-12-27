package download

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
)

func resumeDrive(t *testing.T, f *fixture, j registry.DownloadJob) {
	t.Helper()
	if j.State != registry.JobWaiting || j.NextAttemptAt == nil {
		t.Fatalf("job %d did not schedule a retry: state=%s error=%s", j.ID, j.State, strValue(j.ErrorClass))
	}
	f.now = time.Unix(*j.NextAttemptAt, 0)
	f.cfg.Now = func() time.Time { return f.now }
	if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
		t.Fatal(report, err)
	}
	if _, step, err := f.runner(t).AdvanceJob(f.ctx, j.ID); err != nil || step.To == registry.JobWaiting {
		t.Fatal(step, err)
	}
}

func rejectLowDriveFile(t *testing.T, f *fixture) registry.DownloadJob {
	t.Helper()
	f.plan(t)
	j := driveRun(t, f, registry.JobVerifying)
	f.verifier.verification.Width, f.verifier.verification.Height = 1280, 720
	out, step, err := f.runner(t).AdvanceJob(f.ctx, j.ID)
	f.verifier.verification.Width, f.verifier.verification.Height = 1920, 1080
	if err != nil || out.ID != j.ID || f.scan.count() != 0 {
		t.Fatal(step, err)
	}
	return out
}

func TestDriveReselectsAnotherHandoff(t *testing.T) {
	f := driveFixture(t, "baidu", "pan", "bt")
	qualityIntent(t, f, "2160p", "1080p")
	f.cfg.Drives[1].Provider = "aliyun"
	bad, original := handoffFixture(t, f.cfg.Drives[0], "2160p")
	_, good := handoffFixture(t, f.cfg.Drives[1], "1080p")
	j := rejectLowDriveFile(t, f)
	if err := os.Chtimes(bad, f.now, f.now); err != nil {
		t.Fatal(err)
	}
	resumeDrive(t, f, j)
	f.plan(t)
	done := driveRun(t, f, registry.JobCompleted)
	attempts, err := f.st.ListAttempts(f.ctx, j.ID)
	if err != nil || done.ID != j.ID || len(attempts) != 2 || attempts[1].DownloaderInstanceID != "north" ||
		attempts[0].DownloaderInstanceID != "south" || f.adapter.search+f.adapter.submit != 0 || f.scan.count() != 1 {
		t.Fatalf("job=%d attempts=%d BT=%d err=%v", done.ID, len(attempts), f.adapter.submit, err)
	}
	rejected := upgradeLedger(t, f, attempts[1].ID)
	if rejected.State != registry.AttemptEpisodeRejected || rejected.MeasuredWidth != 1280 || rejected.MeasuredHeight != 720 ||
		rejected.ArtifactID != nil || upgradeBytes(t, f.finalPath) != string(good) || upgradeBytes(t, bad) != string(original) {
		t.Fatal("rejected file was reused or changed, or the replacement was not published")
	}
}

func TestDriveReconsidersChangedDigestAtSamePath(t *testing.T) {
	f := driveFixture(t, "quark", "pan")
	d := f.cfg.Drives[0]
	file, data := handoffFixture(t, d, "1080p")
	j := rejectLowDriveFile(t, f)
	resumeDrive(t, f, j)
	waiting := driveRun(t, f, registry.JobWaiting)
	if waiting.AttemptNo != 1 || strValue(waiting.WaitReason) != "delivery_policy" {
		t.Fatal("same digest was retried")
	}
	data[0]++
	if handoffBytes(t, d, "1080p", data) != file {
		t.Fatal("fixture changed the filename")
	}
	resumeDrive(t, f, waiting)
	done := driveRun(t, f, registry.JobCompleted)
	if done.ID != j.ID || done.AttemptNo != 2 || upgradeBytes(t, f.finalPath) != string(data) {
		t.Fatal("changed digest was blocked by the previous file")
	}
}

func TestRemoteDriveReselectsWithinGrant(t *testing.T) {
	for _, provider := range []string{"baidu", "quark"} {
		for _, change := range []string{"fallback", "version", "revoke_bt", "revoke_all", "cancel_intent", "missing_instance"} {
			t.Run(provider+"/"+change, func(t *testing.T) {
				f, c, _ := remoteFixture(t, provider)
				j := rejectLowDriveFile(t, f)
				if j.State != registry.JobWaiting || strValue(j.ResumeState) != "searching" {
					t.Fatalf("no bounded re-selection, state=%s error=%s", j.State, strValue(j.ErrorClass))
				}
				route := f.policy.decisions[101]
				switch change {
				case "version":
					for i := range c.files {
						c.files[i].Version = "v2"
					}
				case "revoke_bt":
					route.DownloadKinds = []string{"pan"}
				case "revoke_all":
					route.DownloadKinds = nil
				case "cancel_intent":
					if _, err := f.st.CancelSaveIntent(f.ctx, *j.IntentID, *j.IntentRevision); err != nil {
						t.Fatal(err)
					}
				case "missing_instance":
					f.cfg.Drives[1].Identity = "different"
				}
				f.policy.decisions[101] = route
				f.cfg.Now = func() time.Time { return f.now.Add(time.Hour) }
				for range 14 {
					if report, err := f.runner(t).RunDue(f.ctx, 1); err != nil || len(report.Errors) != 0 {
						t.Fatal(report, err)
					}
				}
				got := f.jobs(t)[0]
				attempts, err := f.st.ListAttempts(f.ctx, j.ID)
				if err != nil || len(attempts) == 0 {
					t.Fatal(err)
				}
				wantBT, wantDrive, wantScan := 0, 1, 0
				wantState, wantReason := registry.JobCompleted, ""
				switch change {
				case "fallback":
					wantBT, wantScan = 1, 1
				case "version":
					wantDrive, wantScan = 2, 1
				case "revoke_bt":
					wantState, wantReason = registry.JobWaiting, "delivery_policy"
				case "revoke_all", "cancel_intent":
					wantState, wantReason = registry.JobFailed, "authorization"
				case "missing_instance":
					wantState, wantReason = registry.JobWaiting, "external_conflict"
				}
				reason := strValue(got.WaitReason)
				if got.State == registry.JobFailed {
					reason = strValue(got.ErrorClass)
				}
				if got.ID != j.ID || len(attempts) != 1+wantScan || got.State != wantState || reason != wantReason ||
					c.sent != wantDrive || c.fetches != wantDrive || f.adapter.submit != wantBT || f.adapter.search != wantBT || f.scan.count() != wantScan {
					t.Fatalf("job=%d state=%s reason=%s attempts=%d drive=%d/%d BT=%d/%d scans=%d", got.ID, got.State, reason, len(attempts), c.sent, c.fetches, f.adapter.search, f.adapter.submit, f.scan.count())
				}
				first := attempts[len(attempts)-1]
				for _, phase := range []string{registry.DeliveryTransfer, registry.DeliveryFetch} {
					step, err := f.st.DeliveryStep(f.ctx, first.ID, phase)
					if err != nil || step.State != registry.SubmissionConfirmed || step.ReceiptRef == "" {
						t.Fatal(step, err)
					}
				}
			})
		}
	}
}

func TestDriveRejectionSurvivesReplanning(t *testing.T) {
	for _, change := range []string{"unchanged", "refreshed_reference", "preferred", "relax", "pixels", "no_audio", "account", "version"} {
		t.Run(change, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "baidu")
			f.policy.cfg.MaxAttempts = 1
			if change == "no_audio" {
				f.verifier.verification.AudioStreams = 0
			}
			j := rejectLowDriveFile(t, f)
			f.verifier.verification.AudioStreams = 1
			if j.State != registry.JobFailed {
				t.Fatalf("attempt limit ignored: %s", j.State)
			}
			switch change {
			case "refreshed_reference":
				for i := range c.files {
					if c.files[i].ID == "wanted" {
						c.files[i].Ref = c.SelectionRef(c.files[i : i+1])
					}
				}
			case "preferred":
				qualityIntent(t, f, "2160p", "1080p")
			case "pixels", "relax", "no_audio":
				setQuality(f, "1080p", "720p")
				if change == "pixels" {
					f.policy.cfg.Verify.MinWidth = 1281
				}
			case "account":
				f.cfg.Drives[1].Identity = "another-account"
			case "version":
				for i := range c.files {
					c.files[i].Version = "new"
				}
			}
			for range 16 {
				f.plan(t)
				if report, err := f.runner(t).RunDue(f.ctx, 1); err != nil || len(report.Errors) > 0 {
					t.Fatal(report, err)
				}
			}
			wantTransfers, wantFetches, wantBT := 1, 1, 1
			switch change {
			case "version", "account":
				wantTransfers, wantFetches, wantBT = 2, 2, 0
			case "relax":
				wantTransfers, wantFetches, wantBT = 1, 2, 0
			}
			if len(f.jobs(t)) != 2 || c.sent != wantTransfers || c.fetches != wantFetches || c.checked != wantFetches || f.adapter.submit != wantBT || f.scan.count() != 1 {
				t.Fatalf("jobs=%d transfers=%d checks=%d fetches=%d BT=%d scans=%d", len(f.jobs(t)), c.sent, c.checked, c.fetches, f.adapter.submit, f.scan.count())
			}
		})
	}
}

func TestDriveCancellationOnlyProbesUnsettledSteps(t *testing.T) {
	for _, phase := range []string{"transfer_confirmed", "fetch_pending", "old_action_open", "fetch_unknown", "fetch_confirmed"} {
		t.Run(phase, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "quark")
			f.plan(t)
			j := driveRun(t, f, registry.JobQueued)
			switch phase {
			case "transfer_confirmed", "fetch_confirmed":
				if phase == "fetch_confirmed" {
					j = driveRun(t, f, registry.JobDownloading)
				}
				f.cfg.Hooks = &faultHooks{boundary: phase, err: context.Canceled}
				if _, _, err := f.runner(t).AdvanceJob(f.ctx, j.ID); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				f.cfg.Hooks = nil
			case "fetch_pending", "old_action_open":
				j = driveRun(t, f, registry.JobDownloading)
			case "fetch_unknown":
				c.fetchError = context.DeadlineExceeded
				j = driveRun(t, f, registry.JobWaiting)
			}
			a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); err != nil {
				t.Fatal(err)
			}
			if phase == "old_action_open" {
				a.FailureClass = stringPtr("action_open")
				if _, err := f.st.UpdateAttempt(f.ctx, a); err != nil {
					t.Fatal(err)
				}
				f.cfg.Drives[1].Client = nil
			}
			f.now = time.Unix(a.UpdatedAt, 0)
			f.cfg.Now = func() time.Time { return f.now }
			for range 8 {
				f.now = f.now.Add(24 * time.Hour)
				if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
					t.Fatal(report, err)
				}
			}
			open, err := f.st.UnresolvedSubmissions(f.ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			transfer, err := f.st.DeliveryStep(f.ctx, a.ID, registry.DeliveryTransfer)
			if err != nil || transfer.State != registry.SubmissionConfirmed || transfer.ReceiptRef == "" || c.sent != 1 || c.checked != 1 || f.adapter.submit+f.scan.count() != 0 {
				t.Fatal("lost transfer or repeated a completed action", err)
			}
			if phase == "fetch_unknown" {
				if len(open) != 1 || open[0] != a.ID || c.fetches != 1 || c.inspects == 0 || len(f.plan(t).Created) != 0 {
					t.Fatalf("unknown fetch released or replayed: open=%v fetch=%d inspect=%d", open, c.fetches, c.inspects)
				}
				return
			}
			wantFetches := 0
			if phase == "fetch_confirmed" {
				wantFetches = 1
			}
			if len(open) != 0 || c.inspects != 0 || c.fetches != wantFetches || len(f.plan(t).Created) != 1 {
				t.Fatalf("settled delivery still probed or reserved: open=%v fetch=%d inspect=%d", open, c.fetches, c.inspects)
			}
		})
	}
}

type refusedFetch struct{ *testDriveClient }

func (c refusedFetch) Fetch(context.Context, drive.OfficialTarget, string) (drive.OfficialFetch, error) {
	c.fetches++
	return drive.OfficialFetch{State: drive.NotSent}, drive.ErrOfficialEvidence
}

func TestDriveNotSentBackoffAndLimit(t *testing.T) {
	for _, phase := range []string{registry.DeliveryTransfer, registry.DeliveryFetch} {
		t.Run(phase, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "baidu")
			f.policy.cfg.MaxAttempts = 2
			if phase == registry.DeliveryTransfer {
				c.transferError = drive.ErrOfficialEvidence
			} else {
				f.policy.cfg.MaxAttempts = 3
				f.cfg.Drives[1].Client = refusedFetch{c}
			}
			f.plan(t)
			limit := f.policy.cfg.MaxAttempts
			for _, delay := range []time.Duration{time.Minute, 2 * time.Minute}[:limit-1] {
				j := driveRun(t, f, registry.JobWaiting)
				if strValue(j.WaitReason) != "drive_evidence" || j.NextAttemptAt == nil || *j.NextAttemptAt != f.now.Add(delay).Unix() {
					t.Fatalf("expected %s backoff after %d/%d calls, wait=%s", delay, c.sent, c.fetches, strValue(j.WaitReason))
				}
				resumeDrive(t, f, j)
			}
			failed := driveRun(t, f, registry.JobFailed)
			if strValue(failed.ErrorClass) != phase+"_not_sent" || strValue(failed.ErrorDetail) != "drive_evidence" {
				t.Fatal("missing phase or failure reason", strValue(failed.ErrorClass), strValue(failed.ErrorDetail))
			}
			for range 16 {
				f.now = f.now.Add(24 * time.Hour)
				f.plan(t)
				if report, err := f.runner(t).RunDue(f.ctx, 1); err != nil || len(report.Errors) > 0 {
					t.Fatal(report, err)
				}
			}
			a, err := f.runner(t).latestAttempt(f.ctx, failed.ID)
			if err != nil {
				t.Fatal(err)
			}
			step, err := f.st.DeliveryStep(f.ctx, a.ID, phase)
			wantCalls, wantFetch, wantSubmitted := limit, 0, 0
			if phase == registry.DeliveryFetch {
				wantCalls, wantFetch, wantSubmitted = 1, limit, 1
			}
			if err != nil || step.Checks != limit || c.sent != wantCalls || c.fetches != wantFetch || c.inspects != 0 ||
				a.SubmitCount != wantSubmitted || (a.SubmittedAt != nil) != (wantSubmitted != 0) {
				t.Fatalf("calls=%d/%d inspections=%d submitted=%d checks=%d err=%v", c.sent, c.fetches, c.inspects, a.SubmitCount, step.Checks, err)
			}
			if ids, err := f.st.UnresolvedSubmissions(f.ctx, true); err != nil || len(ids) != 0 || f.adapter.submit+f.adapter.search != 0 {
				t.Fatal("unsent action remained open or switched to BT", ids, err)
			}
		})
	}
}

func TestDriveNotSentBudgetsArePerPhase(t *testing.T) {
	f, c, _ := remoteFixture(t, "quark")
	f.policy.cfg.MaxAttempts = 2
	c.transferError = drive.ErrOfficialEvidence
	f.plan(t)
	resumeDrive(t, f, driveRun(t, f, registry.JobWaiting))
	c.transferError = nil
	f.cfg.Drives[1].Client = refusedFetch{c}
	resumeDrive(t, f, driveRun(t, f, registry.JobWaiting))
	f.cfg.Drives[1].Client = c
	j := driveRun(t, f, registry.JobCompleted)
	a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil || c.sent != 2 || c.fetches != 2 || a.SubmitCount != 2 || c.checked != 1 || c.inspects != 0 || f.scan.count() != 1 {
		t.Fatalf("calls=%d/%d submitted=%d checks=%d/%d err=%v", c.sent, c.fetches, a.SubmitCount, c.checked, c.inspects, err)
	}
}

func TestDriveUnavailableVerifierRetainsCandidate(t *testing.T) {
	for class, reason := range map[mediaprobe.ErrorClass]string{
		mediaprobe.ClassToolMissing:    "verifier_unavailable",
		mediaprobe.ClassProbeMalformed: "verification",
	} {
		t.Run(string(class), func(t *testing.T) {
			f, c, _ := remoteFixture(t, "quark")
			f.plan(t)
			f.verifier.err = &mediaprobe.Error{Class: class}
			j := driveRun(t, f, registry.JobWaiting)
			if strValue(j.WaitReason) != reason || strValue(j.ResumeState) != "verifying" {
				t.Fatal(strValue(j.WaitReason))
			}
			f.verifier.err = nil
			resumeDrive(t, f, j)
			j = driveRun(t, f, registry.JobCompleted)
			if j.AttemptNo != 1 || c.sent != 1 || c.fetches != 1 || f.adapter.submit+f.adapter.search != 0 {
				t.Fatal("verifier outage caused a duplicate or fallback")
			}
		})
	}
}
