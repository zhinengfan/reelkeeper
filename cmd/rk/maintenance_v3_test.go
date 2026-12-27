package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestMaintainT16BudgetAfterFiltering(t *testing.T) {
	ctx := context.Background()
	env := newFullSeasonEnv(t, "one")
	env.maintainLimit = 8
	var shows []fakeCMSSite
	for id := int64(1); id <= 48; id++ {
		name := fmt.Sprintf("虚构剧集%03d", id)
		var missing []int
		if id <= 28 || id > 43 {
			missing = []int{2}
		}
		seedAvailableWithEpisode(t, env, id, name, 5000+id, missing)
		if id > 43 {
			shows = append(shows, fakeCMSSite{title: name, vodID: 5000 + id, remarks: "更新至2集", episodes: 2, actor: "示例演员"})
		}
	}
	env.addMultiTitleSite(t, "demo", shows...)
	stack := env.newStack(t, 0)
	for id := int64(1); id <= 28; id++ {
		if _, _, err := stack.store.AddWithdrawal(ctx, registry.Withdrawal{TMDBID: id, Scope: registry.WithdrawalScopeTitle}); err != nil {
			t.Fatal(err)
		}
	}
	report := env.runRound(t, stack).Maintain
	if report == nil || report.Others != 5 || report.Deferred != 0 || report.Filled != 5 || report.Failed != 0 {
		t.Fatalf("five gaps should all fit in the first round: %+v", report)
	}
	for id := int64(44); id <= 48; id++ {
		if ok, err := stack.store.HasEpisodeArtifact(ctx, id, 1, 2); !ok || err != nil {
			t.Errorf("title %d was not filled: %v", id, err)
		}
	}
	if calls, _ := env.tmdb.calls(); calls != 2 || report.MetadataChecked != 2 || report.Reasons["withdrawn"] != 28 {
		t.Errorf("empty/withdrawn titles consumed %d metadata calls", calls)
	}
}

func TestMaintainT16FinishedSeasonScope(t *testing.T) {
	ctx := context.Background()
	env := newFullSeasonEnv(t, "one")
	env.maintainLimit = 8
	const id = 901
	const name = "示例巡游"
	env.addMultiTitleSite(t, "demo",
		fakeCMSSite{title: name, vodID: 1001, episodes: 5, actor: "示例甲"},
		fakeCMSSite{title: name + " 第二季", vodID: 1002, episodes: 5, actor: "示例乙"})
	dir, _ := seedAvailableWithEpisode(t, env, id, name, 1001, nil)
	backfillSQL(t, env, "UPDATE title SET state='Finished'")
	stack := env.newStack(t, 0)
	for ep := 1; ep <= 4; ep++ {
		date := "20221201"
		if ep == 3 {
			date = "29991231"
		}
		if err := stack.store.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: 2, Episode: ep, AirDate: &date, State: episodeRowStatePtr(store.EpisodeStateMissing)}); err != nil {
			t.Fatal(err)
		}
	}
	season, ep := 2, 2
	if _, _, err := stack.store.AddWithdrawal(ctx, registry.Withdrawal{TMDBID: id, Scope: registry.WithdrawalScopeEpisode, Season: &season, Episode: &ep}); err != nil {
		t.Fatal(err)
	}
	backfillSQL(t, env, `INSERT INTO source(tmdb_id,season,episode,kind,locator,alive,priority) VALUES
        (901,1,5,'cms','demo|1001',1,1000),
        (901,2,3,'cms','demo|1002',1,1000)`)
	report := env.runRound(t, stack).Maintain
	if report == nil || report.Failed != 0 || report.Filled != 2 || report.Others != 1 {
		t.Fatalf("expected only S02E01 and S02E04 of a finished title: %+v", report)
	}
	if len(report.Rows) != 1 || report.Rows[0].Season != 2 || !slices.Equal(report.Rows[0].MissingEpisodes, []int{1, 4}) {
		t.Fatalf("withdrawn and future coordinates entered the plan: %+v", report.Rows)
	}
	for _, n := range []int{1, 4} {
		content, err := os.ReadFile(filepath.Join(dir, strmFileName(name, 2, n)))
		if err != nil || !strings.Contains(string(content), "season=2") {
			t.Errorf("S02E%02d not published correctly: %v", n, err)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*.strm")); len(files) != 3 {
		t.Errorf("unexpected episode files: %v", files)
	}
	if title, err := stack.store.GetTitle(ctx, id); err != nil || title.State != registry.StateFinished {
		t.Errorf("finished state changed: %+v, %v", title, err)
	}
}

func TestMaintainF8PlaybackFailureIsNotWriteFailure(t *testing.T) {
	env := newFullSeasonEnv(t, "one", "two")
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{key: "demo", vodID: 1201, title: "模拟验片", remarks: "更新至2集", episodes: 2, actor: "示例甲"})
	seedAvailableWithEpisode(t, env, 902, site.title, site.vodID, []int{2})
	env.badPlaylists["/cdn/demo/1201/e2.m3u8"] = struct{}{}
	report := env.runRound(t, env.newStack(t, 0)).Maintain
	if report == nil || report.Failed != 1 || len(report.Rows) != 1 || strings.Contains(report.Rows[0].Detail, "write failed") || !strings.Contains(report.Rows[0].Detail, "verification") {
		t.Fatalf("bad playlist should identify verification failure: %+v", report)
	}
	if row := report.Rows[0]; row.Stage != "verify" || row.Reason != "verification" || row.Next == "" || row.RetryAt == nil || report.Reasons["verification"] != 1 {
		t.Fatalf("incomplete failure diagnosis: %+v", report)
	}
}

func TestMaintainT16FavoritesLeaveRoomAndRotate(t *testing.T) {
	env := newFullSeasonEnv(t, "one")
	env.maintainLimit = 8
	env.addMultiTitleSite(t, "empty")
	for id := int64(1); id <= 18; id++ {
		seedAvailableWithEpisode(t, env, id, fmt.Sprintf("轮换示例%02d", id), id, []int{2})
		if id <= 16 {
			seedFavorited(t, env.dir, id)
		}
	}
	stack := env.newStack(t, 0)
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	visited := map[int64]bool{}
	for round := 0; round < 3; round++ {
		report := env.runRound(t, stack).Maintain
		if report.Favorites != 7 || report.Others != 1 || report.Deferred != 10 || len(report.Rows) != 8 || report.Rows[7].Favorited {
			t.Fatalf("round %d: %+v", round, report)
		}
		for _, row := range report.Rows {
			visited[row.TMDBID] = true
		}
		now = now.Add(15 * time.Minute)
	}
	if len(visited) != 18 {
		t.Fatalf("waiting titles starved: %v", visited)
	}
}

func TestMaintainF8TitleBackoffAndEarlyWake(t *testing.T) {
	env := newFullSeasonEnv(t, "one")
	env.maintainLimit = 1
	env.addMultiTitleSite(t, "empty")
	seedAvailableWithEpisode(t, env, 61, "示例退避", 11, []int{2})
	stack := env.newStack(t, 0)
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	run := func() *pipeline.MaintainReport { return env.runRound(t, stack).Maintain }
	for attempt := 1; attempt <= 2; attempt++ {
		report := run()
		if report.NoSource != 1 || report.Reasons["no_result"] != 1 || report.Rows[0].RetryAt == nil || env.searchCount("empty") != attempt {
			t.Fatalf("no-result attempt %d: %+v", attempt, report)
		}
		until := *report.Rows[0].RetryAt
		if delay := until.Sub(now); delay < time.Duration(attempt)*time.Minute || delay > time.Duration(attempt)*66*time.Second {
			t.Fatalf("attempt %d delay: %s", attempt, delay)
		}
		if next := run(); next.Cooling != 1 || next.Others != 0 || next.Failed != 0 || env.searchCount("empty") != attempt {
			t.Fatalf("cooling title used a slot: %+v", next)
		}
		if attempt == 1 {
			now = until
		}
	}
	if err := stack.store.UpsertEpisode(context.Background(), &registry.Episode{TMDBID: 61, Season: 1, Episode: 3}); err != nil {
		t.Fatal(err)
	}
	if woke := run(); woke.NoSource != 1 || env.searchCount("empty") != 3 || !slices.Equal(woke.Rows[0].MissingEpisodes, []int{2, 3}) {
		t.Fatalf("new episode did not wake search: %+v", woke)
	}
	env.setRules(t, "routing:\n  - when: {}\n    action: download\n    prefer: [pan]\ndownload:\n  auto: true\n  kinds: [pan]\n")
	if blocked := run(); blocked.Reasons["permission"] != 1 || blocked.Rows[0].RetryAt != nil || env.searchCount("empty") != 3 {
		t.Fatalf("new routing rule not observed: %+v", blocked)
	}
	now = now.Add(24 * time.Hour)
	if held := run(); held.Others != 0 || held.Failed != 0 || env.searchCount("empty") != 3 {
		t.Fatalf("permission error retried: %+v", held)
	}
	env.setRules(t, "routing: []\n")
	if woke := run(); woke.NoSource != 1 || env.searchCount("empty") != 4 {
		t.Fatalf("rule edit did not wake search: %+v", woke)
	}
}

func withMaintenanceFault(t *testing.T, env *fullSeasonEnv, handler http.HandlerFunc) *autoStack {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	path := env.writeSources(t)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	site := fmt.Sprintf("cms:\n  - key: faulty\n    name: faulty\n    api: %s/api.php/provide/vod/\n    alive: true\n", server.URL)
	if err = os.WriteFile(path, []byte(strings.Replace(string(body), "cms:\n", site, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	stack, err := newAutoStack(&globalOptions{config: env.dir}, autoBuildOptions{
		sourcesPath: path, mediaRoot: env.mediaRoot, serveURL: testServeURL, tmdbBase: env.tmdb.server.URL, maintainLimit: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeAutoStack(stack) })
	return stack
}

func TestMaintainF8IsolateSourceAndRecover(t *testing.T) {
	env := newFullSeasonEnv(t, "one")
	var shows []fakeCMSSite
	for i := 1; i <= 5; i++ {
		shows = append(shows, fakeCMSSite{title: fmt.Sprintf("来源测试%02d", i), vodID: int64(100 + i), episodes: 2, actor: "示例演员"})
	}
	env.addMultiTitleSite(t, "healthy", shows...)
	var requests atomic.Int32
	var healthy atomic.Bool
	stack := withMaintenanceFault(t, env, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeSeasonJSON(w, map[string]any{"code": 1, "list": []any{}})
	})
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	controller := newSaveController(&globalOptions{config: env.dir}, &serveOptions{autoInterval: time.Hour})
	run := func(i int) pipeline.MaintainSource {
		t.Helper()
		show := shows[i-1]
		seedAvailableWithEpisode(t, env, int64(i), show.title, show.vodID, []int{2})
		round := env.runRound(t, stack)
		controller.recordMaintenance(round, nil)
		report := round.Maintain
		if report.Filled != 1 || report.Failed != 0 || len(report.Sources) != 1 || report.Sources[0].Source != "cms:faulty" {
			t.Fatalf("healthy result lost or source status missing: %+v", report)
		}
		if !healthy.Load() && report.Reasons["partial_upstream_failed"] != 1 {
			t.Fatalf("partial failure hidden: %+v", report)
		}
		source := report.Sources[0]
		for _, stage := range readBusinessHealth(context.Background(), env.dir, time.Now()).Stages {
			if stage.Stage != "cms" || stage.Source != "faulty" {
				continue
			}
			if source.RetryAt != nil && (stage.NextRetryAt != source.RetryAt.Unix() || stage.Reason != source.Reason || stage.ConsecutiveFailures != source.Failures) {
				t.Fatalf("CMS retry evidence lost: %+v", stage)
			}
			if source.RecoveredAt != nil && (stage.RecoveredAt == 0 || stage.NextRetryAt != 0 || stage.State != "ok") {
				t.Fatalf("CMS recovery evidence lost: %+v", stage)
			}
			return source
		}
		t.Fatal("missing CMS health")
		return source
	}
	first := run(1)
	if first.Failures != 1 || first.RetryAt == nil || first.RetryAt.Sub(now) < time.Minute || first.RetryAt.Sub(now) > 66*time.Second {
		t.Fatalf("first: %+v", first)
	}
	before := requests.Load()
	if second := run(2); second.Failures != 1 || requests.Load() != before || !second.RetryAt.Equal(*first.RetryAt) {
		t.Fatalf("source was probed in cooldown: %+v, requests %d to %d", second, before, requests.Load())
	}
	now = *first.RetryAt
	again := run(3)
	if again.Failures != 2 || again.RetryAt.Sub(now) < 2*time.Minute || again.RetryAt.Sub(now) > 132*time.Second {
		t.Fatalf("second failure: %+v", again)
	}
	healthy.Store(true)
	now = *again.RetryAt
	if recovered := run(4); recovered.Failures != 0 || recovered.RetryAt != nil || recovered.RecoveredAt == nil || !recovered.RecoveredAt.Equal(now) {
		t.Fatalf("source recovery missing: %+v", recovered)
	}
	healthy.Store(false)
	if fresh := run(5); fresh.Failures != 1 || fresh.RetryAt.Sub(now) > 66*time.Second {
		t.Fatalf("backoff did not reset: %+v", fresh)
	}
}

func TestMaintainF8RateLimitWithoutRepeatedFailures(t *testing.T) {
	env := newFullSeasonEnv(t, "one")
	var requests atomic.Int32
	stack := withMaintenanceFault(t, env, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	for i := int64(1); i <= 3; i++ {
		seedAvailableWithEpisode(t, env, i, fmt.Sprintf("限流测试%d", i), i, []int{2})
	}
	now := time.Now()
	first := env.runRound(t, stack).Maintain
	if first.Failed != 1 || len(first.Errors) != 1 || len(first.Sources) != 1 || first.Sources[0].Reason != "rate_limited" || first.Sources[0].RetryAt == nil || first.Sources[0].RetryAt.Before(now.Add(time.Hour)) || first.Rows[0].RetryAt.Before(now.Add(time.Hour)) {
		t.Fatalf("rate limit not attributed once or deadline ignored: %+v", first)
	}
	next := env.runRound(t, stack).Maintain
	if next.Failed != 0 || next.Others != 0 || next.Cooling != 3 || requests.Load() != 1 {
		t.Fatalf("cooling sites were retried: %+v requests=%d", next, requests.Load())
	}
}

func TestSearchBackoffSurvivesMetadataReview(t *testing.T) {
	env := newFullSeasonEnv(t, "one", "two")
	t.Setenv("TMDB_API_KEY", "")
	var requests atomic.Int32
	stack := withMaintenanceFault(t, env, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	seedAvailableWithEpisode(t, env, 61, "Search", 61, []int{2})
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	controller := healthController(t, env.dir)
	run := func() (*pipeline.MaintainReport, health.Stage) {
		t.Helper()
		report := env.runRound(t, stack)
		controller.recordMaintenance(report, nil)
		return report.Maintain, sharedHealthStage(t, controller, "maintenance", "degraded")
	}
	first, failed := run()
	now = now.Add(time.Hour)
	if first.Failed != 1 || failed.Reason != "maintenance_failed" || failed.ConsecutiveFailures != 1 || failed.NextRetryAt <= now.Unix() {
		t.Fatalf("expected one search failure with a long backoff: %+v", failed)
	}

	// Two unvisited seasons get the first two metadata checks.
	seedAvailableWithEpisode(t, env, 62, "Complete A", 62, nil)
	seedAvailableWithEpisode(t, env, 63, "Complete B", 63, nil)
	for _, checked := range []int{2, 1, 0} {
		if checked == 0 {
			// A new gap wakes the title, but the source is still rate limited.
			if err := stack.store.UpsertEpisode(t.Context(), &registry.Episode{TMDBID: 61, Season: 1, Episode: 3}); err != nil {
				t.Fatal(err)
			}
		}
		m, held := run()
		if m.MetadataChecked != checked || len(m.Rows) != checked || m.Failed != 0 || requests.Load() != 1 ||
			slices.ContainsFunc(m.Rows, func(row pipeline.MaintainRow) bool { return row.Reason != "access_denied" }) {
			t.Fatalf("expected %d blocked metadata checks and no new search: %+v requests=%d", checked, m, requests.Load())
		}
		if m.Reasons["rate_limited"] != 1 || held.Complete || held.RecoveredAt != 0 || held.ConsecutiveFailures != 1 ||
			held.LastAttemptAt != failed.LastAttemptAt || held.NextRetryAt != failed.NextRetryAt || held.Reason != failed.Reason {
			t.Errorf("metadata checks=%d: unresolved search lost during backoff: reasons=%v stage=%+v", checked, m.Reasons, held)
		}
	}
}

func TestMaintainF8NetworkCauses(t *testing.T) {
	for _, reason := range []string{"eof", "timeout", "access_denied"} {
		t.Run(reason, func(t *testing.T) {
			env := newFullSeasonEnv(t, "one")
			env.addMultiTitleSite(t, "healthy")
			var hits atomic.Int32
			stack := withMaintenanceFault(t, env, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch reason {
				case "eof":
					panic(http.ErrAbortHandler)
				case "timeout":
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
						t.Error("slow request was not canceled")
					}
				case "access_denied":
					w.WriteHeader(http.StatusUnauthorized)
				}
			})
			stack.finder.timeout = 250 * time.Millisecond
			seedAvailableWithEpisode(t, env, 81, "网络测试甲", 1, []int{2})
			report := env.runRound(t, stack).Maintain
			if report.Failed != 0 || report.NoSource != 0 || report.Reasons["partial_"+reason] != 1 || report.Reasons["no_result"] != 0 || len(report.Sources) != 1 || report.Sources[0].Reason != reason {
				t.Fatalf("did not distinguish partial results from an empty search: %+v", report)
			}
			if (report.Sources[0].RetryAt == nil) != (reason == "access_denied") {
				t.Fatalf("wrong source retry policy: %+v", report.Sources)
			}
			seedAvailableWithEpisode(t, env, 82, "网络测试乙", 2, []int{2})
			before := hits.Load()
			next := env.runRound(t, stack).Maintain
			if next.Others != 1 || next.Cooling != 1 || hits.Load() != before || env.searchCount("healthy") != 2 {
				t.Fatalf("unhealthy site was retried or healthy site was skipped: %+v", next)
			}
		})
	}
}

func TestMaintainF8MetadataHasItsOwnBudgetAndRetry(t *testing.T) {
	env := newFullSeasonEnv(t)
	env.maintainLimit = 1
	env.addMultiTitleSite(t, "empty")
	seedAvailableWithEpisode(t, env, 21, "元数据缺失", 21, nil)
	seedAvailableWithEpisode(t, env, 22, "已登记缺集", 22, []int{2})
	stack := env.newStack(t, 0)
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	first := env.runRound(t, stack).Maintain
	if first.Others != 1 || first.MetadataChecked != 1 || first.Reasons["metadata_missing"] != 1 || first.Reasons["no_result"] != 1 || first.Failed != 1 || env.searchCount("empty") != 1 {
		t.Fatalf("metadata displaced a known gap or lost its own failure: %+v", first)
	}
	if again := env.runRound(t, stack).Maintain; again.MetadataChecked != 0 || again.Failed != 0 || again.Cooling != 2 {
		t.Fatalf("repeated alert or metadata request: %+v", again)
	}
	now = now.Add(2 * time.Minute)
	env.tmdb.setNames("one")
	if again := env.runRound(t, stack).Maintain; again.MetadataChecked != 1 || again.AlreadyComplete != 1 {
		t.Fatalf("metadata did not resume: %+v", again)
	}
	if again := env.runRound(t, stack).Maintain; again.MetadataChecked != 0 {
		t.Fatalf("healthy metadata probed again too soon: %+v", again)
	}
}

func TestMaintainF8PartialVerification(t *testing.T) {
	env := newFullSeasonEnv(t, "one", "two", "three")
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{key: "demo", vodID: 1202, title: "部分验片", episodes: 3, actor: "示例甲"})
	dir, _ := seedAvailableWithEpisode(t, env, 903, site.title, site.vodID, []int{2, 3})
	env.badPlaylists["/cdn/demo/1202/e3.m3u8"] = struct{}{}
	stack := env.newStack(t, 0)
	report := env.runRound(t, stack).Maintain
	if report.Filled != 1 || len(report.Rows) != 1 || report.Reasons["verification"] != 1 {
		t.Fatalf("lost a partial verification failure: %+v", report)
	}
	if row := report.Rows[0]; row.Stage != "verify" || row.StillMissing != 1 || row.Next == "" || row.RetryAt == nil || !slices.Equal(row.FilledEpisodes, []int{2}) || !slices.Equal(row.Unverified, []int{3}) {
		t.Fatalf("incorrect partial verification: %+v", row)
	}
	if _, err := os.Stat(filepath.Join(dir, strmFileName(site.title, 1, 3))); !os.IsNotExist(err) {
		t.Fatalf("unverified episode was published: %v", err)
	}
	if next := env.runRound(t, stack).Maintain; next.Cooling != 1 || next.Others != 0 {
		t.Fatalf("retried the rejected episode too early: %+v", next)
	}
}

func TestMaintainT16OldestTitleThenOldestSeason(t *testing.T) {
	env := newFullSeasonEnv(t, "one")
	env.maintainLimit = 1
	env.addMultiTitleSite(t, "empty")
	for i := int64(1); i <= 3; i++ {
		seedAvailableWithEpisode(t, env, i, fmt.Sprintf("多季轮换%d", i), i, []int{2})
	}
	stack := env.newStack(t, 0)
	for season := 2; season <= 5; season++ {
		if err := stack.store.UpsertEpisode(context.Background(), &registry.Episode{TMDBID: 1, Season: season, Episode: 1}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	visited := map[int]bool{}
	for cycle := 0; cycle < 5; cycle++ {
		titles := map[int64]bool{}
		for i := 0; i < 3; i++ {
			report := env.runRound(t, stack).Maintain
			if report.Others != 1 || report.Deferred != 2 {
				t.Fatalf("one slot per title: %+v", report)
			}
			row := report.Rows[0]
			titles[row.TMDBID] = true
			if row.TMDBID == 1 {
				visited[row.Season] = true
			}
			// All titles are eligible each round, even after the fifth miss.
			now = now.Add(time.Hour)
		}
		if len(titles) != 3 {
			t.Fatalf("cycle %d: other titles displaced by seasons: %v", cycle, titles)
		}
	}
	if len(visited) != 5 {
		t.Fatalf("seasons starved: %v", visited)
	}
}

func TestMaintainF8NewMetadataWakesLongSearchBackoff(t *testing.T) {
	env := newFullSeasonEnv(t, "one", "two")
	env.maintainLimit = 1
	env.addMultiTitleSite(t, "empty")
	seedAvailableWithEpisode(t, env, 71, "长期缺集", 71, []int{2})
	stack := env.newStack(t, 0)
	start := time.Now()
	now := start
	stack.maintenance.now = func() time.Time { return now }
	for i := 0; i < 6; i++ {
		report := env.runRound(t, stack).Maintain
		if report.Others != 1 || report.NoSource != 1 || report.Rows[0].RetryAt == nil {
			t.Fatalf("attempt %d: %+v", i, report)
		}
		now = *report.Rows[0].RetryAt
	}
	if !now.After(start.Add(time.Hour)) {
		t.Fatalf("expected a long backoff: %s", now.Sub(start))
	}
	now = start.Add(time.Hour)
	env.tmdb.setNames("one", "two", "three")
	report := env.runRound(t, stack).Maintain
	if report.MetadataChecked != 1 || report.Others != 1 || report.Cooling != 0 || !slices.Equal(report.Rows[0].MissingEpisodes, []int{2, 3}) {
		t.Fatalf("old gap hid a new upstream episode: %+v", report)
	}
}

func TestMaintainT16MissingMediaKeepsItsRegistration(t *testing.T) {
	ctx := context.Background()
	env := newFullSeasonEnv(t, "one", "two")
	env.maintainLimit = 1
	site := env.addSite(t, fakeCMSSite{key: "demo", vodID: 1203, title: "正片待修", episodes: 2, actor: "示例甲"})
	_, oldFile := seedAvailableWithEpisode(t, env, 904, site.title, site.vodID, []int{2})
	if err := os.Remove(oldFile); err != nil {
		t.Fatal(err)
	}
	backfillSQL(t, env, "UPDATE artifact SET kind='mp4',path=replace(path,'.strm','.mp4') WHERE tmdb_id=904")
	stack := env.newStack(t, 0)
	report := env.runRound(t, stack).Maintain
	if report.Filled != 1 || report.NeedsRepair != 1 || !slices.Equal(report.Rows[0].RepairEpisodes, []int{1}) || !slices.Equal(report.Rows[0].FilledEpisodes, []int{2}) {
		t.Fatalf("missing MP4 blocked a new episode: %+v", report)
	}
	artifacts, err := stack.aux.ListArtifactsByTitle(ctx, 904)
	if err != nil || len(artifacts) != 2 {
		t.Fatal(err, artifacts)
	}
	for _, row := range artifacts {
		if *row.Episode == 1 && (*row.Kind != "mp4" || *row.Path != strings.TrimSuffix(oldFile, ".strm")+".mp4") {
			t.Fatalf("missing MP4 registration changed: %+v", row)
		}
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("unauthorized stream replacement: %v", err)
	}
}

func TestMaintainF8SourceRecoveryWakesWaitingTitle(t *testing.T) {
	env := newFullSeasonEnv(t, "one")
	var outage atomic.Bool
	stack := withMaintenanceFault(t, env, func(w http.ResponseWriter, r *http.Request) {
		if outage.Load() {
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeSeasonJSON(w, map[string]any{"code": 1, "list": []any{}})
	})
	now := time.Now()
	stack.maintenance.now = func() time.Time { return now }
	run := func() *pipeline.MaintainReport { return env.runRound(t, stack).Maintain }
	seedAvailableWithEpisode(t, env, 91, "恢复前", 91, []int{2})
	now = *run().Rows[0].RetryAt
	original := *run().Rows[0].RetryAt
	seedAvailableWithEpisode(t, env, 92, "故障时", 92, []int{2})
	outage.Store(true)
	failed := run()
	if len(failed.Sources) != 1 || failed.Sources[0].RetryAt == nil {
		t.Fatalf("missing source failure: %+v", failed)
	}
	outage.Store(false)
	seedAvailableWithEpisode(t, env, 93, "恢复探测", 93, []int{2})
	now = *failed.Sources[0].RetryAt
	if recovered := run(); len(recovered.Sources) != 1 || recovered.Sources[0].RecoveredAt == nil || !now.Before(original) {
		t.Fatalf("did not observe recovery before original retry: %+v", recovered)
	}
	again := run()
	if len(again.Sources) != 0 || !slices.ContainsFunc(again.Rows, func(r pipeline.MaintainRow) bool { return r.TMDBID == 91 && r.Action == maintainActionNoSource }) {
		t.Fatalf("recovery event repeated or waiting title not woken: %+v", again)
	}
}

func TestMaintainF8MediaRootFailureBeforeWrite(t *testing.T) {
	env := newFullSeasonEnv(t, "one", "two")
	env.maintainLimit = 1
	site := env.addSite(t, fakeCMSSite{key: "demo", vodID: 1204, title: "目录不可用", episodes: 2, actor: "示例甲"})
	seedAvailableWithEpisode(t, env, 905, site.title, site.vodID, []int{2})
	stack := env.newStack(t, 0)
	root := filepath.Join(t.TempDir(), "unmounted")
	if err := os.WriteFile(root, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	stack.materializer.mediaRoot = root
	report := env.runRound(t, stack).Maintain
	if report.Failed != 1 || report.Filled != 0 || report.Reasons["media_root"] != 1 || strings.Contains(report.Rows[0].Detail, "write failed") {
		t.Fatalf("invalid media root blamed on a write or registration: %+v", report)
	}
	if content, err := os.ReadFile(root); err != nil || string(content) != "occupied" {
		t.Fatalf("media root changed: %v", err)
	}
}

func TestMaintainWaitsForSourcePermission(t *testing.T) {
	env := newFullSeasonEnv(t, "one")
	var calls atomic.Int32
	stack := withMaintenanceFault(t, env, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	})
	seedAvailableWithEpisode(t, env, 1, "授权甲", 1, []int{2})
	report := env.runRound(t, stack)
	controller := newSaveController(&globalOptions{config: env.dir}, &serveOptions{autoInterval: time.Minute})
	controller.recordMaintenance(report, nil)
	stages := readBusinessHealth(context.Background(), env.dir, time.Now()).Stages
	if !slices.ContainsFunc(stages, func(s health.Stage) bool {
		return s.Stage == "cms" && s.Source == "faulty" && s.State == "unauthorized" && !s.Retryable && s.NextRetryAt == 0
	}) {
		t.Fatalf("permission failure looks retryable: %+v", stages)
	}
	first := report.Maintain
	if first.Failed != 1 || len(first.Rows) != 1 || first.Rows[0].RetryAt != nil ||
		len(first.Sources) != 1 || first.Sources[0].Reason != "access_denied" {
		t.Fatalf("expected permission failure without timed retry: %+v", first)
	}
	seedAvailableWithEpisode(t, env, 2, "授权乙", 2, []int{2})
	next := env.runRound(t, stack).Maintain
	if next.Failed != 0 || next.Others != 0 || next.Cooling != 2 || calls.Load() != 1 {
		t.Fatalf("repeated unauthorized source: %+v calls=%d", next, calls.Load())
	}
}
