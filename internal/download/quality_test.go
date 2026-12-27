package download

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"gopkg.in/yaml.v3"
)

func setQuality(f *fixture, preferred, minimum string) {
	route := f.policy.RouteFor(&registry.Title{TMDBID: 101}, false, rules.RouteAuto)
	route.TargetQuality, route.PreferredQuality, route.MinQuality = "", preferred, minimum
	f.policy.decisions[101] = route
}

func qualityIntent(t *testing.T, f *fixture, preferred, minimum string) {
	t.Helper()
	if _, err := f.st.CancelSaveIntent(f.ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeTitle, Mode: registry.SaveModeOn, TargetQuality: preferred, MinQuality: minimum}); err != nil {
		t.Fatal(err)
	}
}

func TestQualityPlanningFreezesPolicy(t *testing.T) {
	f := newFixture(t)
	setQuality(f, "2160p", "720p")
	qualityIntent(t, f, "4K", "1080p")
	f.policy.cfg.QualityUpgrade = rules.UpgradeAuto
	f.policy.cfg.Verify.MinWidth = 2000
	plan := f.plan(t)
	if len(plan.Created) != 1 || len(plan.Errors) != 0 {
		t.Fatal(plan)
	}
	j := plan.Created[0]
	if j.TargetQuality != "4K" || j.MinQuality != "1080p" || j.MinWidth != 2000 || j.MinHeight != 1080 || j.QualityUpgrade != "auto" || j.QualityRevision == "" || j.LegacyQuality || j.UpgradeFrom != nil {
		t.Fatalf("wrong automatic policy: %+v", j)
	}
	setQuality(f, "1080p", "720p")
	f.policy.cfg.Verify.MinWidth = 1280
	f.policy.cfg.QualityUpgrade = rules.UpgradeManual
	got, _, err := f.runner(t).AdvanceJob(f.ctx, j.ID)
	if err != nil || got.QualityRevision != j.QualityRevision || got.TargetQuality != "4K" || got.MinQuality != "1080p" || got.MinWidth != 2000 || got.QualityUpgrade != "auto" {
		t.Fatalf("job rewritten: %+v, %v", got, err)
	}
}

func TestQualityYAMLManualFallback(t *testing.T) {
	f := newFixture(t)
	body := "routing:\n  - {action: download, prefer: [bt], preferred_quality: 4K, min_quality: 1080p}\ndownload: {kinds: [bt], quality_upgrade: auto}\n"
	if err := os.WriteFile(filepath.Join(f.root, rules.RulesFile), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	engine, err := rules.Load(f.root)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Policy = engine
	r := f.runner(t)
	plan, err := r.PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}})
	if err != nil || len(plan.Plans) != 1 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	j := plan.Plans[0].Job
	if j.TargetQuality != "4K" || j.MinQuality != "1080p" || j.QualityUpgrade != "manual" || j.LegacyQuality || j.QualityRevision == "" {
		t.Fatalf("wrong manual policy: %+v", j)
	}
	f.runUntil(t, r, registry.JobCompleted, 10)
	e := upgradeLedger(t, f, 1)
	if e.MeasuredQuality != "1080p" || e.MeasuredWidth != 1920 || e.MeasuredHeight != 1080 || e.LibraryPath == nil || *e.LibraryPath != f.finalPath || e.ArtifactID == nil {
		t.Fatalf("ledger=%+v", e)
	}
	art, err := f.st.GetArtifact(f.ctx, *e.ArtifactID)
	if err != nil || art.Path == nil || *art.Path != f.finalPath || upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) {
		t.Fatalf("artifact=%+v err=%v", art, err)
	}
}

func TestQualityChoosesPerEpisodeBeforePackCoverage(t *testing.T) {
	f := newFixture(t)
	setQuality(f, "2160p", "1080p")
	f.policy.cfg.AllowPack = rules.PackManual
	a := &selectAdapter{fakeAdapter: f.adapter}
	f.cfg.Adapter = a
	offerUpgrade(t, f)
	single := a.candidates[0].ExternalID
	pack := a.addPack(t, f, "A", 1, 3, "1080p", "1080p", "1080p")
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1, 2}, DryRun: true})
	if err != nil || len(batch.Candidates) != 2 || !slices.Equal(batch.Candidates[0].Selected, []int{1}) || !slices.Equal(batch.Candidates[1].Selected, []int{2}) || a.submit != 0 {
		t.Fatalf("selection preview = %+v, %v", batch, err)
	}
	ids := packJobs(t, f, 1, 2)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 1)
	if a.submit != 2 || a.stoppedAdds != 1 || !slices.Equal(a.selected(pack), []int{2}) {
		t.Fatalf("submissions=%d stopped=%d pack selection=%v", a.submit, a.stoppedAdds, a.selected(pack))
	}
	state := a.states[single]
	state.Complete, state.Progress, state.Downloaded = true, 1, state.Size
	a.states[single] = state
	a.fileMap[pack][1].Progress = 1
	for i, hash := range []string{single, pack} {
		attempts, err := f.st.ListAttempts(f.ctx, ids[i])
		if err != nil || len(attempts) != 1 || attempts[0].ExternalID == nil || *attempts[0].ExternalID != hash {
			t.Fatalf("episode %d bound to %+v, %v", i+1, attempts, err)
		}
		label, suffix := "2160p", ".4K.mkv"
		if i == 1 {
			label, suffix = "1080p", ".1080p.mkv"
			f.verifier.verification.Width, f.verifier.verification.Height = 1920, 1080
		}
		var j registry.DownloadJob
		for n := 0; n < 8 && j.State != registry.JobCompleted; n++ {
			j = packStep(t, f, ids, i)
		}
		e := upgradeLedger(t, f, attempts[0].ID)
		if j.State != registry.JobCompleted || e.State != registry.AttemptEpisodeRegistered || e.MeasuredQuality != label || e.LibraryPath == nil || !strings.HasSuffix(*e.LibraryPath, suffix) || e.SourceRelPath == nil || upgradeBytes(t, *e.LibraryPath) != upgradeBytes(t, filepath.Join(f.savePath, *e.SourceRelPath)) {
			t.Fatalf("episode %d final = %+v (%s)", i+1, e, j.State)
		}
		history, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: i + 1, Limit: 3})
		if err != nil || len(history.Jobs) != 1 || history.Jobs[0].MinQuality != "1080p" || len(history.Jobs[0].Attempts) != 1 || history.Jobs[0].Attempts[0].MeasuredWidth != e.MeasuredWidth || history.Jobs[0].Attempts[0].MeasuredHeight != e.MeasuredHeight {
			t.Fatalf("missing quality evidence for episode %d: %+v, %v", i+1, history.Jobs, err)
		}
	}
}

func TestQualityMixedPackUsesFileLabels(t *testing.T) {
	f, a := packFixture(t)
	setQuality(f, "4K", "1080p")
	a.addPack(t, f, "A", 1, 3, "2160p", "720p", "1080p")
	a.candidates[0].Title, a.candidates[0].Quality = "Test Show S01 Complete 720p", "720p"
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, All: true, DryRun: true})
	if err != nil || len(batch.Candidates) != 1 || !slices.Equal(batch.Candidates[0].Selected, []int{1, 3}) || batch.Candidates[0].Reasons[2] != "below_min_quality" {
		t.Fatalf("mixed quality decision = %+v, %v", batch.Candidates, err)
	}
}

func TestQualityRejectsLowSingleBeforeHydration(t *testing.T) {
	for _, tc := range []struct{ minimum, label string }{
		{"1080p", "720p"}, {"2160p", "1080p"}, {"720p", "576p"},
	} {
		t.Run(tc.minimum, func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "4K", tc.minimum)
			f.policy.cfg.AllowPack = rules.PackManual
			f.adapter.candidates[0].Title = "Test Show S01E01 " + tc.label
			f.adapter.candidates[0].Quality = "unknown"
			view, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, DryRun: true})
			if err != nil || len(view.Candidates) != 1 || view.Candidates[0].Reason != "below_min_quality" || f.adapter.hydrate != 0 || f.adapter.submit != 0 {
				t.Fatalf("candidates=%+v, hydrate=%d, err=%v", view.Candidates, f.adapter.hydrate, err)
			}
		})
	}
}

func TestQualityChecksAgainBeforeSubmit(t *testing.T) {
	f := newFixture(t)
	setQuality(f, "4K", "1080p")
	manualPlan(t, f)
	f.cfg.Hooks = &faultHooks{boundary: "submitted_before", err: errors.New("simulated interruption")}
	r := f.runner(t)
	f.runUntil(t, r, registry.JobQueued, 4)
	setQuality(f, "4K", "2160p")
	f.cfg.Hooks = nil
	job, step, err := f.runner(t).AdvanceJob(f.ctx, 1)
	if err != nil || job.State != registry.JobWaiting || step.Reason != "quality_policy_changed" || f.adapter.submit != 0 {
		t.Fatalf("low version submitted: %+v, step=%+v, err=%v, submits=%d", job, step, err, f.adapter.submit)
	}
}

func TestQualityTighteningBeforePublishHoldsStage(t *testing.T) {
	for _, change := range []string{"label", "pixels"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "4K", "1080p")
			manualPlan(t, f)
			runUpgradeTo(t, f, "prepared")
			if change == "label" {
				setQuality(f, "4K", "4K")
			} else {
				f.policy.cfg.Verify.MinWidth = 1921
			}
			job, step, err := f.runner(t).AdvanceJob(f.ctx, 1)
			if err != nil || step.Reason != "quality_policy_changed" || job.State != registry.JobWaiting || job.ResumeState == nil || *job.ResumeState != "ingesting" {
				t.Fatalf("recheck = %+v, step=%+v, %v", job, step, err)
			}
			if _, err := os.Stat(f.finalPath); !os.IsNotExist(err) {
				t.Fatalf("published under stricter rule: %v", err)
			}
			ingest, err := f.st.GetIngest(f.ctx, 1)
			if err != nil || ingest.State != registry.IngestPrepared || upgradeBytes(t, ingest.StagingPath) != upgradeBytes(t, f.sourcePath) || f.scan.count() != 0 {
				t.Fatal(ingest, err)
			}
			report, err := f.runner(t).Recover(f.ctx)
			if err != nil || len(report.Errors) > 0 || f.jobs(t)[0].State != registry.JobWaiting || f.adapter.submit != 1 {
				t.Fatalf("recovery changed held job: %+v, %v", report, err)
			}
		})
	}
}

func TestQualityMeasurementAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name, label, minimum, measured string
		w, h                           int
		published                      bool
	}{
		{"unknown label", "", "1080p", "1080p", 1920, 1080, true},
		{"unknown below minimum", "", "1080p", "720p", 1280, 720, false},
		{"false label", "2160p", "1080p", "720p", 1280, 720, false},
		{"tolerance cannot relax minimum", "1080p", "1080p", "720p", 1919, 1080, false},
		{"strict 4k", "2160p", "2160p", "1080p", 3840, 2159, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "2160p", tc.minimum)
			f.policy.cfg.MaxAttempts = 1
			f.policy.cfg.Verify.ResolutionTolerance = .25
			c := &f.adapter.candidates[0]
			c.Quality, c.Title = tc.label, "Test Show S01E01 "+tc.label
			f.verifier.verification.Width, f.verifier.verification.Height = tc.w, tc.h
			manualPlan(t, f)
			want := registry.JobFailed
			if tc.published {
				want = registry.JobCompleted
			}
			f.runUntil(t, f.runner(t), want, 11)
			l := upgradeLedger(t, f, 1)
			if l.MeasuredQuality != tc.measured || (l.ArtifactID != nil) != tc.published || f.verifier.calls != 1 {
				t.Fatalf("verification=%+v calls=%d", l, f.verifier.calls)
			}
			if tc.published {
				if l.LibraryPath == nil || *l.LibraryPath != f.finalPath || upgradeBytes(t, *l.LibraryPath) != upgradeBytes(t, f.sourcePath) {
					t.Fatalf("wrong measured path: %+v", l)
				}
			} else if _, err := os.Stat(filepath.Dir(f.finalPath)); !os.IsNotExist(err) || f.scan.count() != 0 {
				t.Fatalf("low version published: %v", err)
			}
		})
	}
}

func TestQualityFallbackOnlyUpgradesOnRequest(t *testing.T) {
	for _, mode := range []rules.UpgradePolicy{rules.UpgradeManual, rules.UpgradeAuto} {
		t.Run(string(mode), func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "2160p", "1080p")
			qualityIntent(t, f, "2160p", "1080p")
			f.policy.cfg.QualityUpgrade = rules.UpgradeManual
			f.policy.cfg.MaxAttempts = 1
			f.plan(t)
			f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
			original := upgradeBytes(t, f.finalPath)
			first := upgradeLedger(t, f, 1)
			if first.State != registry.AttemptEpisodeRegistered || first.MeasuredQuality != "1080p" || first.LibraryPath == nil || *first.LibraryPath != f.finalPath {
				t.Fatalf("fallback = %+v", first)
			}
			for range 2 {
				if p := f.plan(t); len(p.Created) != 0 || len(p.Errors) != 0 || f.adapter.search != 1 || f.adapter.submit != 1 {
					t.Fatalf("unrequested replacement: %+v", p)
				}
			}
			if mode == rules.UpgradeManual {
				startManagedUpgrade(t, f)
				f.verifier.verification.Width, f.verifier.verification.Height = 1920, 1080
				runUpgradeTo(t, f, "verification")
				if old, next := upgradeLedger(t, f, 1), upgradeLedger(t, f, 2); old.State != registry.AttemptEpisodeRegistered || next.State != registry.AttemptEpisodeRejected || next.MeasuredWidth != 1920 || next.MeasuredHeight != 1080 || upgradeBytes(t, f.finalPath) != original {
					t.Fatalf("failed upgrade old=%+v new=%+v", old, next)
				}
				return
			}
			f.policy.cfg.QualityUpgrade = rules.UpgradeAuto
			offerUpgrade(t, f)
			p := f.plan(t)
			if len(p.Created) != 1 || p.Created[0].UpgradeFrom == nil || *p.Created[0].UpgradeFrom != 1 || p.Created[0].MinQuality != "2160p" || p.Created[0].QualityUpgrade != "auto" {
				t.Fatalf("upgrade = %+v", p)
			}
			runUpgradeTo(t, f, "completed")
			next := upgradeLedger(t, f, 2)
			if next.MeasuredQuality != "2160p" || next.State != registry.AttemptEpisodeRegistered || next.LibraryPath == nil || upgradeBytes(t, *next.LibraryPath) != upgradeBody || upgradeBytes(t, *upgradeIngest(t, f).RollbackArchivePath) != original {
				t.Fatalf("replacement = %+v", next)
			}
			if p := f.plan(t); len(p.Created) != 0 || len(p.Errors) != 0 || f.adapter.submit != 2 {
				t.Fatalf("same quality upgrade loop: %+v", p)
			}
		})
	}
}

func TestQualityUnknownRetainsExactStage(t *testing.T) {
	for _, action := range []string{"cancel", "reprobe", "changed bytes"} {
		t.Run(action, func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "4K", "1080p")
			f.adapter.candidates[0].Title, f.adapter.candidates[0].Quality = "Test Show S01E01", ""
			f.verifier.verification.Width = 0
			manualPlan(t, f)
			j := f.runUntil(t, f.runner(t), registry.JobWaiting, 8)
			e := upgradeLedger(t, f, 1)
			stage := filepath.Join(f.stagingDir, "job-1-attempt-1", filepath.Base(f.sourcePath))
			if j.WaitReason == nil || *j.WaitReason != "quality_unknown" || j.ResumeState == nil || *j.ResumeState != "verifying" || j.NextAttemptAt == nil || e.State != registry.AttemptEpisodePlanned || e.SHA256 == nil || *e.SHA256 != f.hash || upgradeBytes(t, stage) != upgradeBytes(t, f.sourcePath) {
				t.Fatalf("waiting=%+v, ledger=%+v", j, e)
			}
			if _, err := os.Stat(f.finalPath); !os.IsNotExist(err) || f.scan.count() > 0 {
				t.Fatal("unverified file published")
			}
			if action == "cancel" {
				if _, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(stage); !os.IsNotExist(err) {
					t.Fatal("owned staging copy survived cancel")
				}
				return
			}
			f.cfg.Now = func() time.Time { return time.Unix(*j.NextAttemptAt, 0) }
			f.verifier.verification.Width = 1920
			want := registry.JobCompleted
			if action == "changed bytes" {
				if err := os.WriteFile(stage, make([]byte, *e.Bytes), 0600); err != nil {
					t.Fatal(err)
				}
				want = registry.JobFailed
			}
			got := f.runUntil(t, f.runner(t), want, 9)
			if f.adapter.search != 1 || f.adapter.submit != 1 {
				t.Fatal("lost the original attempt")
			}
			if action == "reprobe" && (upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) || f.verifier.calls != 2) {
				t.Fatal("reprobe did not publish the original bytes")
			}
			if action == "changed bytes" && (got.ErrorClass == nil || *got.ErrorClass != "staging" || f.scan.count() != 0) {
				t.Fatalf("changed stage accepted: %+v", got)
			}
		})
	}
}

func TestQualityUnlabelledMustBeVerifiableBeforeStaging(t *testing.T) {
	for _, why := range []string{"capacity_candidate", "verifier_unavailable", "authorization"} {
		t.Run(why, func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "2160p", "1080p")
			f.adapter.candidates[0].Title, f.adapter.candidates[0].Quality = "Test Show S01E01", ""
			manualPlan(t, f)
			f.runUntil(t, f.runner(t), registry.JobVerifying, 6)
			want := registry.JobWaiting
			switch why {
			case "capacity_candidate":
				f.cfg.Capacity = fakeCapacity{}
			case "verifier_unavailable":
				f.cfg.Verifier = nil
				f.cfg.FFprobePath = filepath.Join(f.root, "absent-probe")
				f.cfg.FFMpegPath = filepath.Join(f.root, "absent-decoder")
			case "authorization":
				f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
				want = registry.JobFailed
			}
			j, step, err := f.runner(t).AdvanceJob(f.ctx, 1)
			if err != nil || j.State != want || step.Reason != why || f.adapter.search != 1 || f.adapter.submit != 1 || f.verifier.calls != 0 {
				t.Fatalf("job=%+v step=%+v err=%v", j, step, err)
			}
			if _, err := os.Lstat(filepath.Join(f.stagingDir, "job-1-attempt-1")); !os.IsNotExist(err) {
				t.Fatal("staged without authorization, tools or space")
			}
		})
	}
}

func TestQualitySelectionRechecksFileBeforeStartingPack(t *testing.T) {
	f, a := packFixture(t)
	setQuality(f, "4K", "1080p")
	a.addPack(t, f, "A", 1, 2, "1080p", "2160p")
	a.candidates[0].Title, a.candidates[0].Quality = "Test Show S01 Complete 2160p", "2160p"
	f.cfg.Hooks = selectionHook(func() { setQuality(f, "4K", "4K") })
	ids := packJobs(t, f, 1)
	packStep(t, f, ids, 0)
	if j := packStep(t, f, ids, 0); j.State != registry.JobWaiting || a.starts != 0 || a.stoppedAdds != 1 {
		t.Fatalf("started a low file: %+v, starts=%d", j, a.starts)
	}
}

func TestQualityUnknownRanksAfterFallback(t *testing.T) {
	f, a := packFixture(t)
	setQuality(f, "4K", "1080p")
	a.addPack(t, f, "A", 1, 2, "", "1080p")
	a.candidates[0].Seeders = 200
	a.addPack(t, f, "B", 1, 1, "1080p")
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, All: true, DryRun: true})
	if err != nil || len(batch.Candidates) != 2 || !slices.Equal(batch.Candidates[0].Selected, []int{2}) || !slices.Equal(batch.Candidates[1].Selected, []int{1}) {
		t.Fatalf("unknown label won: %+v, %v", batch.Candidates, err)
	}
	if q, ok := batch.Candidates[0].FileQualities[1]; !ok || q != "" {
		t.Fatalf("mixed pack assigned a false label: %+v", batch.Candidates[0])
	}
}

func TestQualityLegacyUsesTolerance(t *testing.T) {
	f := newFixture(t)
	f.policy.cfg.Verify.ResolutionTolerance = .10
	f.verifier.verification.Width, f.verifier.verification.Height = 1728, 972
	f.plan(t)
	// The looser replacement policy has no legacy target. Applying its default
	// tolerance to the old target would tighten the saved floor to 1920x1080.
	setQuality(f, "1080p", "720p")
	f.policy.cfg.Verify.ResolutionTolerance = 0
	j := f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	e := upgradeLedger(t, f, 1)
	if !j.LegacyQuality || j.MinQuality != "1080p" || j.MinWidth != 1728 || j.MinHeight != 972 || e.MeasuredQuality != "720p" || e.LibraryPath == nil || !strings.HasSuffix(*e.LibraryPath, ".720p.mkv") {
		t.Fatalf("legacy policy=%+v, ledger=%+v", j, e)
	}
}

func TestQualityPreV4RegistrationUsesRecordedEvidence(t *testing.T) {
	f := newFixture(t)
	if _, err := f.st.CreateJob(f.ctx, registry.DownloadJob{MediaType: "tv", TMDBID: 101, Season: intPtr(1), Episode: intPtr(1), TargetQuality: "1080p", Authorization: registry.JobAuthorizationManual}); err != nil {
		t.Fatal(err)
	}
	j := f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	e := upgradeLedger(t, f, 1)
	// A pre-v4 job has a target in the filename and only a band in the ledger.
	e.MeasuredQuality, e.MeasuredWidth, e.MeasuredHeight = "720p", 0, 0
	if err := f.st.UpsertAttemptEpisode(f.ctx, e); err != nil {
		t.Fatal(err)
	}
	title, err := f.st.GetTitle(f.ctx, j.TMDBID)
	if err != nil {
		t.Fatal(err)
	}
	title.NameZH = stringPtr("新登记名")
	from, local, why, err := f.runner(t).upgradeSource(f.ctx, title, coordinate{1, 1}, "2160p")
	if err != nil || why != "" || local != "720p" || from == nil || *from != 1 || upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) {
		t.Fatalf("registered evidence rejected: from=%v local=%s reason=%s err=%v", from, local, why, err)
	}
	if err := os.Rename(f.finalPath, f.finalPath+".moved"); err != nil {
		t.Fatal(err)
	}
	_, _, why, err = f.runner(t).upgradeSource(f.ctx, title, coordinate{1, 1}, "2160p")
	if err != nil || why != "local_changed" {
		t.Fatalf("missing legacy file accepted: %s, %v", why, err)
	}
}

func TestQualityLooserRulesNeverLowerExistingJob(t *testing.T) {
	for _, label := range []string{"1080p", "2160p"} {
		t.Run(label, func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "4K", "4K")
			f.policy.cfg.MaxAttempts = 1
			manualPlan(t, f)
			setQuality(f, "1080p", "720p")
			f.adapter.candidates[0].Title, f.adapter.candidates[0].Quality = "Test Show S01E01 "+label, label
			job := f.runUntil(t, f.runner(t), registry.JobFailed, 8)
			if job.MinQuality != "4K" || job.TargetQuality != "4K" || job.MinWidth != 3840 || f.scan.count() != 0 {
				t.Fatalf("lowered policy: %+v", job)
			}
			if label == "1080p" && (f.adapter.hydrate != 0 || f.adapter.submit != 0) || label == "2160p" && (f.verifier.calls != 1 || upgradeLedger(t, f, 1).MeasuredQuality != "1080p") {
				t.Fatalf("unexpected label %s handling: submits=%d verifies=%d", label, f.adapter.submit, f.verifier.calls)
			}
		})
	}
}

func TestQualityStricterRuleHoldsUnlabelledAfterProbe(t *testing.T) {
	f := newFixture(t)
	setQuality(f, "4K", "1080p")
	f.adapter.candidates[0].Title, f.adapter.candidates[0].Quality = "Test Show S01E01", ""
	manualPlan(t, f)
	f.runUntil(t, f.runner(t), registry.JobVerifying, 6)
	setQuality(f, "4K", "4K")
	job := f.runUntil(t, f.runner(t), registry.JobWaiting, 2)
	e := upgradeLedger(t, f, 1)
	if job.WaitReason == nil || *job.WaitReason != "quality_policy_changed" || job.ResumeState == nil || *job.ResumeState != "verifying" || job.NextAttemptAt == nil || e.State != registry.AttemptEpisodePlanned || e.MeasuredWidth != 1920 || e.SHA256 == nil || *e.SHA256 != f.hash {
		t.Fatalf("lost held file job=%+v episode=%+v", job, e)
	}
	setQuality(f, "4K", "1080p")
	f.cfg.Now = func() time.Time { return time.Unix(*job.NextAttemptAt, 0) }
	f.runUntil(t, f.runner(t), registry.JobCompleted, 8)
	if f.adapter.submit != 1 || f.adapter.search != 1 || upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) {
		t.Fatal("lost original attempt on recovery")
	}
}

func TestQualityTighteningBeforeSearchDoesNotSpendRetries(t *testing.T) {
	f := newFixture(t)
	f.policy.cfg.MaxAttempts = 1
	setQuality(f, "4K", "1080p")
	manualPlan(t, f)
	setQuality(f, "4K", "4K")
	job := f.runUntil(t, f.runner(t), registry.JobWaiting, 4)
	if job.AttemptNo != 0 || job.WaitReason == nil || *job.WaitReason != "quality_policy_changed" || f.adapter.submit != 0 || f.adapter.hydrate != 0 {
		t.Fatalf("tightening spent retries: %+v", job)
	}
}

func TestQualityLegacyTighteningAlsoRechecksSelectedFile(t *testing.T) {
	f := newFixture(t)
	manualPlan(t, f)
	f.runUntil(t, f.runner(t), registry.JobVerifying, 6)
	legacy := f.policy.RouteFor(&registry.Title{TMDBID: 101}, false, rules.RouteManual)
	legacy.TargetQuality = "2160p"
	f.policy.decisions[101] = legacy
	job, step, err := f.runner(t).AdvanceJob(f.ctx, 1)
	if err != nil || job.State != registry.JobWaiting || job.TargetQuality != "1080p" || step.Reason != "quality_policy_changed" || f.verifier.calls != 0 {
		t.Fatalf("ignored stricter legacy target: %+v, %+v, %v", job, step, err)
	}
}

func TestQualityNewMinimumAndByteCountAreHardLimits(t *testing.T) {
	for _, check := range []string{"floor", "bytes"} {
		t.Run(check, func(t *testing.T) {
			f := newFixture(t)
			setQuality(f, "4K", "1080p")
			f.policy.cfg.MaxAttempts = 1
			if check == "bytes" {
				f.verifier.verification.SHA256, f.verifier.verification.Bytes = f.hash, 1
			} else {
				if err := yaml.Unmarshal([]byte("verify: {enforce_quality_floor: false}"), &f.policy.cfg); err != nil {
					t.Fatal(err)
				}
				f.verifier.verification.Width, f.verifier.verification.Height = 1280, 720
			}
			manualPlan(t, f)
			f.runUntil(t, f.runner(t), registry.JobFailed, 8)
			if e := upgradeLedger(t, f, 1); e.State != registry.AttemptEpisodeRejected || e.ArtifactID != nil || f.scan.count() != 0 {
				t.Fatalf("bad %s accepted: %+v", check, e)
			}
		})
	}
}

func TestQualityRawVerifyPolicy(t *testing.T) {
	digest := strings.Repeat("a", 64)
	v := Verification{Complete: true, VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1, Width: 1728, Height: 972, Duration: time.Hour, Bytes: 20, SHA256: digest}
	p := VerifyPolicy{EnforceQualityFloor: true, TargetQuality: "1080p", ResolutionTolerance: .10, ExpectedBytes: 20, ExpectedSHA256: digest}
	if err := ValidateVerification(v, p); err != nil {
		t.Fatalf("legacy tolerance rejected: %v", err)
	}
	p.MinQuality = "1080p"
	if err := ValidateVerification(v, p); !errors.Is(err, ErrVerification) {
		t.Fatalf("explicit minimum relaxed: %v", err)
	}
	p.MinQuality, p.MinHeight = "720p", 973
	if err := ValidateVerification(v, p); !errors.Is(err, ErrVerification) {
		t.Fatalf("independent height ignored: %v", err)
	}
}
