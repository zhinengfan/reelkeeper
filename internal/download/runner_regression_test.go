package download

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func TestDryRunWithActiveManualJob(t *testing.T) {
	f := newFixture(t)
	r := f.runner(t)
	plan, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	view, err := r.PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 1)
	jobs := f.jobs(t)
	if err != nil || len(view.Candidates) != 1 || !view.Candidates[0].Eligible || len(jobs) != 1 || jobs[0].Version != plan.Job.Version || f.adapter.submit != 0 {
		t.Fatalf("candidates=%d searches=%d jobs=%d adds=%d err=%v", len(view.Candidates), f.adapter.search, len(jobs), f.adapter.submit, err)
	}
}

func TestPlanRecognizesOnlyLocalMedia(t *testing.T) {
	for _, tc := range []struct {
		name, extension string
		wantJobs        int
	}{
		{"Show [US]", ".1080p.mkv", 0},
		{"Show", ".en.vtt", 1},
	} {
		t.Run(tc.name+tc.extension, func(t *testing.T) {
			f := newFixture(t)
			if err := f.st.CreateTitle(f.ctx, &registry.Title{TMDBID: 202, MediaType: "tv", NameEN: &tc.name, State: registry.StateAvailable}); err != nil {
				t.Fatal(err)
			}
			if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 202, Season: 1, Episode: 1, AirDate: stringPtr("20200101")}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{TMDBID: 202, MediaType: "tv", Scope: registry.SaveScopeTitle, Mode: registry.SaveModeOn, TargetQuality: "1080p"}); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(f.mediaRoot, "tv", tc.name)
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tc.name+" S01E01"+tc.extension), []byte("fixture"), 0644); err != nil {
				t.Fatal(err)
			}
			report, err := f.runner(t).PlanTitle(f.ctx, f.now, 202)
			if err != nil || len(report.Errors) != 0 || len(report.Created) != tc.wantJobs {
				t.Fatalf("created=%d want=%d skipped=%v errors=%v err=%v", len(report.Created), tc.wantJobs, report.Skipped, report.Errors, err)
			}
		})
	}
}

func TestVerificationUsesCurrentQualityFloor(t *testing.T) {
	f := newFixture(t)
	f.cfg.Policy = writeDownloadFixtureRules(t, f, true)
	r := f.runner(t)
	f.plan(t)
	job := f.runUntil(t, r, registry.JobVerifying, 5)
	path := filepath.Join(f.root, "rules.yaml")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, []byte("  verify: {min_width: 3840, min_height: 2160}\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	got, step, err := r.AdvanceJob(f.ctx, job.ID)
	if err != nil || got.State != registry.JobWaiting || got.ResumeState == nil || *got.ResumeState != "searching" || step.Reason != "verification" {
		t.Fatalf("1920x1080 under 3840x2160 rule: state=%s reason=%s err=%v", got.State, step.Reason, err)
	}
}

func TestRunDueRespectsCurrentRoundLimit(t *testing.T) {
	f := newFixture(t)
	f.cfg.Policy = writeDownloadFixtureRules(t, f, true)
	r := f.runner(t)
	seedPlanTitleNeighbor(t, f, 202, registry.SaveModeOn)
	if jobs := f.plan(t).Created; len(jobs) != 2 {
		t.Fatal(jobs)
	}
	path := filepath.Join(f.root, "rules.yaml")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, []byte("  max_tasks_per_round: 2\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := r.RunDue(f.ctx, 0)
	if err != nil || report.Advanced != 2 {
		t.Fatalf("advanced=%d want=2 err=%v", report.Advanced, err)
	}
}

func TestSlowDownloadYieldsToNextJob(t *testing.T) {
	f := newFixture(t)
	now := f.now
	f.cfg.Now = func() time.Time { return now }
	r := f.runner(t)
	f.plan(t)
	f.runUntil(t, r, registry.JobDownloading, 3)
	id := f.adapter.candidates[0].ExternalID
	state := f.adapter.states[id]
	state.Complete, state.Progress = false, .5
	f.adapter.states[id] = state
	seedPlanTitleNeighbor(t, f, 202, registry.SaveModeOn)
	second := f.plan(t).Created[0]
	for i := 0; i < 4; i++ {
		now = now.Add(f.policy.DownloadConfig().PollInterval)
		report, err := r.RunDue(f.ctx, 1)
		if err != nil || len(report.Errors) != 0 || report.Advanced > 1 {
			t.Fatal(report, err)
		}
	}
	job, err := f.st.GetJob(f.ctx, second.ID)
	if err != nil || job.State == registry.JobRequested {
		t.Fatalf("after four rounds second=%s err=%v", job.State, err)
	}
}

func TestResumeUsesOriginalDownloaderTarget(t *testing.T) {
	for _, change := range []string{"instance", "path", "category"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			f.adapter.inspectErr = errors.New("offline")
			f.plan(t)
			job := f.runUntil(t, f.runner(t), registry.JobWaiting, 4)
			f.adapter.inspectErr = nil
			now := time.Unix(*job.NextAttemptAt+1, 0)
			f.cfg.Now = func() time.Time { return now }
			original := f.cfg
			switch change {
			case "instance":
				f.cfg.AdapterInstanceID = "second"
			case "path":
				f.cfg.SavePath = filepath.Join(f.root, "other")
			case "category":
				f.cfg.Category = "second"
			}
			r := f.runner(t)
			for i := 0; i < 2; i++ {
				var err error
				job, _, err = r.AdvanceJob(f.ctx, job.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if f.adapter.submit != 0 || job.State != registry.JobWaiting || job.WaitReason == nil || *job.WaitReason != "external_conflict" {
				t.Fatalf("submits to changed %s=%d, state=%s", change, f.adapter.submit, job.State)
			}
			now = time.Unix(*job.NextAttemptAt+1, 0)
			f.cfg = original
			f.runUntil(t, f.runner(t), registry.JobDownloading, 3)
			if f.adapter.submit != 1 {
				t.Fatalf("submits after restoring %s=%d", change, f.adapter.submit)
			}
		})
	}
}

func TestResolutionSuffixInSingleEpisodeFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		want registry.JobState
	}{
		{"Test Show S01E01-1080p.mkv", registry.JobVerifying},
		{"Test Show 1x01-1080p.mkv", registry.JobVerifying},
		{"Test.Show.S01E01v2.1080p.mkv", registry.JobVerifying},
		{"Test.Show.S01E01v2-720p.mkv", registry.JobVerifying},
		{"Test.Show.S01E01-E02v2.1080p.mkv", registry.JobFailed},
		{"Test.Show.S01E01v2-E02v3.1080p.mkv", registry.JobFailed},
		{"Test Show EP01-720p.mkv", registry.JobVerifying},
		{"Test Show Type01-03 S01E01.mkv", registry.JobVerifying},
		{"Test Show S01E01-02.1080p.mkv", registry.JobFailed},
		{"Test Show 1x01-1x03.mkv", registry.JobFailed},
		{"Test Show EP01-EP03.mkv", registry.JobFailed},
		{"Test Show 第1至3集.mkv", registry.JobFailed},
		{"Test Show 1x01-03.mkv", registry.JobFailed},
		{"Test Show EP01-03.mkv", registry.JobFailed},
		{"Test Show E01-E03.mkv", registry.JobFailed},
		{"Test Show S01E01E02E03.1080p.mkv", registry.JobFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			c := &f.adapter.candidates[0]
			file := f.adapter.fileMap[c.ExternalID][0]
			file.Name = tc.name
			_, err := selectEpisodeFile([]ExternalFile{file}, f.savePath, 1, 1)
			if (err == nil) != (tc.want == registry.JobVerifying) {
				t.Fatalf("legacy file selection: %v", err)
			}
			file.Name = "S01 " + tc.name
			c.ExternalID, c.Payload = singleTorrent(t, file.Name, file.Size)
			f.adapter.fileMap[c.ExternalID] = []ExternalFile{file}
			if err := os.Rename(f.sourcePath, filepath.Join(f.savePath, file.Name)); err != nil {
				t.Fatal(err)
			}
			route := f.policy.RouteFor(&registry.Title{TMDBID: 101}, false, rules.RouteAuto)
			route.TargetQuality = "720p"
			f.policy.decisions[101] = route
			f.policy.cfg.MaxAttempts = 1
			manualPlan(t, f)
			f.runUntil(t, f.runner(t), tc.want, 4)
			if (f.adapter.submit == 1) != (tc.want == registry.JobVerifying) {
				t.Fatalf("unexpected submits=%d", f.adapter.submit)
			}
		})
	}
}

func TestPlanSkipsTargetBelowRouteMinimum(t *testing.T) {
	f := newFixture(t)
	d := f.policy.RouteFor(&registry.Title{TMDBID: 101}, false, rules.RouteAuto)
	d.MinQuality = "2160p"
	f.policy.decisions[101] = d
	r := f.runner(t)
	if _, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 1); !errors.Is(err, ErrAuthorization) {
		t.Errorf("manual plan below the minimum: err=%v", err)
	}
	report := f.plan(t)
	if len(report.Created) != 0 || len(report.Skipped) != 1 || report.Skipped[0].Reason != "below_min_quality" {
		t.Fatalf("created=%d skipped=%v", len(report.Created), report.Skipped)
	}
}

func TestReloadedStallDeadline(t *testing.T) {
	f := newFixture(t)
	f.cfg.Policy = writeDownloadFixtureRules(t, f, true)
	now := f.now
	f.cfg.Now = func() time.Time { return now }
	r := f.runner(t)
	job := f.plan(t).Created[0]
	f.runUntil(t, r, registry.JobDownloading, 4)
	id := f.adapter.candidates[0].ExternalID
	state := f.adapter.states[id]
	state.Complete, state.Progress = false, .5
	f.adapter.states[id] = state
	if _, err := r.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.root, "rules.yaml")
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(buf, []byte("  poll_interval: 1m\n  stall_after: 10m\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(11 * time.Minute)
	_, _, before, _, _, _, _ := f.adapter.counts()
	for i := 0; i < 3; i++ {
		rep, err := r.RunDue(f.ctx, 1)
		if err != nil || len(rep.Errors) > 0 {
			t.Fatal(rep, err)
		}
	}
	_, _, after, _, _, _, _ := f.adapter.counts()
	job, err = f.st.GetJob(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != registry.JobWaiting || job.WaitReason == nil || *job.WaitReason != "stall" || after-before != 1 || job.NextAttemptAt == nil || *job.NextAttemptAt != now.Add(time.Minute).Unix() {
		t.Fatalf("11m after last progress, 3 rounds: state=%s, inspections=%d; want waiting(stall), inspections=1", job.State, after-before)
	}
}

func TestCanceledQueuedOnChangedTarget(t *testing.T) {
	f := newFixture(t)
	now := f.now
	f.cfg.Now = func() time.Time { return now }
	r := f.runner(t)
	f.adapter.inspectErr = os.ErrDeadlineExceeded
	f.plan(t)
	job := f.runUntil(t, r, registry.JobWaiting, 5)
	if job.ResumeState == nil || *job.ResumeState != "queued" {
		t.Fatal(job)
	}
	if _, err := f.st.CancelSaveIntent(f.ctx, *job.IntentID, *job.IntentRevision); err != nil {
		t.Fatal(err)
	}
	f.adapter.inspectErr = nil
	f.cfg.Category = "new-tv"
	r = f.runner(t)
	for n := 0; n < 3; n++ {
		if job.State == registry.JobFailed {
			break
		}
		now = time.Unix(*job.NextAttemptAt+1, 0)
		for step := 0; step < 2; step++ {
			var err error
			job, _, err = r.AdvanceJob(f.ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	plan, err := r.PlanEpisode(f.ctx, now, 101, 1, 1)
	if job.State != registry.JobFailed || job.ErrorClass == nil || *job.ErrorClass != "authorization" || err != nil || !plan.Created || f.adapter.submit != 0 {
		reason := ""
		if job.WaitReason != nil {
			reason = *job.WaitReason
		}
		t.Fatalf("canceled intent after downloader change: state=%s reason=%s manual_plan=%v submits=%d; want failed and manual plan created", job.State, reason, err, f.adapter.submit)
	}
}
