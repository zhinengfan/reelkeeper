//go:build linux || darwin

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func healthController(t *testing.T, dir string) *saveController {
	t.Helper()
	if _, err := store.RegistrySnapshots(t.Context(), dir, false); err != nil {
		t.Fatal(err)
	}
	return newSaveController(&globalOptions{config: dir}, &serveOptions{autoInterval: time.Minute, downloadInterval: time.Minute})
}

func sharedHealthStage(t *testing.T, c *saveController, name, summary string) health.Stage {
	t.Helper()
	app, err := newSetupApplication(c)
	if err != nil {
		t.Fatal(err)
	}
	cli := cliHealth(t, app.dir)
	admin := adminStatus(t, app).BusinessHealth
	agent, err := app.AgentStatus(t.Context())
	if err != nil || agent.BusinessHealth == nil || !agent.BusinessHealth.Safe() {
		t.Fatal("missing safe agent health", err)
	}
	if !slices.Equal(cli.Stages, admin.Stages) || !slices.Equal(cli.Stages, agent.BusinessHealth.Stages) {
		t.Fatal("CLI, panel and Agent disagree on stage health")
	}
	if cli.State != summary || admin.State != summary || agent.BusinessHealth.State != summary {
		t.Errorf("want %s, got CLI=%s panel=%s Agent=%s", summary, cli.State, admin.State, agent.BusinessHealth.State)
	}
	for _, stage := range cli.Stages {
		if stage.Stage == name {
			return stage
		}
	}
	t.Fatalf("missing %s health", name)
	return health.Stage{}
}

func TestPlanHealthMissingEpisodeDates(t *testing.T) {
	clearFNTvEnv(t)
	t.Setenv("RK_SOURCES", "")
	t.Setenv("TMDB_API_KEY", "")
	env := newWiringEnv(t)
	env.sourcesYAML(t, env.goodBTEntries())
	env.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n  capacity: {headroom_gb: 0.001, minimum_reserve_gb: 0.001}\n")
	st := env.deps(t).Store
	ctx := t.Context()
	const id = 51
	if err := st.CreateTitle(ctx, &registry.Title{TMDBID: id, MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	setDate := func(ep int, day *string) {
		t.Helper()
		if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: 2, Episode: ep, AirDate: day}); err != nil {
			t.Fatal(err)
		}
	}
	for ep := 1; ep <= 3; ep++ {
		setDate(ep, nil)
	}
	if _, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{
		TMDBID: id, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: intPtrCLI(2), Mode: registry.SaveModeOn, TargetQuality: "1080p",
	}); err != nil {
		t.Fatal(err)
	}
	c := healthController(t, env.dir)
	plan := func(created int, summary string) health.Stage {
		t.Helper()
		round, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cycle := c.build(round)
		defer cycle.stack.Close()
		cycle.run(round, nil, func(status saveStatus) {
			if status.Plan.Last != 0 {
				cancel()
			}
		})
		if cycle.status.Plan.Last == 0 || cycle.status.Plan.Count != created {
			t.Fatalf("want %d jobs, got %+v", created, cycle.status.Plan)
		}
		return sharedHealthStage(t, c, "plan", summary)
	}
	checkMissing := func(stage health.Stage) {
		t.Helper()
		if stage.State != "missing_metadata" || stage.Complete || stage.Reason != "tmdb_key_missing" || stage.NextStep != "check_tmdb_key" {
			t.Errorf("missing dates with no key: %+v", stage)
		}
	}
	checkMissing(plan(0, "degraded"))
	report, err := c.reports.ReportForTitle(id)
	if err != nil || len(report.Skipped) != 3 || len(report.Waiting) != 0 {
		t.Fatal("expected three skipped episodes", err)
	}
	for _, skip := range report.Skipped {
		if skip.Reason != "episode_dates_missing" || skip.Detail != "tmdb_key_missing" {
			t.Fatal("missing planner diagnosis", skip)
		}
	}
	setDate(1, strPtr("20240101"))
	checkMissing(plan(1, "degraded"))
	setDate(2, strPtr("29990101"))
	setDate(3, strPtr("29990102"))
	if stage := plan(0, "idle"); stage.State != "idle" || !stage.Complete || stage.Reason != "" || stage.ConsecutiveFailures != 0 || stage.RecoveredAt == 0 {
		t.Errorf("known future dates should be idle: %+v", stage)
	}
}

func TestPlanHealthDateRemedies(t *testing.T) {
	for _, tc := range []struct{ detail, reason, step string }{
		{"tmdb_no_date", "tmdb_no_date", "check_episode_dates"},
		{"tmdb_timeout", "tmdb_timeout", "retry"},
		{"episode_dates_write_failed", "episode_dates_write_failed", "check_registry"},
		{"", "episode_dates_missing", "check_episode_dates"},
		{"private_detail", "episode_dates_missing", "check_episode_dates"},
	} {
		report := download.PlanReport{Skipped: []download.PlanSkip{{Reason: "episode_dates_missing", Detail: tc.detail}}}
		row := roundSample("plan", time.Minute, 0, planIssue(report))
		if row.State != "missing_metadata" || row.Complete || row.Reason != tc.reason || row.NextStep != tc.step {
			t.Errorf("detail %q: %+v", tc.detail, row)
		}
	}
}

func TestDownloadHealthVerification(t *testing.T) {
	dir, _ := healthFixture(t)
	c := healthController(t, dir)
	h := newRoundHealth(dir, &config.Sources{}, time.Minute)
	retry := time.Now().Add(time.Minute).Unix()
	result := download.RunReport{Steps: []download.JobStep{{To: registry.JobWaiting, Reason: "verification"}}}
	h.finish("download", stageStatus{Interval: time.Minute, Next: retry, Reason: downloadIssue(result)})
	stage := sharedHealthStage(t, c, "download", "degraded")
	if stage.State != "verification_failed" || stage.Reason != "verification" || stage.Complete ||
		stage.NextStep != "check_media" || !stage.Retryable || stage.NextRetryAt != retry {
		t.Errorf("download verification should point to the file: %+v", stage)
	}
}

func TestMaintenanceHealthPartialVerification(t *testing.T) {
	clearFNTvEnv(t)
	t.Setenv("RK_SOURCES", "")
	env := newFullSeasonEnv(t, "one", "two", "three")
	env.maintainLimit = 2
	env.addMultiTitleSite(t, "demo",
		fakeCMSSite{vodID: 1202, title: "部分验片", episodes: 3, actor: "示例甲"},
		fakeCMSSite{vodID: 1203, title: "错峰重试", episodes: 2, actor: "示例乙"})
	seedAvailableWithEpisode(t, env, 903, "部分验片", 1202, []int{2, 3})
	env.breakPlaylist(t, "demo", 1202, 3)
	stack := env.newStack(t, 0)
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	c := healthController(t, env.dir)
	run := func() *pipeline.MaintainReport {
		t.Helper()
		report := env.runRound(t, stack)
		c.recordMaintenance(report, nil)
		return report.Maintain
	}
	checkFailure := func(phase string, retry *time.Time, failures int) health.Stage {
		t.Helper()
		stage := sharedHealthStage(t, c, "maintenance", "degraded")
		if stage.State != "verification_failed" || stage.Reason != "verification" || stage.Complete ||
			!stage.Retryable || stage.NextStep != "check_playback" || stage.NextRetryAt != retry.Unix() ||
			stage.ConsecutiveFailures != failures || stage.LastAttemptAt == 0 || stage.LastSuccessAt != 0 || stage.LastCompleteAt != 0 {
			t.Errorf("%s: %+v", phase, stage)
		}
		return stage
	}
	first := run()
	if first.Failed != 0 || len(first.Rows) != 1 || first.Rows[0].RetryAt == nil || !slices.Equal(first.Rows[0].FilledEpisodes, []int{2}) ||
		!slices.Equal(first.Rows[0].Unverified, []int{3}) {
		t.Fatalf("expected E02 saved and E03 deferred: %+v", first.Rows)
	}
	retry := first.Rows[0].RetryAt
	failed := checkFailure("partial", retry, 1)
	requests := env.playlistRequestCount()
	if cooling := run(); cooling.Cooling != 1 || cooling.Reasons["verification"] != 1 || cooling.Failed != 0 ||
		len(cooling.Rows) != 0 || env.playlistRequestCount() != requests {
		t.Fatal("cooldown should report the reason without another attempt")
	}
	if stage := checkFailure("cooldown", retry, 1); stage.LastAttemptAt != failed.LastAttemptAt {
		t.Error("cooldown counted as a new attempt")
	}
	now = retry.Add(-30 * time.Second)
	seedAvailableWithEpisode(t, env, 904, "错峰重试", 1203, []int{2})
	env.breakPlaylist(t, "demo", 1203, 2)
	again := run()
	if again.Cooling != 1 || again.Reasons["verification"] != 2 || again.Failed != 1 ||
		len(again.Rows) != 1 || again.Rows[0].RetryAt == nil || !again.Rows[0].RetryAt.After(*retry) {
		t.Fatalf("expected another verification failure: %+v", again.Rows)
	}
	checkFailure("overlap", retry, 2)
	env.mu.Lock()
	clear(env.badPlaylists)
	env.mu.Unlock()
	now = *retry
	if fixed := run(); fixed.Cooling != 1 || fixed.Filled != 1 || !slices.Equal(fixed.Rows[0].FilledEpisodes, []int{3}) {
		t.Fatalf("expected E03 saved on recovery: %+v", fixed.Rows)
	}
	checkFailure("second title still cooling", again.Rows[0].RetryAt, 2)
	now = *again.Rows[0].RetryAt
	if fixed := run(); fixed.Filled != 1 || !slices.Equal(fixed.Rows[0].FilledEpisodes, []int{2}) {
		t.Fatalf("expected second title to recover: %+v", fixed.Rows)
	}
	stage := sharedHealthStage(t, c, "maintenance", "ok")
	if stage.State != "ok" || !stage.Complete || stage.ConsecutiveFailures != 0 || stage.RecoveredAt == 0 ||
		stage.NextRetryAt != 0 || stage.Reason != "" || stage.LastSuccessAt == 0 || stage.LastCompleteAt == 0 {
		t.Errorf("recovery: %+v", stage)
	}
}

func TestMaintenanceHealthMissingMountDuringCooldown(t *testing.T) {
	clearFNTvEnv(t)
	t.Setenv("RK_SOURCES", "")
	env := newFullSeasonEnv(t, "one", "two")
	env.maintainLimit = 1
	site := env.addSite(t, fakeCMSSite{key: "demo", vodID: 1204, title: "示例节目", episodes: 2, actor: "示例甲"})
	seedAvailableWithEpisode(t, env, 905, site.title, site.vodID, []int{2})
	stack := env.newStack(t, 0)
	c := healthController(t, env.dir)
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	detached := filepath.Join(t.TempDir(), "detached")
	if err := os.Rename(env.mediaRoot, detached); err != nil {
		t.Fatal(err)
	}
	run := func() *pipeline.MaintainReport {
		t.Helper()
		r := env.runRound(t, stack)
		c.recordMaintenance(r, nil)
		return r.Maintain
	}
	first := run()
	if first.Failed != 1 || len(first.Rows) != 1 || first.Rows[0].RetryAt == nil {
		t.Fatalf("expected one failed write with a retry: %+v", first)
	}
	retry := *first.Rows[0].RetryAt
	failed := sharedHealthStage(t, c, "maintenance", "degraded")
	if cool := run(); cool.Cooling != 1 || cool.Failed != 0 {
		t.Fatalf("expected backoff without a new attempt: %+v", cool)
	}
	held := sharedHealthStage(t, c, "maintenance", "degraded")
	if held.Complete || held.RecoveredAt != 0 || held.ConsecutiveFailures != 1 ||
		held.LastAttemptAt != failed.LastAttemptAt || held.Reason != failed.Reason ||
		failed.NextRetryAt != retry.Unix() || held.NextRetryAt != retry.Unix() {
		t.Fatalf("incorrect cooldown: first=%+v next=%+v", failed, held)
	}
	if err := os.Rename(detached, env.mediaRoot); err != nil {
		t.Fatal(err)
	}
	now = retry
	if fixed := run(); fixed.Filled != 1 {
		t.Fatalf("expected recovery: %+v", fixed)
	}
	stage := sharedHealthStage(t, c, "maintenance", "ok")
	if !stage.Complete || stage.RecoveredAt == 0 || stage.NextRetryAt != 0 {
		t.Fatalf("expected confirmed recovery: %+v", stage)
	}
}
