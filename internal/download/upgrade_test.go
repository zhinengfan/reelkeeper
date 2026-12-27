package download

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"gopkg.in/yaml.v3"
)

func managedOriginal(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.addStrm(t)
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	return f
}

func upgradeLedger(t *testing.T, f *fixture, attempt int64) registry.DownloadAttemptEpisode {
	t.Helper()
	rows, err := f.st.ListAttemptEpisodes(f.ctx, attempt)
	if err != nil || len(rows) != 1 {
		t.Fatalf("attempt %d ledger = %+v, err = %v", attempt, rows, err)
	}
	return rows[0]
}

func upgradeIngest(t *testing.T, f *fixture) registry.LibraryIngest {
	t.Helper()
	rows, err := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 2})
	if err != nil || len(rows) != 1 || rows[0].RollbackArchivePath == nil {
		t.Fatalf("upgrade ingests = %+v, err = %v", rows, err)
	}
	return rows[0]
}

func upgradeBytes(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpgradeSourceRequiresSingleMeasuredManagedVideo(t *testing.T) {
	for _, tc := range []struct {
		name, target, want, quality string
		change                      func(*testing.T, *fixture)
	}{
		{"known", "2160p", "", "1080p", nil},
		{"target met", "1080p", "target_met", "1080p", nil},
		{"unmanaged", "2160p", "local_unmanaged", "", func(t *testing.T, f *fixture) {
			a, err := f.st.GetArtifact(f.ctx, *upgradeLedger(t, f, 1).ArtifactID)
			if err != nil {
				t.Fatal(err)
			}
			if deleted, err := f.st.DeleteArtifactChecked(f.ctx, *a); err != nil || !deleted {
				t.Fatalf("remove fixture registration: %v, %v", deleted, err)
			}
		}},
		{"legacy", "2160p", "local_quality_unknown", "", func(t *testing.T, f *fixture) {
			ledger := upgradeLedger(t, f, 1)
			ledger.MeasuredQuality = ""
			if err := f.st.UpsertAttemptEpisode(f.ctx, ledger); err != nil {
				t.Fatal(err)
			}
		}},
		{"other copy", "2160p", "local_conflict", "", func(t *testing.T, f *fixture) {
			if err := os.WriteFile(filepath.Join(filepath.Dir(f.finalPath), "owner.s1e1.mp4"), []byte("owner"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"same bytes new inode", "2160p", "local_changed", "", func(t *testing.T, f *fixture) {
			if err := os.Rename(f.finalPath, filepath.Join(f.root, "original")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.finalPath, []byte(upgradeBytes(t, f.sourcePath)), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := managedOriginal(t)
			if tc.change != nil {
				tc.change(t, f)
			}
			title, err := f.st.GetTitle(f.ctx, 101)
			if err != nil {
				t.Fatal(err)
			}
			before := f.adapter.countArray()
			from, quality, reason, err := f.runner(t).upgradeSource(f.ctx, title, coordinate{1, 1}, tc.target)
			if err != nil || reason != tc.want || quality != tc.quality || (from == nil) != (tc.want != "") || from != nil && *from != 1 {
				t.Fatalf("source = %v, quality = %q, reason = %q, err = %v", from, quality, reason, err)
			}
			if len(f.jobs(t)) != 1 || f.adapter.countArray() != before {
				t.Fatal("preview created a job or called the adapter")
			}
		})
	}
}

const upgradeBody = "second, independently seeded video"

func offerUpgrade(t *testing.T, f *fixture) {
	t.Helper()
	candidate := &f.adapter.candidates[0]
	candidate.Title, candidate.Quality, candidate.GUID = "测试剧 S01E01 2160p WEB-DL", "2160p", "guid-2"
	candidate.Size = int64(len(upgradeBody))
	name := "测试剧 S01E01 2160p.mkv"
	candidate.ExternalID, candidate.Payload = singleTorrent(t, name, candidate.Size)
	if err := os.WriteFile(filepath.Join(f.savePath, name), []byte(upgradeBody), 0o600); err != nil {
		t.Fatal(err)
	}
	f.adapter.fileMap[candidate.ExternalID] = []ExternalFile{{Name: name, Size: candidate.Size, Completed: candidate.Size, Progress: 1, Priority: 1}}
	f.verifier.verification.Width, f.verifier.verification.Height = 3840, 2160
}

func startManagedUpgrade(t *testing.T, f *fixture) {
	t.Helper()
	offerUpgrade(t, f)
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, Upgrade: "2160p"})
	if err != nil || len(batch.Plans) != 1 || !batch.Plans[0].Created || batch.Plans[0].Job.UpgradeFrom == nil || *batch.Plans[0].Job.UpgradeFrom != 1 {
		t.Fatalf("upgrade plan = %+v, err = %v", batch.Plans, err)
	}
}

func runUpgradeTo(t *testing.T, f *fixture, reason string) {
	t.Helper()
	r := f.runner(t)
	for i := 0; i < 12; i++ {
		report, err := r.RunDue(f.ctx, 1)
		if err != nil || len(report.Steps) != 1 {
			t.Fatalf("runner = %+v, err = %v, jobs = %+v", report, err, f.jobs(t))
		}
		if report.Steps[0].Reason == reason {
			return
		}
		if len(report.Errors) != 0 || report.Steps[0].To.ClosesCoordinate() {
			t.Fatalf("stopped before %s: %+v, jobs = %+v", reason, report, f.jobs(t))
		}
	}
	t.Fatalf("did not reach %s", reason)
}

func TestUpgradeRejectsLowerMeasuredQualityEvenWithoutFloor(t *testing.T) {
	f := newFixture(t)
	if err := yaml.Unmarshal([]byte("verify: {enforce_quality_floor: false}"), &f.policy.cfg); err != nil {
		t.Fatal(err)
	}
	if f.policy.DownloadConfig().Verify.EnforceQualityFloor {
		t.Fatal("test requires the ordinary quality gate disabled")
	}
	// The first download was advertised as 1080p, but measured
	// 720p. A genuine improvement to 1080p still misses the new 2160p goal.
	f.verifier.verification.Width, f.verifier.verification.Height = 1280, 720
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	path := strings.Replace(f.finalPath, ".1080p.", ".720p.", 1)
	if got := upgradeLedger(t, f, 1); got.MeasuredQuality != "720p" || got.LibraryPath == nil || *got.LibraryPath != path {
		t.Fatalf("original ledger = %+v", got)
	}
	if _, err := os.Stat(f.finalPath); !os.IsNotExist(err) {
		t.Fatal("published under the advertised label")
	}
	startManagedUpgrade(t, f)
	f.verifier.verification.Width, f.verifier.verification.Height = 1920, 1080
	runUpgradeTo(t, f, "verification")
	if got := upgradeLedger(t, f, 2); got.State != registry.AttemptEpisodeRejected || got.MeasuredQuality != "1080p" {
		t.Fatalf("rejected upgrade = %+v", got)
	}
	if upgradeLedger(t, f, 1).State != registry.AttemptEpisodeRegistered || upgradeBytes(t, path) != upgradeBytes(t, f.sourcePath) {
		t.Fatal("verification failure disturbed the original")
	}
}

func TestUpgradeRecoveryKeepsOneRegistrationAndDurableBackup(t *testing.T) {
	for _, boundary := range []string{"prepared", "published", "transaction_b_before", "transaction_b_after"} {
		t.Run(boundary, func(t *testing.T) {
			f := managedOriginal(t)
			first := upgradeLedger(t, f, 1)
			original, strm := upgradeBytes(t, f.finalPath), upgradeBytes(t, f.strmPath)
			startManagedUpgrade(t, f)
			hooks := &faultHooks{boundary: boundary, err: errors.New("simulated interruption")}
			f.cfg.Hooks = hooks
			runUpgradeTo(t, f, boundary)
			if !hooks.fired || upgradeBytes(t, f.finalPath) != original {
				t.Fatal("original unavailable at interruption")
			}
			next := upgradeIngest(t, f)
			if boundary != "prepared" {
				archive, err := os.Lstat(*next.RollbackArchivePath)
				old, statErr := os.Lstat(f.finalPath)
				if err != nil || statErr != nil || !os.SameFile(archive, old) {
					t.Fatal("no hard-linked backup at publication")
				}
			}
			f.cfg.Hooks = nil
			for i := 0; i < 3; i++ {
				recovery, err := f.runner(t).Recover(f.ctx)
				if err != nil || len(recovery.Errors) != 0 {
					t.Fatalf("recovery = %+v, err = %v", recovery, err)
				}
			}
			next = upgradeIngest(t, f)
			old, current := upgradeLedger(t, f, 1), upgradeLedger(t, f, 2)
			if next.State != registry.IngestCommitted || next.CleanedAt == nil || f.jobs(t)[1].State != registry.JobCompleted ||
				old.State != registry.AttemptEpisodeRetired || old.ArtifactID != nil || current.State != registry.AttemptEpisodeRegistered ||
				current.MeasuredQuality != "2160p" || current.ArtifactID == nil || *current.ArtifactID != *first.ArtifactID {
				t.Fatalf("unexpected ownership: old=%+v new=%+v ingest=%+v", old, current, next)
			}
			artifacts, err := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
			if err != nil || len(artifacts) != 1 || *artifacts[0].Path != next.FinalPath || *artifacts[0].TaskID != 2 || f.scan.count() != 2 {
				t.Fatalf("artifacts = %+v, err = %v, scans = %d", artifacts, err, f.scan.count())
			}
			if _, err := os.Lstat(f.finalPath); !os.IsNotExist(err) {
				t.Fatal("original library path still exists")
			}
			if upgradeBytes(t, *next.RollbackArchivePath) != original || upgradeBytes(t, next.FinalPath) != upgradeBody ||
				upgradeBytes(t, f.strmPath) != strm || upgradeBytes(t, f.sourcePath) != original ||
				upgradeBytes(t, filepath.Join(f.savePath, "测试剧 S01E01 2160p.mkv")) != upgradeBody {
				t.Fatal("incorrect library, backup, STRM or seed contents")
			}
		})
	}
}

func TestUpgradeRefusesChangedFilesAndPermissionAtCommit(t *testing.T) {
	for _, change := range []string{"original", "same inode edit", "backup", "another copy", "route", "cancel"} {
		t.Run(change, func(t *testing.T) {
			f := managedOriginal(t)
			original := upgradeBytes(t, f.finalPath)
			startManagedUpgrade(t, f)
			runUpgradeTo(t, f, "published")
			next := upgradeIngest(t, f)
			backup := *next.RollbackArchivePath
			var foreign string
			owner := strings.Repeat("x", len(original))
			switch change {
			case "original":
				foreign = f.finalPath
			case "same inode edit":
				if err := os.WriteFile(f.finalPath, []byte(owner), 0o600); err != nil {
					t.Fatal(err)
				}
			case "backup":
				foreign = backup
			case "another copy":
				foreign = filepath.Join(filepath.Dir(f.finalPath), "extra.S01E01.mkv")
			case "route":
				f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
			case "cancel":
				job := f.jobs(t)[1]
				if _, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); err != nil {
					t.Fatal(err)
				}
			}
			if foreign != "" {
				path := filepath.Join(f.root, "owner")
				if err := os.WriteFile(path, []byte(owner), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path, foreign); err != nil {
					t.Fatal(err)
				}
			}
			if change != "cancel" {
				runUpgradeTo(t, f, "registration_review")
			}
			if got := upgradeIngest(t, f); got.State != registry.IngestPublished || upgradeLedger(t, f, 1).State != registry.AttemptEpisodeRegistered ||
				upgradeLedger(t, f, 2).ArtifactID != nil || f.scan.count() != 1 {
				t.Fatalf("unexpected upgrade state: %+v", got)
			}
			if upgradeBytes(t, next.FinalPath) != upgradeBody {
				t.Fatal("unconfirmed publication was changed")
			}
			if foreign != "" && upgradeBytes(t, foreign) != owner {
				t.Fatal("foreign file changed")
			}
			if change == "same inode edit" {
				original = owner
			}
			for _, name := range []string{f.finalPath, backup} {
				if name != foreign && upgradeBytes(t, name) != original {
					t.Fatalf("lost original link %s", name)
				}
			}
		})
	}
}

func TestCommittedUpgradeDoesNotRetireOnChangedEvidence(t *testing.T) {
	for _, change := range []string{"old", "new", "archive"} {
		t.Run(change, func(t *testing.T) {
			f := managedOriginal(t)
			startManagedUpgrade(t, f)
			f.cfg.Hooks = &faultHooks{boundary: "transaction_b_after", err: errors.New("interrupted")}
			runUpgradeTo(t, f, "transaction_b_after")
			next := upgradeIngest(t, f)
			name := map[string]string{"old": f.finalPath, "new": next.FinalPath, "archive": *next.RollbackArchivePath}[change]
			saved := filepath.Join(f.root, "held")
			if err := os.Rename(name, saved); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(name, []byte("owner"), 0o600); err != nil {
				t.Fatal(err)
			}
			report, err := f.runner(t).Recover(f.ctx)
			if err != nil || len(report.Errors) == 0 || upgradeBytes(t, name) != "owner" || upgradeIngest(t, f).CleanedAt != nil {
				t.Fatalf("unsafe retirement: %+v, err = %v", report, err)
			}
			if change != "old" && upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) {
				t.Fatal("old video was removed without matching evidence")
			}
			if err := os.Rename(saved, name); err != nil {
				t.Fatal(err)
			}
			report, err = f.runner(t).Recover(f.ctx)
			if err != nil || len(report.Errors) != 0 || upgradeIngest(t, f).CleanedAt == nil {
				t.Fatalf("retirement did not recover: %+v, err = %v", report, err)
			}
		})
	}
}

func TestUpgradeRecoversBetweenLinkAndDatabaseWrites(t *testing.T) {
	f := managedOriginal(t)
	startManagedUpgrade(t, f)
	runUpgradeTo(t, f, "prepared")
	next := upgradeIngest(t, f)
	if err := os.Link(f.finalPath, *next.RollbackArchivePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(next.StagingPath, next.FinalPath); err != nil {
		t.Fatal(err)
	}
	f.cfg.Store = &faultStore{Store: &commitUnknownStore{Store: f.st}, markCleanedFail: true}
	for pass := 0; pass < 3; pass++ {
		recovery, err := f.runner(t).Recover(f.ctx)
		if err != nil || (len(recovery.Errors) > 0) != (pass == 1) {
			t.Fatalf("recover %d: %+v, err = %v", pass, recovery, err)
		}
		if pass == 1 {
			if _, err := os.Lstat(f.finalPath); !os.IsNotExist(err) || upgradeIngest(t, f).CleanedAt != nil {
				t.Fatal("expected interrupted cleanup after retiring the old path")
			}
		}
	}
	if upgradeIngest(t, f).CleanedAt == nil || f.scan.count() != 2 ||
		upgradeBytes(t, *next.RollbackArchivePath) != upgradeBytes(t, f.sourcePath) || upgradeBytes(t, next.FinalPath) != upgradeBody {
		t.Fatal("interrupted cleanup lost a file or repeated the scan")
	}
}

func TestUpgradeRechecksSaveIntentAfterPublication(t *testing.T) {
	for _, pause := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "paused"}[pause], func(t *testing.T) {
			f := managedOriginal(t)
			offerUpgrade(t, f)
			if _, err := f.st.CancelSaveIntent(f.ctx, 1, 1); err != nil {
				t.Fatal(err)
			}
			intent, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{
				TMDBID: 101, MediaType: "tv", Season: intPtr(1), Episode: intPtr(1),
				Scope: registry.SaveScopeEpisode, Mode: registry.SaveModeOn, TargetQuality: "2160p",
			})
			if err != nil {
				t.Fatal(err)
			}
			f.policy.cfg.QualityUpgrade = rules.UpgradeAuto
			if plan := f.plan(t); len(plan.Created) != 1 || plan.Created[0].UpgradeFrom == nil {
				t.Fatalf("plan = %+v", plan)
			}
			runUpgradeTo(t, f, "published")
			if pause {
				if _, err := f.st.PauseSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
					t.Fatal(err)
				}
				runUpgradeTo(t, f, "registration_review")
				if upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) || upgradeBytes(t, upgradeIngest(t, f).FinalPath) != upgradeBody {
					t.Fatal("paused upgrade lost a file")
				}
			} else {
				runUpgradeTo(t, f, "completed")
				if upgradeBytes(t, upgradeIngest(t, f).FinalPath) != upgradeBody {
					t.Fatal("automatic upgrade missing")
				}
			}
		})
	}
}

func TestUpgradeResumesAfterRollbackBeforeJobTransition(t *testing.T) {
	f := managedOriginal(t)
	startManagedUpgrade(t, f)
	runUpgradeTo(t, f, "prepared")
	next := upgradeIngest(t, f)
	if err := os.Link(f.finalPath, *next.RollbackArchivePath); err != nil {
		t.Fatal(err)
	}
	rollback, err := f.st.RollbackIngest(f.ctx, next.ID, next.Version, "withdrawn")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TransitionIngest(f.ctx, next.ID, rollback.Version, registry.IngestRolledBack, "withdrawn"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next.FinalPath, []byte("owner"), 0o600); err != nil {
		t.Fatal(err)
	}
	runUpgradeTo(t, f, "rolled_back")
	if f.jobs(t)[1].State != registry.JobFailed || upgradeBytes(t, next.FinalPath) != "owner" ||
		upgradeBytes(t, f.finalPath) != upgradeBytes(t, *next.RollbackArchivePath) {
		t.Fatal("rollback replay touched library files or left the job active")
	}
}

func TestCancelAfterUpgradeCommitFinishesRegistration(t *testing.T) {
	f := managedOriginal(t)
	startManagedUpgrade(t, f)
	f.cfg.Hooks = &faultHooks{boundary: "transaction_b_after", err: errors.New("interrupted")}
	runUpgradeTo(t, f, "transaction_b_after")
	f.cfg.Hooks = nil
	job := f.jobs(t)[1]
	next := upgradeIngest(t, f)
	got, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version)
	if err != nil || got.State != registry.JobCompleted {
		t.Fatalf("committed ingest canceled: state=%s err=%v", got.State, err)
	}
	for i := 0; i < 2; i++ {
		if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
			t.Fatalf("recovery: %+v %v", report, err)
		}
	}
	if upgradeBytes(t, next.FinalPath) != upgradeBody || upgradeBytes(t, *next.RollbackArchivePath) != upgradeBytes(t, f.sourcePath) || f.scan.count() != 2 {
		t.Fatal("committed upgrade not safely finalized")
	}
	title, _ := f.st.GetTitle(f.ctx, 101)
	if _, quality, reason, err := f.runner(t).upgradeSource(f.ctx, title, coordinate{1, 1}, "2160p"); err != nil || reason != "target_met" || quality != "2160p" {
		t.Fatalf("committed upgrade no longer managed: %s %s %v", quality, reason, err)
	}
}

func TestExplicitRetryAfterRollbackCreatesNewAttempt(t *testing.T) {
	f := managedOriginal(t)
	startManagedUpgrade(t, f)
	runUpgradeTo(t, f, "prepared")
	f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
	runUpgradeTo(t, f, "rolled_back")
	delete(f.policy.decisions, 101)
	job := f.jobs(t)[1]
	if _, err := f.st.TransitionJob(f.ctx, job.ID, job.Version, registry.JobRequested, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	runUpgradeTo(t, f, "completed")
	if upgradeIngest(t, f).State != registry.IngestRolledBack || upgradeLedger(t, f, 3).State != registry.AttemptEpisodeRegistered || f.adapter.submit != 2 {
		t.Fatalf("retry reused rolled back ingest or added twice: submits=%d", f.adapter.submit)
	}
}

func TestNewLowerTargetCanAcceptPreviouslyRejectedQuality(t *testing.T) {
	f := newFixture(t)
	if err := yaml.Unmarshal([]byte("max_attempts: 1\nverify: {enforce_quality_floor: false}"), &f.policy.cfg); err != nil {
		t.Fatal(err)
	}
	route := f.policy.RouteFor(&registry.Title{TMDBID: 101}, false, rules.RouteAuto)
	route.TargetQuality = "720p"
	f.policy.decisions[101] = route
	f.verifier.verification.Width, f.verifier.verification.Height = 1280, 720
	manualPlan(t, f)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	startManagedUpgrade(t, f)
	f.verifier.verification.Width, f.verifier.verification.Height = 1920, 1080
	runUpgradeTo(t, f, "verification")
	low, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, Upgrade: "1080p"})
	if err != nil || len(low.Plans) != 1 || !low.Plans[0].Created {
		t.Fatalf("new plan: %+v %v", low, err)
	}
	runUpgradeTo(t, f, "completed")
	if got := upgradeLedger(t, f, 3); got.State != registry.AttemptEpisodeRegistered || got.MeasuredQuality != "1080p" || f.verifier.calls != 3 || f.adapter.submit != 2 {
		t.Fatalf("did not reverify and reuse 1080p file: %+v verifies=%d submits=%d", got, f.verifier.calls, f.adapter.submit)
	}
}

func TestExplicitRetryAfterPackRollback(t *testing.T) {
	f := managedOriginal(t)
	startManagedUpgrade(t, f)
	f.policy.cfg.AllowPack = rules.PackManual
	a := &selectAdapter{fakeAdapter: f.adapter}
	a.candidates = nil
	f.cfg.Adapter = a
	h := a.addPack(t, f, "4K", 1, 2)
	a.candidates[0].Title, a.candidates[0].Quality = "Test Show S01 Complete 2160p WEB-DL", "2160p"
	a.fileMap[h][1].Progress = 1
	runUpgradeTo(t, f, "prepared")
	f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
	runUpgradeTo(t, f, "rolled_back")
	delete(f.policy.decisions, 101)
	job := f.jobs(t)[1]
	if _, err := f.st.TransitionJob(f.ctx, job.ID, job.Version, registry.JobRequested, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	runUpgradeTo(t, f, "completed")
	if upgradeIngest(t, f).State != registry.IngestRolledBack || upgradeLedger(t, f, 3).State != registry.AttemptEpisodeRegistered || a.submit != 2 || a.stoppedAdds != 1 {
		t.Fatalf("pack retry lost rollback evidence or repeated add: submits=%d stoppedAdds=%d", a.submit, a.stoppedAdds)
	}
}
