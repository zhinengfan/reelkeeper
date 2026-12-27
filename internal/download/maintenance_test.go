package download

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func pauseAt(t *testing.T, f *fixture, point string) func() bool {
	t.Helper()
	paused := false
	f.cfg.Hooks = revokeAt{point, func() {
		if paused {
			return
		}
		if err := os.Mkdir(filepath.Join(f.root, ".rk-maintenance"), 0700); err != nil {
			t.Fatal(err)
		}
		paused = true
	}}
	return func() bool { return paused }
}

func runToPause(t *testing.T, f *fixture, point string) {
	t.Helper()
	paused := pauseAt(t, f, point)
	if report := f.plan(t); len(report.Created) != 1 {
		t.Fatal("no job to pause", report)
	}
	runner := f.runner(t)
	for i := 0; !paused() && i < 12; i++ {
		if _, err := runner.RunDue(f.ctx, 1); err != nil && !errors.Is(err, store.ErrMaintenance) {
			t.Fatal(err)
		}
	}
	if !paused() {
		t.Fatal("never reached pause point", point)
	}
	if _, err := runner.RunDue(f.ctx, 1); !errors.Is(err, store.ErrMaintenance) {
		t.Fatal("executor ran during maintenance", err)
	}
	if _, err := runner.Recover(f.ctx); !errors.Is(err, store.ErrMaintenance) {
		t.Fatal("recovery ran during maintenance", err)
	}
	if _, err := runner.Plan(f.ctx, f.now); !errors.Is(err, store.ErrMaintenance) {
		t.Fatal("planner ran during maintenance", err)
	}
	if _, _, err := runner.AdvanceJob(f.ctx, f.jobs(t)[0].ID); !errors.Is(err, store.ErrMaintenance) {
		t.Fatal("manual dispatch during maintenance", err)
	}
}

func TestMaintenanceInterruptsPublicationAndSubmission(t *testing.T) {
	for _, point := range []string{"submitted_before", "prepared", "transaction_b_before", "transaction_b_after"} {
		t.Run(point, func(t *testing.T) {
			f, _, _ := followedFixture(t)
			runToPause(t, f, point)
			_, sent, _, _, _, _, _ := f.adapter.counts()
			if point == "submitted_before" && sent != 0 || point != "submitted_before" && sent != 1 {
				t.Fatal("unexpected BT calls", sent)
			}
			if f.scan.count() != 0 {
				t.Fatal("scan sent during recovery")
			}
			_, err := os.Stat(f.finalPath)
			if point == "transaction_b_before" || point == "transaction_b_after" {
				if err != nil {
					t.Fatal("published file lost", err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("publish bypassed pause", err)
			}
			artifacts, err := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
			want := 0
			if point == "transaction_b_after" {
				want = 1
			}
			if err != nil || len(artifacts) != want {
				t.Fatalf("registrations=%d want %d, err %v", len(artifacts), want, err)
			}
		})
	}
}

func TestMaintenanceBeforeCloudSend(t *testing.T) {
	for _, phase := range []string{registry.DeliveryTransfer, registry.DeliveryFetch} {
		t.Run(phase, func(t *testing.T) {
			f, provider, _ := remoteFixture(t, "baidu")
			runToPause(t, f, phase+"_reserved")
			want := 0
			if phase == registry.DeliveryFetch {
				want = 1
			}
			if provider.sent != want || provider.fetches != 0 {
				t.Fatal("sent across maintenance barrier", provider.sent, provider.fetches)
			}
			attempts, err := f.st.ListAttempts(f.ctx, f.jobs(t)[0].ID)
			if err != nil || len(attempts) != 1 {
				t.Fatal(attempts, err)
			}
			step, err := f.st.DeliveryStep(f.ctx, attempts[0].ID, phase)
			if err != nil || step.State != registry.SubmissionPending {
				t.Fatal("unsent request recorded as sent", step.State, err)
			}
		})
	}
}

func TestMaintenanceStopsSelectedPack(t *testing.T) {
	f, adapter := packFixture(t)
	adapter.addPack(t, f, "A", 1, 14)
	paused := pauseAt(t, f, "selection_before_start")
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	j, _, err := f.runner(t).AdvanceJob(f.ctx, ids[0], ids...)
	if !paused() || adapter.starts != 0 || j.State == registry.JobDownloading || err != nil && !errors.Is(err, store.ErrMaintenance) {
		t.Fatal("started a paused selection", adapter.starts, j.State, err)
	}
}
