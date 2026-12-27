package download

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func replaceHandoff(t *testing.T, d Drive, body []byte) {
	t.Helper()
	next := d
	next.Root = t.TempDir()
	if err := os.Mkdir(filepath.Join(next.Root, ".rk-ready"), 0700); err != nil {
		t.Fatal(err)
	}
	file := handoffBytes(t, next, "1080p", body)
	for _, name := range []string{filepath.Base(file), ".rk-ready/101-s1-e1.json"} {
		if err := os.Rename(filepath.Join(next.Root, name), filepath.Join(d.Root, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHandoffReplacementRechecksCompletedFile(t *testing.T) {
	for _, mode := range []string{"same bytes", "corrected"} {
		t.Run(mode, func(t *testing.T) {
			f := driveFixture(t, "aliyun", "pan")
			d := f.cfg.Drives[0]
			file, data := handoffFixture(t, d, "1080p")
			f.plan(t)
			job := driveRun(t, f, registry.JobQueued)
			if mode == "corrected" {
				data = []byte("corrected episode")
			}
			replaceHandoff(t, d, data)
			f.reopen(t)
			wait := driveRun(t, f, registry.JobWaiting)
			if strValue(wait.ResumeState) != "searching" || f.verifier.calls != 0 {
				t.Fatal("replacement used the old receipt or kept waiting on the old file")
			}
			resumeDrive(t, f, wait)
			done := driveRun(t, f, registry.JobCompleted)
			if done.ID != job.ID || done.AttemptNo != 2 || f.verifier.calls != 1 || f.scan.count() != 1 ||
				upgradeBytes(t, file) != string(data) || upgradeBytes(t, f.finalPath) != string(data) {
				t.Fatal("expected one verified publication and an intact source")
			}
		})
	}
}

func TestHandoffRetriesStopForReview(t *testing.T) {
	for _, mode := range []string{"manual", "missing marker", "attempt limit"} {
		t.Run(mode, func(t *testing.T) {
			f := driveFixture(t, "quark", "pan", "bt")
			f.policy.cfg.SkipFailedSources, f.policy.cfg.MaxAttempts = true, 2
			d := f.cfg.Drives[0]
			file, original := handoffFixture(t, d, "1080p")
			handoffFixture(t, f.cfg.Drives[1], "1080p")
			if mode == "manual" {
				req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, DriveID: d.ID, File: filepath.Base(file)}
				if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req); err != nil {
					t.Fatal(err)
				}
			} else {
				f.plan(t)
			}
			job := driveRun(t, f, registry.JobDownloading)
			if err := os.Rename(file, file+".original"); err != nil {
				t.Fatal(err)
			}
			replaceHandoff(t, d, []byte("new video"))
			if mode == "missing marker" {
				if err := os.Remove(filepath.Join(d.Root, ".rk-ready", "101-s1-e1.json")); err != nil {
					t.Fatal(err)
				}
			}
			attempts := 1
			if mode == "attempt limit" {
				resumeDrive(t, f, driveRun(t, f, registry.JobWaiting))
				driveRun(t, f, registry.JobDownloading)
				replaceHandoff(t, d, []byte("another version"))
				attempts = 2
			}
			held := repeatedStepFailures(t, f, 10)
			if !held.Paused() || held.ID != job.ID || held.AttemptNo != attempts || f.adapter.submit+f.verifier.calls+f.scan.count() != 0 ||
				len(f.plan(t).Created) != 0 || upgradeBytes(t, file+".original") != string(original) {
				t.Fatalf("unexpected retry or fallback, state=%s wait=%s attempts=%d", held.State, strValue(held.WaitReason), held.AttemptNo)
			}
			if mode == "manual" {
				if err := os.Rename(file+".original", file); err != nil {
					t.Fatal(err)
				}
				retryAfterReview(t, f, held)
				done := driveRun(t, f, registry.JobCompleted)
				if done.AttemptNo != 1 || upgradeBytes(t, f.finalPath) != string(original) {
					t.Fatal("retry lost the manual file binding")
				}
			}
		})
	}
}
