package main

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestV3AcceptanceResolveFollow(t *testing.T) {
	release := v3Torrent("1080p", 2)
	f := newV3Run(t, false, release)
	f.sources += "automation: {enabled: true}\n"
	f.rules(t, strings.Replace(v3Rules("bt, pan", "1080p"), "  auto: true", "  auto: true\n  max_attempts: 1", 1))
	f.open(t, "a")
	f.follow(t, 2)
	f.plan(t, 2)
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER stop_send BEFORE UPDATE OF submission_state ON download_attempt
WHEN NEW.submission_state='submitted' BEGIN SELECT RAISE(ABORT,'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if f.jobs(t)[2].State == registry.JobQueued {
			break
		}
		if _, err := f.stack.downloadRunner.RunDue(f.ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	j := f.jobs(t)[2]
	if j.State != registry.JobQueued {
		t.Fatal(j.State)
	}
	if _, err := db.Exec("DROP TRIGGER stop_send"); err != nil {
		t.Fatal(err)
	}
	a, _ := f.attempt(t, j)
	if _, err := f.stack.store.MarkAttemptSubmitted(f.ctx, a.ID, "local-marker"); err != nil {
		t.Fatal(err)
	}
	f.open(t, "b")
	f.sync(t)
	after := f.until(t, map[int]registry.JobState{2: registry.JobFailed})[2]
	if f.a.counts()["torrents/add"] > 0 || f.b.counts()["torrents/add"] > 0 {
		t.Fatal("external calls before approval")
	}
	before := f.favoriteRevision(t)
	retry := func() error { return f.downloadCLI(t, "retry", "--job-id", fmt.Sprint(j.ID)) }
	if err := retry(); err == nil {
		t.Fatal("retry allowed before resolution")
	}
	if err := f.downloadCLI(t, "resolve", "--attempt", fmt.Sprint(a.ID), "--if-version", fmt.Sprint(after.Version), "--outcome", "not_sent"); err != nil {
		t.Fatal(err)
	}
	if f.favoriteRevision(t) != before {
		t.Fatal("unresolved retry or receipt resolution read favorites")
	}
	f.favorites.Store("")
	if err := retry(); err == nil || f.jobs(t)[2].Version != after.Version {
		t.Fatal("retry without a trusted sync changed the job")
	}
	f.feed(v3OldFavorite, v3Favorite)
	if err := retry(); err != nil {
		t.Fatal("resolved retry rejected", err)
	}
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	downloading := f.until(t, map[int]registry.JobState{2: registry.JobDownloading})[2]
	if downloading.ID != j.ID || downloading.AttemptNo != 2 || f.a.counts()["torrents/add"] != 1 || f.b.counts()["torrents/add"] != 0 {
		t.Fatal("retry changed ownership or resubmitted")
	}
}

func (f *v3Run) downloadCLI(t *testing.T, args ...string) error {
	t.Helper()
	out, diag, err := runRK(t, append([]string{"--config", f.dir, "--json", "download"}, args...)...)
	if strings.Contains(out+diag, v3Token) || containsSecret(out+diag) {
		t.Fatal("private CLI output")
	}
	return err
}

func (f *v3Run) favoriteRevision(t *testing.T) int64 {
	t.Helper()
	state, err := f.stack.store.FavoriteStatus(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return state.Revision
}

func TestV3AcceptanceDownloadFollow(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"run", []string{"run", "--once"}},
		{"reconcile", []string{"reconcile"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newV3Run(t, false, v3Torrent("1080p", 2))
			f.open(t, "a")
			f.follow(t, 2)
			run := func() {
				t.Helper()
				if err := f.downloadCLI(t, tc.args...); err != nil {
					t.Fatal(err)
				}
			}
			before := f.favoriteRevision(t)
			run()
			f.plan(t, 2)
			if err := f.downloadCLI(t, "list"); err != nil {
				t.Fatal(err)
			}
			if f.favoriteRevision(t) != before {
				t.Fatal("empty queue or list refreshed favorites")
			}
			f.favorites.Store("")
			run()
			if f.favoriteRevision(t) <= before || f.a.counts()["torrents/add"] != 0 {
				t.Fatal("outage not detected or dispatched a job")
			}
			f.feed(v3Favorite, v3OldFavorite)
			for range 8 {
				run()
				if f.jobs(t)[2].State == registry.JobDownloading {
					break
				}
			}
			if f.jobs(t)[2].State != registry.JobDownloading || f.a.counts()["torrents/add"] != 1 {
				t.Fatal("job did not resume exactly once", f.jobs(t)[2].State)
			}
		})
	}
}

func TestV3AcceptanceDownloadFollowRevoked(t *testing.T) {
	f := newV3Run(t, false, v3Torrent("1080p", 2), v3Torrent("1080p", 3))
	f.open(t, "a")
	f.follow(t, 2)
	j := f.plan(t, 2).Created[0]
	f.episode(t, 3, strPtr("20240101"))
	_, err := f.stack.downloadRunner.(*download.Runner).PlanEpisodes(f.ctx, time.Now(), download.ManualRequest{
		TMDBID: v3Title, Season: 2, Episodes: []int{3}, Source: "bt",
	})
	if err != nil || f.jobs(t)[3].Authorization != registry.JobAuthorizationManual {
		t.Fatal("manual plan", err)
	}
	f.favorites.Store("")
	for range 8 {
		if err := f.downloadCLI(t, "run", "--once", "--limit", "2"); err != nil {
			t.Fatal(err)
		}
		if f.jobs(t)[3].State == registry.JobDownloading {
			break
		}
	}
	if f.jobs(t)[3].State != registry.JobDownloading || f.jobs(t)[2].State != registry.JobWaiting || f.a.counts()["torrents/add"] != 1 {
		t.Fatal("manual and follow jobs were not isolated", f.jobs(t)[2].State, f.jobs(t)[3].State)
	}
	f.feed(v3OldFavorite)
	if err := f.downloadCLI(t, "reconcile"); err != nil {
		t.Fatal(err)
	}
	before := f.favoriteRevision(t)
	if f.jobs(t)[2].State != registry.JobFailed {
		t.Fatal("removed favorite still pending", f.jobs(t)[2].State)
	}
	if err := f.downloadCLI(t, "retry", "--job-id", fmt.Sprint(j.ID)); err == nil {
		t.Fatal("revoked retry accepted")
	}
	if err := f.downloadCLI(t, "run", "--once"); err != nil {
		t.Fatal(err)
	}
	if f.favoriteRevision(t) != before || f.a.counts()["torrents/add"] != 1 {
		t.Fatal("manual work or a revoked retry queried favorites or submitted again")
	}
}

func TestV3AcceptanceManualFirstDuringSyncOutage(t *testing.T) {
	release := v3Torrent("1080p", 1, 2, 3)
	f := newV3Run(t, false, release)
	rules := strings.Replace(v3Rules("bt", "1080p"), "prefer: [bt, pan]", "prefer: [bt]", 1)
	f.rules(t, strings.Replace(rules, "poll_interval: 1ns", "poll_interval: 30s", 1))
	f.open(t, "a")
	f.episode(t, 3, strPtr("20240101"))
	_, err := f.stack.downloadRunner.(*download.Runner).PlanEpisodes(f.ctx, time.Now(), download.ManualRequest{
		TMDBID: v3Title, Season: 2, Episodes: []int{3}, Source: "bt",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.downloadCLI(t, "run", "--once"); err != nil {
		t.Fatal(err)
	}
	f.follow(t, 2)
	f.plan(t, 2)
	before := f.jobs(t)
	if before[3].State != registry.JobSearching || before[2].Route != before[3].Route {
		t.Fatal("expected a manual search with a matching follow peer")
	}
	f.favorites.Store("")
	for range 10 {
		if err = f.downloadCLI(t, "run", "--once"); err != nil {
			t.Fatal(err)
		}
		if f.jobs(t)[3].State == registry.JobDownloading {
			break
		}
	}
	after := f.jobs(t)
	if after[3].State != registry.JobDownloading || f.a.counts()["torrents/add"] != 1 {
		t.Fatalf("manual=%s follow=%s", after[3].State, after[2].State)
	}
	if attempts, err := f.stack.store.ListAttempts(f.ctx, after[2].ID); err != nil || len(attempts) != 0 {
		t.Fatal("untrusted follow episode joined the search", err)
	}
	f.a.checkStart(t, release, 2)
}
