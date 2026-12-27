package main

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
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

func TestV3AcceptanceEndCompletedTorrent(t *testing.T) {
	rel := v3Torrent("1080p", 1, 2, 3)
	f := newV3Run(t, false, rel)
	f.rules(t, v3Rules("bt", "1080p"))
	f.open(t, "a")
	f.follow(t, 2)
	f.plan(t, 2)
	running := f.until(t, map[int]registry.JobState{2: registry.JobDownloading})[2]
	a, _ := f.attempt(t, running)
	resolve := func(version int64, outcome string) error {
		return f.downloadCLI(t, "resolve", "--attempt", fmt.Sprint(a.ID), "--if-version", fmt.Sprint(version), "--outcome", outcome)
	}
	if resolve(running.Version, "ended") == nil {
		t.Fatal("released a running torrent")
	}
	f.a.finish(t, rel, 1)
	j := f.until(t, map[int]registry.JobState{2: registry.JobCompleted})[2]
	before, ledger := f.attempt(t, j)
	f.a.mu.Lock()
	f.a.transfers[rel.hash].state = ""
	f.a.mu.Unlock()
	if resolve(running.Version, "ended") == nil || resolve(j.Version, "not_sent") == nil ||
		!errors.Is(f.stack.store.CheckTorrentInstance(f.ctx, "b", rel.hash), store.ErrExists) {
		t.Fatal("completed file or missing torrent was treated as permission to switch devices")
	}
	if err := resolve(j.Version, "ended"); err != nil {
		t.Fatal(err)
	}
	if resolve(j.Version, "ended") == nil {
		t.Fatal("released the same receipt twice")
	}
	if _, err := f.stack.store.ConfirmDownloadSubmission(f.ctx, a.ID, registry.TorrentOwnershipManaged, a.ExternalState, a.SavePath, a.Category, time.Now().Unix()); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("late confirmation for completed torrent: %v", err)
	}
	f.open(t, "b")
	f.sync(t)
	f.episode(t, 3, strPtr("20240101"))
	f.plan(t, 3)
	jobs := f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobDownloading})
	f.b.checkStart(t, rel, 2)
	after, got := f.attempt(t, jobs[2])
	if derefString(after.FailureClass) != "operator_ended" || after.SubmissionState != registry.SubmissionConfirmed {
		t.Fatal("missing operator decision or original receipt")
	}
	before.FailureClass, before.UpdatedAt = after.FailureClass, after.UpdatedAt
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(ledger, got) || !reflect.DeepEqual(j, jobs[2]) {
		t.Fatal("ending a torrent changed a completed job, receipt or registration")
	}
	if f.a.counts()["torrents/add"] != 1 || f.b.counts()["torrents/add"] != 1 {
		t.Fatal("unexpected external submissions")
	}
	f.library(t, map[string]string{"Harbor Lights S02E02.1080p.mp4": rel.contents[1]}, 1)
	check, err := store.InspectUpgrade(f.ctx, filepath.Join(f.dir, "registry.db"), f.media)
	if err != nil || check.SharedHashes != 0 {
		t.Fatalf("released hash counted as conflicting by preflight: %d, %v", check.SharedHashes, err)
	}
}

func TestV3AcceptanceEndTorrentNeedsIdlePack(t *testing.T) {
	rel := v3Torrent("1080p", 2, 3)
	f := newV3Run(t, false, rel)
	f.open(t, "a")
	f.follow(t, 2, 3)
	f.plan(t, 2, 3)
	first := f.until(t, map[int]registry.JobState{2: registry.JobDownloading, 3: registry.JobDownloading})[2]
	f.a.finish(t, rel, 0, 1)
	for range 8 {
		var err error
		first, _, err = f.stack.downloadRunner.(*download.Runner).AdvanceJob(f.ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		if first.State == registry.JobCompleted {
			break
		}
	}
	if first.State != registry.JobCompleted {
		t.Fatal(first.State)
	}
	a, _ := f.attempt(t, first)
	end := func(j registry.DownloadJob, a registry.DownloadAttempt) error {
		return f.stack.store.ResolveSubmission(f.ctx, a.ID, j.Version, "ended")
	}
	if err := end(first, a); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("release while sibling still in progress: %v", err)
	}
	jobs := f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted})
	if err := end(first, a); err != nil {
		t.Fatal(err)
	}
	if err := f.stack.store.CheckTorrentInstance(f.ctx, "b", rel.hash); !errors.Is(err, store.ErrExists) {
		t.Fatal("one decision released another episode")
	}
	other, _ := f.attempt(t, jobs[3])
	if err := end(jobs[3], other); err != nil {
		t.Fatal(err)
	}
	if err := f.stack.store.CheckTorrentInstance(f.ctx, "b", rel.hash); err != nil {
		t.Fatal(err)
	}
}

func TestV3AcceptanceUnavailableDefault(t *testing.T) {
	rel := v3Torrent("1080p", 2)
	f := newV3Run(t, false, rel)
	f.rules(t, v3Rules("bt", "1080p"))
	devices, rest, _ := strings.Cut(f.sources, "drives:\n")
	_, indexes, _ := strings.Cut(rest, "indexers:\n")
	f.sources = devices + "indexers:\n" + indexes
	f.open(t, "a")
	f.follow(t, 2)
	f.plan(t, 2)
	f.until(t, map[int]registry.JobState{2: registry.JobDownloading})
	f.a.finish(t, rel, 0)

	t.Setenv("WIRING_B_PASS", "")
	first, second, _ := strings.Cut(f.sources, "  - {id: b,")
	f.sources = first + "  - {id: b," + strings.Replace(second, "WIRING_QB_PASS", "WIRING_B_PASS", 1)
	f.open(t, "b")
	ctrl := newSaveController(&globalOptions{config: f.dir}, &serveOptions{autoMediaRoot: f.media, autoInterval: time.Hour, downloadInterval: time.Minute})
	cycle := ctrl.build(f.ctx)
	defer cycle.stack.Close()
	if cycle.ops == nil || cycle.status.Download.Interval == 0 || cycle.status.Plan.Reason != "downloader_required" {
		t.Fatalf("old device unavailable or new orders enabled: %+v", cycle.status)
	}
	app, err := newSetupApplication(ctrl)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := rules.ReadSnapshot(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	_, preview, err := app.prepare(snapshot, setup.Draft{Schedule: &setup.Schedule{Enabled: true, TimeZone: "UTC"}})
	if err != nil || preview.Plan != cycle.status.Plan || preview.Download != cycle.status.Download {
		t.Fatalf("preview and running scheduler disagree: %+v, %v", preview, err)
	}
	f.sync(t)
	f.episode(t, 3, strPtr("20240101"))
	report := f.plan(t)
	if !slices.ContainsFunc(report.Skipped, func(skip download.PlanSkip) bool {
		return skip.Episode == 3 && skip.Reason == "downloader_required"
	}) {
		t.Fatalf("new BT work not blocked: %v", report.Skipped)
	}
	f.until(t, map[int]registry.JobState{2: registry.JobCompleted})
	f.library(t, map[string]string{"Harbor Lights S02E02.1080p.mp4": rel.contents[0]}, 1)
	if f.a.counts()["torrents/add"] != 1 || len(f.b.counts()) != 0 {
		t.Fatal("missing credentials redirected a task or contacted the wrong downloader")
	}
	t.Setenv("WIRING_B_PASS", wiringQBPass)
	f.open(t, "b")
	f.sync(t)
	if job := f.plan(t, 3).Created[0]; download.BoundBTInstanceID(job) != "b" {
		t.Fatal("new tasks did not return to the configured default")
	}
}

func TestV3AcceptanceEndRejectedTorrentAfterFallback(t *testing.T) {
	rel := v3TorrentWithVideo("2160p", "S02E02 720p\n", 1, 2, 3)
	f := newV3Run(t, false, rel)
	f.follow(t, 2)
	good := f.deliver(t, "quark", 2, "1080p", "1080p")
	f.plan(t, 2)
	running := f.until(t, map[int]registry.JobState{2: registry.JobDownloading})[2]
	old, _ := f.attempt(t, running)
	f.a.finish(t, rel, 1)
	done := f.until(t, map[int]registry.JobState{2: registry.JobCompleted})[2]
	attempts, err := f.stack.store.ListAttempts(f.ctx, done.ID)
	if err != nil || len(attempts) != 2 || attempts[1].ID != old.ID {
		t.Fatalf("missing earlier attempt: %v", err)
	}
	current := attempts[0]
	rejected, err := f.stack.store.ListAttemptEpisodes(f.ctx, old.ID)
	if err != nil || len(rejected) != 1 || rejected[0].State != registry.AttemptEpisodeRejected ||
		current.DownloaderKind != "pan" || done.AttemptNo != old.Generation+1 {
		t.Fatalf("expected a rejected BT file followed by a drive handoff: %v", err)
	}
	resolve := func(id, version int64, outcome string) error {
		return f.downloadCLI(t, "resolve", "--attempt", fmt.Sprint(id), "--if-version", fmt.Sprint(version), "--outcome", outcome)
	}
	f.a.mu.Lock()
	f.a.transfers[rel.hash].state = ""
	f.a.mu.Unlock()
	if resolve(old.ID, running.Version, "ended") == nil || resolve(old.ID, done.Version, "not_sent") == nil ||
		resolve(current.ID, done.Version, "ended") == nil ||
		!errors.Is(f.stack.store.CheckTorrentInstance(f.ctx, "b", rel.hash), store.ErrExists) {
		t.Fatal("wrong version, outcome or channel released a receipt")
	}
	if err := resolve(old.ID, done.Version, "ended"); err != nil {
		t.Fatal(err)
	}
	ended, err := f.stack.store.GetAttempt(f.ctx, old.ID)
	if err != nil || ended.SubmissionState != registry.SubmissionConfirmed || derefString(ended.FailureClass) != "operator_ended" {
		t.Fatalf("missing original receipt or operator decision: %v", err)
	}
	ledger, err := f.stack.store.ListAttemptEpisodes(f.ctx, old.ID)
	if err != nil || !reflect.DeepEqual(ledger, rejected) {
		t.Fatalf("rejection evidence changed: %v", err)
	}
	f.rules(t, v3Rules("bt", "1080p"))
	f.open(t, "b")
	f.sync(t)
	f.episode(t, 3, strPtr("20240101"))
	f.plan(t, 3)
	jobs := f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobDownloading})
	f.b.checkStart(t, rel, 2)
	after, err := f.stack.store.GetAttempt(f.ctx, current.ID)
	if err != nil || !reflect.DeepEqual(current, after) || !reflect.DeepEqual(done, jobs[2]) {
		t.Fatal("ending the rejected attempt modified the replacement")
	}
	f.library(t, map[string]string{"Harbor Lights S02E02.1080p.mp4": good}, 1)
}
