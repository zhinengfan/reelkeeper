package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestDriveHandoffDigestRecovery(t *testing.T) {
	for _, change := range []string{"other_drive", "correct_manifest", "correct_file", "limit"} {
		t.Run(change, func(t *testing.T) {
			f := driveFixture(t, "baidu", "pan")
			f.policy.cfg.SkipFailedSources, f.policy.cfg.MaxAttempts = true, 2
			qualityIntent(t, f, "2160p", "1080p")
			first := f.cfg.Drives[0]
			file, original := handoffFixture(t, first, "2160p")
			manifest := filepath.Join(first.Root, ".rk-ready", "101-s1-e1.json")
			valid := upgradeBytes(t, manifest)
			replacement := bytes.Repeat([]byte("x"), len(original))
			sum := fmt.Sprintf("%x", sha256.Sum256(original))
			wrong := fmt.Sprintf("%x", sha256.Sum256(replacement))
			if err := os.WriteFile(manifest, []byte(strings.Replace(valid, sum, wrong, 1)), 0600); err != nil {
				t.Fatal(err)
			}
			want := original
			if change == "other_drive" {
				f.cfg.Drives[1].Provider = "aliyun"
				_, want = handoffFixture(t, f.cfg.Drives[1], "1080p")
			}
			if change == "limit" {
				f.policy.cfg.MaxAttempts = 1
			}
			f.plan(t)
			job := driveRun(t, f, registry.JobDownloading)
			out, step, err := f.runner(t).AdvanceJob(f.ctx, job.ID)
			if err != nil || step.Reason != "handoff_digest" || upgradeBytes(t, file) != string(original) {
				t.Fatalf("bad digest resumed %s with %s: %v", strValue(out.ResumeState), step.Reason, err)
			}
			a, err := f.reopen(t).latestAttempt(f.ctx, job.ID)
			if err != nil || a.SubmissionState != registry.SubmissionFailed || upgradeLedger(t, f, a.ID).State != registry.AttemptEpisodeRejected {
				t.Fatal("rejected delivery retained its reservation", err)
			}
			if change == "limit" {
				if out.State != registry.JobFailed || out.AttemptNo != 1 || f.scan.count() != 0 {
					t.Fatal("digest failure escaped the attempt limit")
				}
				return
			}
			resumeDrive(t, f, out)
			if change != "other_drive" {
				wait := driveRun(t, f, registry.JobWaiting)
				if wait.AttemptNo != 1 || strValue(wait.WaitReason) != "delivery_policy" {
					t.Fatal("unchanged bad handoff consumed the second attempt")
				}
				if change == "correct_manifest" {
					err = os.WriteFile(manifest, []byte(valid), 0600)
				} else {
					if err = os.WriteFile(file+".new", replacement, 0600); err == nil {
						err = os.Rename(file+".new", file)
					}
					want, original = replacement, replacement
				}
				if err != nil {
					t.Fatal(err)
				}
				resumeDrive(t, f, wait)
			}
			done := driveRun(t, f, registry.JobCompleted)
			if done.ID != job.ID || done.AttemptNo != 2 || f.scan.count() != 1 ||
				upgradeBytes(t, f.finalPath) != string(want) || upgradeBytes(t, file) != string(original) {
				t.Fatalf("attempts=%d scans=%d, wrong file selected or changed", done.AttemptNo, f.scan.count())
			}
		})
	}
}

func TestDriveHandoffKeepsSelection(t *testing.T) {
	for _, mode := range []string{"read_interrupted", "manual_file"} {
		t.Run(mode, func(t *testing.T) {
			f := driveFixture(t, "baidu", "pan", "bt")
			f.policy.cfg.SkipFailedSources = true
			d := f.cfg.Drives[0]
			file, original := handoffFixture(t, d, "1080p")
			handoffFixture(t, f.cfg.Drives[1], "1080p")
			writeSameFile := func(data []byte) {
				t.Helper()
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, f.now, f.now); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "manual_file" {
				writeSameFile(original)
				req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, DriveID: d.ID, File: filepath.Base(file)}
				if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req); err != nil {
					t.Fatal(err)
				}
				driveRun(t, f, registry.JobDownloading)
				writeSameFile(bytes.Repeat([]byte("x"), len(original)))
			} else {
				f.plan(t)
				driveRun(t, f, registry.JobDownloading)
				if err := os.Rename(file, file+".hidden"); err != nil {
					t.Fatal(err)
				}
			}
			wait := driveRun(t, f, registry.JobWaiting)
			if strValue(wait.ResumeState) != "downloading" || strValue(wait.WaitReason) != "handoff_changed" {
				t.Fatal("lost the selected file")
			}
			f.reopen(t)
			if mode == "manual_file" {
				writeSameFile(original)
			} else if err := os.Rename(file+".hidden", file); err != nil {
				t.Fatal(err)
			}
			resumeDrive(t, f, wait)
			done := driveRun(t, f, registry.JobCompleted)
			if done.AttemptNo != 1 || f.adapter.submit != 0 || f.scan.count() != 1 || upgradeBytes(t, f.finalPath) != string(original) {
				t.Fatal("retried on another source")
			}
		})
	}
}

func TestDriveUnknownBudgetSurvivesClosure(t *testing.T) {
	for _, phase := range []string{registry.DeliveryTransfer, registry.DeliveryFetch} {
		for _, closeAt := range []string{"exhausted", "canceled"} {
			t.Run(phase+"/"+closeAt, func(t *testing.T) {
				f, c, _ := remoteFixture(t, "quark")
				f.policy.cfg.MaxAttempts = 2
				f.cfg.Now = func() time.Time { return f.now }
				if phase == registry.DeliveryTransfer {
					c.lost = true
				} else {
					c.fetchError = context.DeadlineExceeded
				}
				f.plan(t)
				job := driveRun(t, f, registry.JobWaiting)
				if closeAt == "canceled" {
					if _, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); err != nil {
						t.Fatal(err)
					}
				} else {
					resumeDrive(t, f, job)
					job = driveRun(t, f, registry.JobFailed)
					if strValue(job.ErrorClass) != phase+"_unresolved" {
						t.Fatal(strValue(job.ErrorClass))
					}
				}
				a, err := f.reopen(t).latestAttempt(f.ctx, job.ID)
				if err != nil {
					t.Fatal(err)
				}
				f.now = time.Unix(a.UpdatedAt, 0)
				for range 5 {
					f.now = f.now.Add(time.Hour)
					svc, _ := ForService(f.runner(t))
					if report, err := svc.RunDue(f.ctx, 1); err != nil || len(report.Errors) != 0 {
						t.Fatal(report, err)
					}
					if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
						t.Fatal(report, err)
					}
					if len(f.plan(t).Created) != 0 {
						t.Fatal("unresolved action released the episode")
					}
				}
				ids, err := f.st.UnresolvedSubmissions(f.ctx, true)
				if err != nil || len(ids) != 1 || c.sent != 1 || f.adapter.submit+f.scan.count() != 0 {
					t.Fatal("unresolved action lost or resent", ids, err)
				}
				step, err := f.st.DeliveryStep(f.ctx, ids[0], phase)
				wantChecks, wantFetches, wantInspects := 2, 0, 0
				if phase == registry.DeliveryFetch {
					wantChecks, wantFetches, wantInspects = 1, 1, 1
				}
				if err != nil || step.Checks != 2 || c.checked != wantChecks || c.fetches != wantFetches || c.inspects != wantInspects {
					t.Fatalf("transfer checks=%d fetches=%d fetch checks=%d durable checks=%d err=%v", c.checked, c.fetches, c.inspects, step.Checks, err)
				}
				if _, err := f.st.CreateJob(f.ctx, registry.DownloadJob{TMDBID: 101, MediaType: "tv", Season: intPtr(1), Episode: intPtr(1),
					Authorization: registry.JobAuthorizationManual, TargetQuality: "2160p"}); !errors.Is(err, store.ErrExists) {
					t.Fatal("another job can take the episode", err)
				}
			})
		}
	}
}

func TestDriveCancellationKeepsNextCheck(t *testing.T) {
	f, c, _ := remoteFixture(t, "baidu")
	f.policy.cfg.MaxAttempts = 3
	f.cfg.Now = func() time.Time { return f.now }
	c.lost = true
	f.plan(t)
	resumeDrive(t, f, driveRun(t, f, registry.JobWaiting))
	wait := driveRun(t, f, registry.JobWaiting)
	if wait.NextAttemptAt == nil || *wait.NextAttemptAt != f.now.Add(2*time.Minute).Unix() || c.checked != 2 {
		t.Fatal("second transfer check did not back off")
	}
	if _, err := f.runner(t).Cancel(f.ctx, wait.ID, wait.Version); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int64{-1, 0, 3600} {
		f.now = time.Unix(*wait.NextAttemptAt+offset, 0)
		if report, err := f.reopen(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
			t.Fatal(report, err)
		}
		want := 3
		if offset < 0 {
			want = 2
		}
		if c.checked != want || c.sent != 1 || c.fetches != 0 {
			t.Fatalf("offset=%d checks=%d want=%d sends=%d fetches=%d", offset, c.checked, want, c.sent, c.fetches)
		}
	}
}

func TestDriveUnknownBeforeWaitIsDurable(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			f, c, _ := remoteFixture(t, "baidu")
			f.policy.cfg.MaxAttempts = limit
			c.fetchError = context.DeadlineExceeded
			f.plan(t)
			j := driveRun(t, f, registry.JobDownloading)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			f.cfg.Hooks = revokeAt{"fetch_returned", cancel}
			if _, _, err := f.runner(t).AdvanceJob(ctx, j.ID); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			f.cfg.Hooks = nil
			out, _, err := f.reopen(t).AdvanceJob(f.ctx, j.ID)
			if err != nil || c.inspects != 0 || c.fetches != 1 {
				t.Fatal("an interrupted wait bypassed the check limit or backoff", err, c.inspects, c.fetches)
			}
			if limit == 1 && (out.State != registry.JobFailed || strValue(out.ErrorClass) != "fetch_unresolved") ||
				limit == 2 && (out.State != registry.JobWaiting || out.NextAttemptAt == nil || *out.NextAttemptAt != f.now.Add(time.Minute).Unix()) {
				t.Fatal(out.State, strValue(out.ErrorClass))
			}
		})
	}
}

func TestDriveCancellationCanSettleLateReceipt(t *testing.T) {
	for _, point := range []string{"transfer_accepted", "fetch_returned"} {
		t.Run(point, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "baidu")
			f.plan(t)
			j := driveRun(t, f, registry.JobQueued)
			wantFetches := 0
			if point == "fetch_returned" {
				j = driveRun(t, f, registry.JobDownloading)
				wantFetches = 1
			}
			f.cfg.Hooks = &faultHooks{boundary: point, err: context.Canceled}
			if _, _, err := f.runner(t).AdvanceJob(f.ctx, j.ID); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			f.cfg.Hooks = nil
			a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			reject := registry.JobTransition{RejectedAttempt: a.ID, ErrorClass: "handoff_digest"}
			if _, err := f.st.TransitionJob(f.ctx, j.ID, j.Version, registry.JobFailed, reject); !errors.Is(err, store.ErrInvalidTransition) {
				t.Fatal("a local digest rejection closed a remote request", err)
			}
			if _, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); err != nil {
				t.Fatal(err)
			}
			f.cfg.Now = func() time.Time { return f.now.Add(time.Hour) }
			if report, err := f.reopen(t).Recover(f.ctx); err != nil || report.Reconciled != 1 || len(report.Errors) != 0 {
				t.Fatal(report, err)
			}
			open, err := f.st.UnresolvedSubmissions(f.ctx, true)
			if err != nil || len(open) != 0 || c.sent != 1 || c.checked != 1 || c.fetches != wantFetches ||
				c.inspects != wantFetches || f.scan.count() != 0 || f.jobs(t)[0].State != registry.JobCanceled {
				t.Fatal("late receipt did not settle the canceled request, or started new work", err)
			}
		})
	}
}

func TestDriveTransferredFileAfterShareChange(t *testing.T) {
	for _, change := range []string{"unchanged", "share", "changed_target", "revoked", "missing_original"} {
		t.Run(change, func(t *testing.T) {
			f, c, share := remoteFixture(t, "quark")
			f.policy.cfg.MaxAttempts = 2
			f.cfg.Now = func() time.Time { return f.now }
			f.plan(t)
			first := driveRun(t, f, registry.JobDownloading)
			old, err := f.runner(t).latestAttempt(f.ctx, first.ID)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := f.st.DeliveryStep(f.ctx, old.ID, registry.DeliveryTransfer)
			if err != nil || saved.State != registry.SubmissionConfirmed {
				t.Fatal(saved, err)
			}
			if _, err := f.runner(t).Cancel(f.ctx, first.ID, first.Version); err != nil {
				t.Fatal(err)
			}
			if change != "unchanged" {
				share.URL = "https://share.example/s/alternate"
				f.cfg.SearchShares = func(context.Context, string, string) (SharePage, error) {
					return SharePage{Shares: []Share{share}}, nil
				}
				for i := range c.files {
					if c.files[i].ID == "wanted" {
						c.files[i].Ref = strings.Repeat("d", 64)
						c.files[i].Directory = "alternate"
					}
				}
			}
			if change == "changed_target" {
				f.cfg.Drives[1].Client = changedDriveTarget{c}
			}
			if change == "missing_original" {
				if err := os.Remove(filepath.Join(f.privateDir, *old.PayloadRef)); err != nil {
					t.Fatal(err)
				}
			}
			f.reopen(t)
			next := f.plan(t).Created
			if len(next) != 1 {
				t.Fatal("a confirmed transfer with no fetch should allow a new grant")
			}
			var current registry.DownloadJob
			for range 16 {
				f.now = f.now.Add(time.Hour)
				report, err := f.runner(t).RunDue(f.ctx, 1)
				if err != nil || len(report.Errors) != 0 {
					t.Fatal(report, err)
				}
				current, err = f.st.GetJob(f.ctx, next[0].ID)
				if err != nil {
					t.Fatal(err)
				}
				if current.State == registry.JobDownloading && change == "revoked" {
					if _, err := f.st.CancelSaveIntent(f.ctx, *current.IntentID, *current.IntentRevision); err != nil {
						t.Fatal(err)
					}
				}
				if current.State.ClosesCoordinate() {
					break
				}
			}
			wantState, wantChecks, wantFetch := registry.JobCompleted, 2, 1
			switch change {
			case "changed_target":
				wantState, wantChecks, wantFetch = registry.JobFailed, 3, 0
			case "missing_original":
				wantState, wantChecks, wantFetch = registry.JobFailed, 1, 0
			case "revoked":
				wantState, wantFetch = registry.JobFailed, 0
			}
			if current.State != wantState || c.sent != 1 || c.checked != wantChecks || c.fetches != wantFetch ||
				f.scan.count() != wantFetch || f.adapter.submit != 0 || len(f.plan(t).Created) != 0 || len(f.jobs(t)) != 2 {
				t.Fatalf("state=%s wait=%s sends=%d checks=%d fetches=%d scans=%d", current.State, strValue(current.WaitReason), c.sent, c.checked, c.fetches, f.scan.count())
			}
			if got, err := f.st.DeliveryStep(f.ctx, old.ID, registry.DeliveryTransfer); err != nil || got != saved {
				t.Fatal("original transfer receipt changed", err)
			}
		})
	}
}
