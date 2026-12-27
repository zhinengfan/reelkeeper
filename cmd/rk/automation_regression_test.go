package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestInitialSetupBlocksExplicitTimer(t *testing.T) {
	clearFNTvEnv(t)
	c := newSaveController(&globalOptions{config: t.TempDir()}, &serveOptions{autoInterval: time.Minute, downloadInterval: time.Minute, downloadExplicit: true})
	cycle := c.build()
	defer cycle.stack.Close()
	if cycle.ops != nil || cycle.status.Sync.Interval != 0 || cycle.status.Plan.Interval != 0 || cycle.status.Download.Interval != 0 ||
		cycle.status.Plan.Reason != "setup_pending" || cycle.status.Download.Reason != "setup_pending" {
		t.Fatalf("incomplete setup allowed a stage to start: %+v", cycle.status)
	}
}

func TestLibrarySyncHealthWithoutScheduledSaves(t *testing.T) {
	env := newRoundSyncEnv(t, "")
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-048")
	env.feiniu.setFail(true)
	c := newSaveController(&globalOptions{config: env.dir}, &serveOptions{autoInterval: time.Hour})
	cycle := c.build()
	defer cycle.stack.Close()
	if cycle.status.Sync.Interval != time.Hour || cycle.status.Plan.Interval != 0 || cycle.status.Download.Interval != 0 {
		t.Fatalf("unexpected schedule: %+v", cycle.status)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	check := make(chan struct{}, 1)
	completed := 0
	cycle.run(ctx, check, func(status saveStatus) {
		if status.Sync.Running || status.Sync.Last == 0 {
			return
		}
		completed++
		if completed == 1 {
			check <- struct{}{}
		} else {
			cancel()
		}
	})
	report := cliHealth(t, env.dir)
	for _, stage := range report.Stages {
		if stage.Stage == "sync" && completed == 2 && stage.State == "failed" && stage.IntervalSeconds == 3600 && stage.ConsecutiveFailures == 2 && stage.NextRetryAt > 0 && env.feiniu.count() >= 2 {
			return
		}
	}
	t.Fatalf("sync completions=%d health=%+v", completed, report.Stages)
}

func TestAutoDownloadRefreshesFollow(t *testing.T) {
	f := newV3Run(t, false)
	f.sources += "automation: {enabled: true}\n"
	f.open(t, "a")
	f.follow(t, 2)
	auto := func(extra ...string) string {
		t.Helper()
		args := []string{"auto", "--config", f.dir, "--download", "--maintain-limit", "0", "--json"}
		out, stderr, err := runRoot(t, append(args, extra...)...)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out+stderr, v3Token) || containsSecret(out+stderr) {
			t.Fatal("private input in command report")
		}
		return out
	}
	version := func() int64 {
		t.Helper()
		state, err := f.stack.store.FavoriteStatus(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return state.Revision
	}
	f.favorites.Store("")
	before := version()
	auto()
	if len(f.jobs(t)) != 0 || version() <= before {
		t.Fatal("expected a fresh sync failure and no new job")
	}
	f.feed(v3OldFavorite, v3Favorite)
	before = version()
	auto("--dry-run")
	if len(f.jobs(t)) != 0 || version() != before {
		t.Fatal("dry run refreshed favorites or authorized a new job")
	}
	for range 2 {
		before = version()
		out := auto()
		jobs := f.jobs(t)
		if version() <= before || len(jobs) != 1 || jobs[2].ID <= 0 || strings.Contains(out, "favorite_sync_required") {
			t.Fatalf("expected exactly one job after live sync, got %d", len(jobs))
		}
	}
}
