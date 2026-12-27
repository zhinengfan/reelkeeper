package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func writeDownloadFixtureRules(t *testing.T, f *fixture, auto bool) *rules.Engine {
	t.Helper()
	body := fmt.Sprintf("routing:\n  - action: download\n    prefer: [bt]\n    target_quality: 1080p\ndownload:\n  auto: %t\n  kinds: [bt]\n", auto)
	if err := os.WriteFile(filepath.Join(f.root, "rules.yaml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := rules.Load(f.root)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestManualBTUsesRealRulesWithAutoDisabled(t *testing.T) {
	f := newFixture(t)
	f.cfg.Policy = writeDownloadFixtureRules(t, f, false)
	r := f.runner(t)
	plan, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 1)
	if err != nil || !plan.Created {
		t.Fatalf("manual exact job with auto=false and explicit bt route: created=%t err=%v", plan.Created, err)
	}
}

func TestUnrelatedBTReleaseIsRejectedBeforeHydrate(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			f := newFixture(t)
			f.adapter.candidates[0].Title = "Test Show Origins S01E01 1080p WEB-DL"
			r := f.runner(t)
			var job registry.DownloadJob
			if manual {
				dry, err := r.PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 1)
				if err != nil || len(dry.Candidates) != 1 || dry.Candidates[0].Eligible || dry.Candidates[0].Reason != "wrong_title" {
					t.Fatalf("dry run candidates=%+v err=%v", dry.Candidates, err)
				}
				plan, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 1)
				if err != nil {
					t.Fatal(err)
				}
				job = plan.Job
			} else {
				job = f.plan(t).Created[0]
			}
			for i := 0; i < 2; i++ {
				if _, _, err := r.AdvanceJob(f.ctx, job.ID); err != nil {
					t.Fatal(err)
				}
			}
			_, adds, _, _, hydrates, _, _ := f.adapter.counts()
			attempts, err := f.st.ListAttempts(f.ctx, job.ID)
			if err != nil || len(attempts) != 0 || hydrates != 0 || adds != 0 {
				t.Fatalf("unrelated release got past the title gate: attempts=%d hydrate=%d add=%d err=%v", len(attempts), hydrates, adds, err)
			}
		})
	}
}

func TestBTEntrypointsAcceptTrustedAliasWithReleaseMetadata(t *testing.T) {
	for _, manual := range []bool{true, false} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			f := newFixture(t)
			if err := f.st.PutAlias(f.ctx, "Confirmed Alias", 101, "operator confirmed"); err != nil {
				t.Fatal(err)
			}
			f.adapter.candidates[0].Title = "[Team] Confirmed.Alias.2024.1080p.WEB-DL.x265.S01E01-GROUP"
			r := f.runner(t)
			var job registry.DownloadJob
			if manual {
				dry, err := r.PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 1)
				if err != nil || len(dry.Candidates) != 1 || !dry.Candidates[0].Eligible {
					t.Fatalf("dry run candidates=%+v err=%v", dry.Candidates, err)
				}
				plan, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 1)
				if err != nil {
					t.Fatal(err)
				}
				job = plan.Job
			} else {
				job = f.plan(t).Created[0]
			}
			job = advanceManualUntil(t, f, r, job.ID, 12)
			_, adds, _, _, _, _, _ := f.adapter.counts()
			if job.State != registry.JobCompleted || adds != 1 {
				t.Fatalf("trusted release: job=%s adds=%d", job.State, adds)
			}
		})
	}
}

type diskReserveFixture struct{ free int64 }

func (c diskReserveFixture) Check(_ context.Context, path string, policy CapacityPolicy) (CapacityResult, error) {
	return CapacityResult{Path: path, FreeBytes: c.free, RequiredBytes: policy.RequiredFreeBytes, Sufficient: c.free >= policy.RequiredFreeBytes}, nil
}

type atSubmitRecord func()

func (update atSubmitRecord) Boundary(_ context.Context, point string, _ map[string]any) error {
	if point == "submitted_before" {
		update()
	}
	return nil
}

func TestCanceledBeforeSendingDoesNotReserveSubmission(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.cfg.Hooks = atSubmitRecord(cancel)
	r := f.runner(t)
	job := f.plan(t).Created[0]
	if _, _, err := r.AdvanceJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.AdvanceJob(ctx, job.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation before sending, got %v", err)
	}
	a, err := r.latestAttempt(f.ctx, job.ID)
	_, adds, _, _, _, _, _ := f.adapter.counts()
	if err != nil || adds != 0 || a.SubmissionState != registry.SubmissionPending || a.SubmitCount != 0 || a.SubmittedAt != nil {
		t.Fatalf("unsent attempt: state=%s count=%d adds=%d err=%v", a.SubmissionState, a.SubmitCount, adds, err)
	}
	job, _, err = f.reopen(t).AdvanceJob(f.ctx, job.ID)
	_, adds, _, _, _, _, _ = f.adapter.counts()
	if err != nil || job.State != registry.JobDownloading || adds != 1 {
		t.Fatalf("resume: state=%s adds=%d err=%v", job.State, adds, err)
	}
}

func TestDownloadUsesCurrentDiskReserveBeforeSearchAndSubmit(t *testing.T) {
	for _, manual := range []bool{true, false} {
		for _, phase := range []string{"before search", "after submit record"} {
			t.Run(fmt.Sprintf("manual=%t/%s", manual, phase), func(t *testing.T) {
				f := newFixture(t)
				writeReserve := func(reserve int) {
					t.Helper()
					body := fmt.Sprintf("routing:\n  - action: download\n    prefer: [bt]\n    target_quality: 1080p\ndownload:\n  auto: %t\n  kinds: [bt]\n  max_attempts: 1\n  capacity: {minimum_reserve_gb: %d, headroom_gb: 1}\n", !manual, reserve)
					if err := os.WriteFile(filepath.Join(f.root, "rules.yaml"), []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
				}
				writeReserve(1)
				policy, err := rules.Load(f.root)
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				f.cfg.Policy, f.cfg.Capacity = policy, diskReserveFixture{free: 20 << 30}
				f.cfg.Now = func() time.Time { return now }
				if phase == "after submit record" {
					updated := false
					f.cfg.Hooks = atSubmitRecord(func() {
						if !updated {
							writeReserve(500)
							updated = true
						}
					})
				}
				r := f.runner(t)
				var job registry.DownloadJob
				if manual {
					plan, err := r.PlanEpisode(f.ctx, now, 101, 1, 1)
					if err != nil {
						t.Fatal(err)
					}
					job = plan.Job
				} else {
					job = f.plan(t).Created[0]
				}
				if _, _, err := r.AdvanceJob(f.ctx, job.ID); err != nil {
					t.Fatal(err)
				}
				if phase == "before search" {
					writeReserve(500)
				}
				job, step, err := r.AdvanceJob(f.ctx, job.ID)
				searches, adds, _, _, _, _, _ := f.adapter.counts()
				if err != nil || job.State != registry.JobWaiting || step.Reason != "capacity_candidate" || adds != 0 {
					t.Fatalf("higher reserve: job=%s step=%+v adds=%d err=%v", job.State, step, adds, err)
				}
				if phase == "before search" && searches != 0 {
					t.Fatalf("searches = %d under insufficient reserve", searches)
				}
				attempts, err := f.st.ListAttempts(f.ctx, job.ID)
				if err != nil || (len(attempts) != 0 && attempts[0].SubmitCount != 0) {
					t.Fatalf("capacity wait consumed a submit: attempts=%+v err=%v", attempts, err)
				}
				writeReserve(1)
				now = time.Unix(*job.NextAttemptAt+1, 0)
				for i := 0; i < 3 && job.State != registry.JobDownloading; i++ {
					job, _, err = r.AdvanceJob(f.ctx, job.ID)
					if err != nil {
						t.Fatal(err)
					}
				}
				_, adds, _, _, _, _, _ = f.adapter.counts()
				if job.State != registry.JobDownloading || adds != 1 {
					t.Fatalf("reserve restored: job=%s adds=%d", job.State, adds)
				}
			})
		}
	}
}

func TestCancelDownloadRejectsStaleRevision(t *testing.T) {
	f := newFixture(t)
	f.cfg.Locks = nil
	job := f.plan(t).Created[0]
	r := f.runner(t)
	advanced, _, err := r.AdvanceJob(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Cancel(f.ctx, job.ID, job.Version)
	current, getErr := f.st.GetJob(f.ctx, job.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if !errors.Is(err, store.ErrVersionConflict) || current.State != advanced.State {
		t.Fatalf("requested_revision=%d actual_revision=%d before=%s after=%s err=%v", job.Version, advanced.Version, advanced.State, current.State, err)
	}
}

func TestCancelDownloadRemovesVerifiedStagingBeforePrepare(t *testing.T) {
	f := newFixture(t)
	f.plan(t)
	r := f.runner(t)
	job := f.runUntil(t, r, registry.JobIngesting, 8)
	stage := filepath.Join(f.stagingDir, "job-1-attempt-1", filepath.Base(f.sourcePath))
	if _, err := os.Stat(stage); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Cancel(f.ctx, job.ID, job.Version); err != nil {
		t.Fatal(err)
	}
	recovery, err := f.runner(t).Recover(f.ctx)
	if err != nil || len(recovery.Errors) > 0 {
		t.Fatalf("recover=%+v err=%v", recovery, err)
	}
	if info, err := os.Stat(stage); err == nil {
		t.Fatalf("canceled before first prepare; recovery_ingests=%d staged_media_still_present=%d bytes", recovery.Ingests, info.Size())
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestDownloadRepairUpdatesArtifactAtOriginalPath(t *testing.T) {
	f := newFixture(t)
	r := f.runner(t)
	f.plan(t)
	firstJob := f.runUntil(t, r, registry.JobCompleted, 12)
	before, err := f.st.ListArtifactsByPath(f.ctx, f.finalPath)
	if err != nil || len(before) != 1 {
		t.Fatalf("before repair: artifacts=%+v err=%v", before, err)
	}
	if err := os.Remove(f.finalPath); err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(f.ctx, time.Now().Add(48*time.Hour))
	if err != nil || len(plan.Created) != 1 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	jobID := plan.Created[0].ID
	for i := 0; i < 12; i++ {
		job, step, err := r.AdvanceJob(f.ctx, jobID)
		if err != nil {
			rec, recErr := r.Recover(f.ctx)
			ingests, listErr := f.st.ListIngests(f.ctx, store.IngestFilter{})
			if listErr != nil {
				t.Fatal(listErr)
			}
			t.Fatalf("repair step=%s err=%v recover_errors=%v recover_err=%v latest_ingest=%s", step.Reason, err, rec.Errors, recErr, ingests[len(ingests)-1].State)
		}
		if job.State == registry.JobCompleted {
			after, err := f.st.ListArtifactsByPath(f.ctx, f.finalPath)
			if err != nil || len(after) != 1 || after[0].ID != before[0].ID || after[0].TaskID == nil ||
				*after[0].TaskID != job.ID || *after[0].TaskID == firstJob.ID {
				t.Fatalf("repair should retain the artifact ID and update its provenance: artifacts=%+v err=%v", after, err)
			}
			return
		}
	}
	t.Fatal("repair never completed")
}

func TestCanceledIntentDoesNotStarveDownloadQueue(t *testing.T) {
	f := newFixture(t)
	r := f.runner(t)
	first := f.plan(t).Created[0]
	if _, _, err := r.AdvanceJob(f.ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CancelSaveIntent(f.ctx, *first.IntentID, *first.IntentRevision); err != nil {
		t.Fatal(err)
	}
	ep := &registry.Episode{TMDBID: 101, Season: 1, Episode: 2, AirDate: stringPtr("20200101")}
	if err := f.st.UpsertEpisode(f.ctx, ep); err != nil {
		t.Fatal(err)
	}
	second, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	var last RunReport
	for i := 0; i < 5; i++ {
		last, err = r.RunDue(f.ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
	}
	curr, err := f.st.GetJob(f.ctx, second.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if curr.State == registry.JobRequested {
		t.Fatalf("after 5 rounds first_step=%+v errors=%v next_job=%s", last.Steps, last.Errors, curr.State)
	}
}

func TestDownloadRunnerUsesRevokedOnDiskRules(t *testing.T) {
	f := newFixture(t)
	f.cfg.Policy = writeDownloadFixtureRules(t, f, true)
	r := f.runner(t)
	job := f.plan(t).Created[0]
	if _, _, err := r.AdvanceJob(f.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	current := writeDownloadFixtureRules(t, f, false)
	if current.DownloadConfig().Auto {
		t.Fatal("expected disk config off")
	}
	updated, _, err := r.AdvanceJob(f.ctx, job.ID)
	_, adds, _, _, _, _, _ := f.adapter.counts()
	if adds != 0 {
		t.Fatalf("on-disk download.auto=false before search; adds=%d job=%s err=%v", adds, updated.State, err)
	}
}

func TestBTDoesNotClaimPreexistingTorrentWithoutOwnership(t *testing.T) {
	f := newFixture(t)
	f.cfg.Policy = writeDownloadFixtureRules(t, f, true)
	e := newE2EServers(t, f)
	attachE2EAdapter(t, f, e, e2eVerifier{})
	r := f.runner(t)
	handle := ExternalHandle{ID: f.adapter.candidates[0].ExternalID, InstanceID: f.cfg.AdapterInstanceID}
	state, found, err := r.cfg.Adapter.Inspect(f.ctx, handle)
	if err != nil || !found || !exactExternalState(state, handle, r.cfg.SavePath, r.cfg.Category) {
		t.Fatal("expected pre-existing matching external task", err)
	}
	if _, err := f.st.GetDownloadTorrentByIdentity(f.ctx, "bt", handle.InstanceID, handle.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("expected no previous RK ownership", err)
	}
	job := f.plan(t).Created[0]
	for i := 0; i < 2; i++ {
		if _, _, err := r.AdvanceJob(f.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	row, err := f.st.GetDownloadTorrentByIdentity(f.ctx, "bt", handle.InstanceID, handle.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	_, adds, _ := e.counts()
	if adds != 0 || row.Ownership == registry.TorrentOwnershipManaged {
		t.Fatalf("preexisting torrent: adds=%d recorded ownership=%s", adds, row.Ownership)
	}
}

func TestUnconfiguredScanNotifierLeavesNotificationPending(t *testing.T) {
	f := newFixture(t)
	f.cfg.ScanNotifier = nil
	r := f.runner(t)
	f.plan(t)
	f.runUntil(t, r, registry.JobCompleted, 10)
	rows, err := f.st.ListIngests(f.ctx, store.IngestFilter{})
	if err != nil || len(rows) != 1 || rows[0].CleanedAt == nil || rows[0].ScanNotifiedAt != nil {
		t.Fatalf("initial ingests=%+v err=%v", rows, err)
	}
	f.cfg.ScanNotifier = f.scan
	r = f.runner(t)
	for i := 0; i < 2; i++ {
		if report, err := r.Recover(f.ctx); err != nil || len(report.Errors) != 0 {
			t.Fatalf("recover=%+v err=%v", report, err)
		}
	}
	rows, err = f.st.ListIngests(f.ctx, store.IngestFilter{})
	if err != nil || len(rows) != 1 || rows[0].ScanNotifiedAt == nil || len(f.scan.paths) != 1 {
		t.Fatalf("after recovery: ingests=%+v notifier calls=%d err=%v", rows, len(f.scan.paths), err)
	}
}
