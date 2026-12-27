package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestSaveIntervalsRespectDeployment(t *testing.T) {
	doc := &config.Sources{FNTv: config.FNTVConfig{Base: "https://library.invalid"}}
	off := saveIntervals(doc, &serveOptions{autoInterval: time.Minute})
	if off.Download.Interval != 0 || off.Plan.Interval != 0 {
		t.Fatal("old settings silently started saving")
	}
	only := saveIntervals(doc, &serveOptions{downloadInterval: time.Minute, autoExplicit: true})
	if only.Download.Interval <= 0 || only.Plan.Interval > 0 || only.Sync.Interval > 0 {
		t.Fatal("executor-only started another stage")
	}
	doc.Automation.Enabled = true
	enabled := saveIntervals(doc, &serveOptions{})
	if enabled.Sync.Interval != 15*time.Minute || enabled.Plan.Interval != 15*time.Minute || enabled.Download.Interval != time.Minute {
		t.Fatalf("defaults %+v", enabled)
	}
	blocked := saveIntervals(doc, &serveOptions{autoExplicit: true, downloadExplicit: true})
	if blocked.Plan.Reason != "auto_interval_zero" || blocked.Download.Reason != "download_interval_zero" || blocked.Sync.Interval > 0 {
		t.Fatalf("flag override lost %+v", blocked)
	}
}

func TestSavingWithoutLibraryDoesNotRequireSync(t *testing.T) {
	for _, name := range []string{"FNTV_BASE", "FNTV_TOKEN", "FNTV_AUTHX_SALT", "FNTV_AUTHX_API_KEY"} {
		t.Setenv(name, "")
	}
	doc := &config.Sources{FNTv: config.FNTVConfig{MediaRoot: t.TempDir()}}
	doc.Automation.Enabled = true
	check := func(wantSync bool) {
		t.Helper()
		s := saveIntervals(doc, &serveOptions{})
		if (s.Sync.Interval > 0) != wantSync || (!wantSync && s.Sync.Reason != "sync_user_state_disabled") || s.Download.Interval == 0 || s.Plan.Interval == 0 {
			t.Fatalf("sync enabled want %v, stages %+v", wantSync, s)
		}
	}
	check(false)
	doc.Automation.FavoriteRef = "off"
	check(false)
	doc.Automation.FavoriteRef = "active"
	check(true)
	doc.Automation.FavoriteRef = ""
	doc.FNTv.Credential = "configured"
	check(true)
	doc.FNTv.Credential = ""
	enabled := true
	doc.FNTv.SyncUserState = &enabled
	check(true)
	doc.FNTv.SyncUserState = nil
	t.Setenv("FNTV_BASE", "https://library.invalid")
	check(true)
	enabled = false
	doc.FNTv.SyncUserState = &enabled
	check(false)
}

func TestSaveCycleMergesTriggersAndReadsOneReport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	controller := newSaveController(nil, &serveOptions{})
	ops := &fakeDownloadOps{}
	cycle := saveCycle{ops: ops, reports: &controller.reports}
	cycle.status = saveIntervals(&config.Sources{FNTv: config.FNTVConfig{Base: "https://library.invalid"}, Services: config.Services{Automation: config.Automation{Enabled: true}}}, &serveOptions{})
	syncs := 0
	cycle.sync = func(context.Context) (int, string) {
		syncs++
		ops.calls = append(ops.calls, "Sync")
		if syncs == 1 {
			for i := 0; i < 8; i++ {
				controller.checkNow()
			}
		}
		return 1, ""
	}
	cycle.run(ctx, controller.check, func(state saveStatus) {
		if syncs == 2 && state.Download.Count == 1 && len(ops.calls) == 7 {
			cancel()
		}
	})
	if !slices.Equal(ops.calls, []string{"Recover", "Sync", "Plan", "RunDue", "Sync", "Plan", "RunDue"}) || len(controller.check) > 0 {
		t.Fatalf("calls %v pending=%d", ops.calls, len(controller.check))
	}
	controller.reports.record(download.PlanReport{Created: []registry.DownloadJob{{TMDBID: 9}}, Waiting: []download.PlanWait{{TMDBID: 10}}})
	for i := 0; i < 3; i++ {
		report, err := controller.reports.ReportForTitle(9)
		if err != nil || len(report.Created) != 1 || len(report.Waiting) != 0 || len(ops.calls) != 7 {
			t.Fatal("reading a report mixed titles or scheduled work")
		}
	}
}

func TestSavedSettingsActivateWithoutPlaybackOrRestart(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires a platform with statfs")
	}
	e := newWiringEnv(t)
	t.Setenv("FNTV_BASE", "https://library.invalid")
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("TMDB_API_KEY", "")
	path := e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n  capacity:\n    headroom_gb: 0.001\n    minimum_reserve_gb: 0.001\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(e.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	title := &registry.Title{TMDBID: 51, MediaType: "tv", State: registry.StateWatching}
	if err := st.CreateTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	day := "20200101"
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 51, Season: 2, Episode: 3, AirDate: &day, State: episodeRowStatePtr(store.EpisodeStateDiscovered)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 51, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: intPtrCLI(2), Mode: registry.SaveModeOn, TargetQuality: "1080p"}); err != nil {
		t.Fatal(err)
	}
	controller := newSaveController(&globalOptions{config: e.dir}, &serveOptions{autoInterval: defaultAutoInterval})
	done := controller.start(ctx)
	defer func() { cancel(); <-done }()
	wait := func(ok func(saveStatus) bool) {
		for !ok(controller.snapshot()) {
			if ctx.Err() != nil {
				t.Fatalf("status %+v", controller.snapshot())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	wait(func(s saveStatus) bool { return s.Plan.Reason == "disabled" })
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, []byte("automation:\n  enabled: true\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	controller.reloadConfig()
	wait(func(s saveStatus) bool { return s.Download.Last > 0 })
	status := controller.snapshot()
	if status.Plan.Count != 1 || status.Download.Count != 1 || status.Sync.Reason != "fntv_authorization_required" {
		t.Fatalf("stage status %+v", status)
	}
	jobs, err := st.ListJobs(ctx, store.JobFilter{})
	if err != nil || len(jobs) != 1 || *jobs[0].Season != 2 || jobs[0].State != registry.JobSearching {
		t.Fatalf("unexpected jobs %+v err=%v", jobs, err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	controller.reloadConfig()
	wait(func(s saveStatus) bool { return !s.Configured && s.Download.Interval == 0 })
	if p, q := e.counts(); p != 0 || len(q) != 0 {
		t.Fatal("disabled executor touched a service")
	}
}

func TestSaveControllerPausesUntilPublicationCompletes(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "routing: []\n")
	c := newSaveController(&globalOptions{config: e.dir}, &serveOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	done := c.start(ctx)
	defer func() { cancel(); <-done }()
	for c.runningRevision() == "" && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	prev := c.runningRevision()
	resume, err := c.pause(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.writeRules(t, "routing: []\n# updated\n")
	c.reloadConfig()
	before := c.runningRevision()
	resume()
	if before != prev {
		t.Fatal("read draft while held")
	}
	for c.runningRevision() == prev && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("new configuration not loaded")
	}
}
