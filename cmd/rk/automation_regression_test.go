package main

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestInitialSetupBlocksExplicitTimer(t *testing.T) {
	clearFNTvEnv(t)
	c := newSaveController(&globalOptions{config: t.TempDir()}, &serveOptions{autoInterval: time.Minute, downloadInterval: time.Minute, downloadExplicit: true})
	cycle := c.build(context.Background())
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
	cycle := c.build(context.Background())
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
	f.favorites.Store("")
	before := f.favoriteRevision(t)
	auto()
	if len(f.jobs(t)) != 0 || f.favoriteRevision(t) <= before {
		t.Fatal("expected a fresh sync failure and no new job")
	}
	f.feed(v3OldFavorite, v3Favorite)
	before = f.favoriteRevision(t)
	auto("--dry-run")
	if len(f.jobs(t)) != 0 || f.favoriteRevision(t) != before {
		t.Fatal("dry run refreshed favorites or authorized a new job")
	}
	for range 2 {
		before = f.favoriteRevision(t)
		out := auto()
		jobs := f.jobs(t)
		if f.favoriteRevision(t) <= before || len(jobs) != 1 || jobs[2].ID <= 0 || strings.Contains(out, "favorite_sync_required") {
			t.Fatalf("expected exactly one job after live sync, got %d", len(jobs))
		}
	}
}

func TestLibrarySyncPartialHealthAndRecovery(t *testing.T) {
	for _, feed := range []string{"favorite", "play"} {
		t.Run(feed, func(t *testing.T) {
			env := newRoundSyncEnv(t, "")
			setTestAuthX(t)
			t.Setenv("FNTV_TOKEN", "tok-048")
			seedRoundSyncTitle(t, env.dir, 3101, registry.StateAvailable, "示例剧集2")
			seedRoundSyncTitle(t, env.dir, 900001, registry.StateAvailable, "示例长片")
			c := newSaveController(&globalOptions{config: env.dir}, &serveOptions{autoInterval: time.Hour})
			cycle := c.build(context.Background())
			defer cycle.stack.Close()
			app, err := newSetupApplication(c)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			observe := func(failed string, empty bool, wantCount, failures int) {
				t.Helper()
				env.feiniu.mu.Lock()
				env.feiniu.failedFeed, env.feiniu.emptyFeeds = failed, empty
				env.feiniu.mu.Unlock()
				count, reason := cycle.sync(ctx)
				if count != wantCount {
					t.Fatalf("wrote %d records, want %d", count, wantCount)
				}
				cycle.health.finish("sync", stageStatus{Interval: time.Hour, Reason: reason, Count: count, Next: time.Now().Add(time.Hour).Unix()})
				agent, err := app.AgentStatus(ctx)
				if err != nil || agent.BusinessHealth == nil {
					t.Fatal("agent status", err)
				}
				for _, report := range []health.Report{cliHealth(t, env.dir), adminStatus(t, app).BusinessHealth, *agent.BusinessHealth} {
					if len(report.Stages) != 1 || report.Stages[0].Stage != "sync" {
						t.Fatal(report.Stages)
					}
					row := report.Stages[0]
					if failures > 0 {
						if row.State != "incomplete" || row.Reason != "sync_incomplete" || row.Complete || row.ConsecutiveFailures != failures || row.NextRetryAt == 0 {
							t.Fatalf("partial feed lost: %+v", row)
						}
					} else if !row.Complete || row.State != "ok" || row.RecoveredAt == 0 || row.ConsecutiveFailures != 0 {
						t.Fatalf("recovery lost: %+v", row)
					}
				}
			}
			failed := "/v/api/v1/" + feed + "/list"
			observe(failed, true, 0, 1)
			observe(failed, false, 1, 2)
			id := int64(900001)
			if feed == "favorite" {
				id = 3101
			}
			state, ok, err := cycle.stack.aux.GetUserState(ctx, id)
			if err != nil || !ok || (id == 3101 && (state.WatchedTo == nil || *state.WatchedTo != 1)) || (id == 900001 && (state.Favorited == nil || !*state.Favorited)) {
				t.Fatal("lost successful records", err)
			}
			observe("", false, 2, 0)
		})
	}
}

func TestSaveControllerRecoversAfterBusyEnrollment(t *testing.T) {
	t.Run("resume", func(t *testing.T) { testBusyEnrollment(t, false) })
	t.Run("revoke", func(t *testing.T) { testBusyEnrollment(t, true) })
}

func testBusyEnrollment(t *testing.T, revoke bool) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/v/api/v1/favorite/list":
			io.WriteString(w, `{"code":0,"data":{"server_id":"screen","subject_id":"viewer","total":0,"list":[]}}`)
		case "/v/api/v1/mediadb/sum":
			io.WriteString(w, `{"code":0,"data":{"favorite":0}}`)
		case "/v/api/v1/play/list":
			io.WriteString(w, `{"code":0,"data":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := fixtureSetup(t)
	applySetup(t, a, changeSetup(t, a, "enable", setup.Draft{
		Library:  &setup.Library{Base: srv.URL, Sync: true, Token: "viewer-session", Salt: "test-salt", Key: setup.Key{APIKey: "test-key"}},
		Saving:   &setup.Saving{Follow: true, Preferred: "2160p", Minimum: "1080p", Seasons: []int{1}, Kinds: []string{"bt"}},
		Schedule: &setup.Schedule{Enabled: true, SyncSeconds: 3600},
	}))
	path := filepath.Join(a.dir, "registry.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before, err := st.FavoriteStatus(ctx)
	if err != nil || before.Generation == 0 {
		t.Fatal("enrollment missing", err)
	}
	initial := requests.Load()

	writer, err := sql.Open("sqlite", path+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	tx, err := writer.Begin()
	if err != nil {
		t.Fatal(err)
	}
	change := changeSetup(t, a, "revoke", setup.Draft{Library: &setup.Library{Key: setup.Key{Revoke: true}}})
	done := a.saves.start(ctx)
	defer func() {
		cancel()
		_ = tx.Rollback()
		<-done
	}()
	waitForRoundSync(t, "held enrollment", 10*time.Second, func() bool {
		return a.saves.snapshot().Sync.Reason != ""
	})
	if s := a.saves.snapshot().Sync; s.Reason != "registry_busy" || s.Next == 0 || s.Interval != time.Hour || requests.Load() != initial {
		t.Fatalf("missing backoff or unverified enrollment used: %+v", s)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if revoke {
		applied := applySetup(t, a, change)
		waitForRoundSync(t, "new configuration", 5*time.Second, func() bool {
			return a.saves.runningRevision() == applied.Revision
		})
		a.saves.checkNow()
		state, err := st.FavoriteStatus(ctx)
		if err != nil || state.Generation != 0 || a.saves.snapshot().Sync.Interval != 0 || requests.Load() != initial {
			t.Fatal("old enrollment resumed after revocation", err)
		}
		return
	}
	waitForRoundSync(t, "automatic retry after the writer released the registry", 6*time.Second, func() bool {
		after, err := st.FavoriteStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return after.Generation == before.Generation && after.Completed > before.Completed
	})
	if s := a.saves.snapshot().Sync; s.Interval != time.Hour || requests.Load() <= initial {
		t.Fatalf("sync did not recover the configured interval: %+v", s)
	}
}
