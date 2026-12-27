package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func estimateFixture(t *testing.T, onConfirm func(*store.Store)) (*setupApplication, *store.Store, *wiringEnv, *atomic.Int32) {
	t.Helper()
	a, st, env := agentFixture(t)
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reads.Add(1) > 1 && onConfirm != nil {
			onConfirm(st)
		}
		if r.URL.Path != "/v/api/v1/favorite/list" {
			t.Error("unexpected library endpoint")
		}
		io.WriteString(w, `{"code":0,"data":{"server_id":"screen","subject_id":"viewer","total":2,"list":[{"guid":"old","type":"TV","tmdb_id":52},{"guid":"unmatched","type":"TV"}]}}`)
	}))
	t.Cleanup(server.Close)
	applySetup(t, a, changeSetup(t, a, "enable", setup.Draft{
		Library: &setup.Library{Base: server.URL, Sync: true, Token: "fixture-session", Salt: "fixture-salt", Key: setup.Key{APIKey: "fixture-key"}},
		Saving:  &setup.Saving{Follow: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p", Seasons: []int{2}},
	}))
	if v := adminStatus(t, a).Favorites; v == nil || v.Reason != store.FavoriteBaseline || v.Takeover != "" {
		t.Fatal("offered a takeover without a complete baseline")
	}
	a.saves.active = st
	if result, err := st.ReconcileFavorites(context.Background(), estimateFeed); err != nil || result.Created != 0 || result.Count != 2 {
		t.Fatalf("baseline %+v %v", result, err)
	}
	return a, st, env, &reads
}

func estimateFeed(context.Context) (registry.FavoriteSnapshot, error) {
	return registry.FavoriteSnapshot{
		Account: registry.FavoriteAccount{ServerID: "screen", SubjectID: "viewer"}, Complete: true, Total: 2,
		Entries: []registry.FavoriteEntry{{EntryID: "old", MediaType: "tv", TMDBID: 52}, {EntryID: "unmatched", MediaType: "tv"}},
	}, nil
}

func TestFavoriteEstimateMatchesConfirmedPlan(t *testing.T) {
	ctx := context.Background()
	a, st, env, reads := estimateFixture(t, nil)
	for n, date := range map[int]string{4: "29991231", 5: "", 6: "", 7: "20200101", 8: "20200101", 9: "20200101", 10: "20200101"} {
		if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 52, Season: 2, Episode: n, AirDate: &date}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 52, Season: 1, Episode: 1, AirDate: strPtr("20200101")}); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{"mp4", "strm"} {
		path := filepath.Join(env.mediaRoot, "episode."+kind)
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := st.WriteArtifact(ctx, &registry.Artifact{TMDBID: int64PtrCLI(52), Season: intPtrCLI(2), Episode: intPtrCLI(i + 1), Kind: &kind, Path: &path}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.AddExclusion(ctx, registry.LocalSaveExclusion{TMDBID: 52, MediaType: "tv", Season: intPtrCLI(2), Episode: intPtrCLI(7)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AddWithdrawal(ctx, registry.Withdrawal{TMDBID: 52, Scope: "episode", Season: intPtrCLI(2), Episode: intPtrCLI(8)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSaveOff(ctx, registry.SaveIntentKey{TMDBID: 52, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: 2, Episode: 9}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateJob(ctx, registry.DownloadJob{TMDBID: 52, MediaType: "tv", Season: intPtrCLI(2), Episode: intPtrCLI(10), TargetQuality: "1080p", Authorization: registry.JobAuthorizationManual}); err != nil {
		t.Fatal(err)
	}
	files := registrySnapshot(t, a.dir)
	media := registrySnapshot(t, env.mediaRoot)
	pc, qc := env.counts()
	calls := reads.Load()
	v := adminStatus(t, a).Favorites
	if v == nil || v.Takeover == "" || v.Ignored != 2 || len(v.Plans) != 1 {
		t.Fatalf("missing takeover: %+v", v)
	}
	change := changeSetup(t, a, "takeover", setup.Draft{Takeover: v.Takeover})
	raw, err := a.AdminPreview(ctx, change)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(raw.(setupReport).Favorites)
	if err != nil || strings.Contains(string(body), "viewer") || strings.Contains(string(body), "fixture") || strings.Contains(string(body), env.qb.URL) {
		t.Fatal("preview leaked private evidence")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	var estimate map[string]json.RawMessage
	if err := json.Unmarshal(fields["estimate"], &estimate); err != nil || len(estimate) != 6 {
		t.Fatal("unexpected takeover estimate")
	}
	for _, key := range []string{"episodes", "unknown", "bytes", "estimated", "destination", "blocked"} {
		if estimate[key] == nil {
			t.Fatalf("missing estimate field %s", key)
		}
	}
	e := raw.(setupReport).Favorites.Estimate
	want := map[string]int{"local_present": 1, "episode_unaired": 1, "episode_dates_missing": 2, "favorite_season_not_allowed": 1, "exclusion": 1, "withdrawal": 1, "manual_decision": 1, "active_job": 1, "favorite_unmatched": 1}
	if e.Blocked["capacity"] > 0 {
		want["capacity"] = 2
	}
	if e.Episodes != 2 || e.Unknown != 2 || e.Destination != env.mediaRoot || e.Bytes != 0 || e.Estimated || !reflect.DeepEqual(e.Blocked, want) {
		t.Fatalf("episodes=%d unknown=%d estimated=%t reasons=%v", e.Episodes, e.Unknown, e.Estimated, e.Blocked)
	}
	if !reflect.DeepEqual(files, registrySnapshot(t, a.dir)) || !reflect.DeepEqual(media, registrySnapshot(t, env.mediaRoot)) {
		t.Fatal("preview changed the registry, setup files or media")
	}
	if p, q := env.counts(); p != pc || !reflect.DeepEqual(q, qc) || reads.Load() != calls {
		t.Fatal("preview contacted a service")
	}
	if jobs, err := st.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 1 {
		t.Fatal("preview wrote a job")
	}
	if intents, err := st.ListSaveIntents(ctx, 52, true); err != nil || len(intents) != 1 {
		t.Fatal("preview wrote a grant")
	}
	applySetup(t, a, change)
	if reads.Load() != calls+1 {
		t.Fatal("confirmation did not verify the live collection")
	}
	if _, err := st.ReconcileFavorites(ctx, estimateFeed); err != nil {
		t.Fatal(err)
	}
	policy, err := rules.Load(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	runner, _, err := buildDownloadRunner(downloadWiringDeps{Policy: policy, Store: st, DataDir: a.dir, SourcesPath: filepath.Join(a.dir, rules.SourcesFile)})
	if err != nil {
		t.Fatal(err)
	}
	report, err := runner.Plan(ctx, time.Now())
	if err != nil || len(report.Errors) != 0 || len(report.Created) != e.Episodes || len(report.Waiting) != e.Blocked["capacity"] {
		t.Fatalf("planned %d, preview %d, errors %v %v", len(report.Created), e.Episodes, report.Errors, err)
	}
	for i, job := range report.Created {
		if job.TMDBID != 52 || *job.Season != 2 || *job.Episode != i+2 || job.MinQuality != "1080p" || job.TargetQuality != "2160p" {
			t.Fatal("planned the wrong episodes or quality")
		}
	}
	if data, err := os.ReadFile(filepath.Join(env.mediaRoot, "episode.strm")); err != nil || string(data) != "fixture" {
		t.Fatal("preview or planning changed a playback link")
	}
}

func TestFavoriteEstimateRejectsChangedScope(t *testing.T) {
	ctx := context.Background()
	a, st, _, reads := estimateFixture(t, nil)
	replace := func(n int, day string) {
		t.Helper()
		if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 52, Season: 2, Episode: n, AirDate: &day}); err != nil {
			t.Fatal(err)
		}
	}
	replace(3, "29991231")
	v := adminStatus(t, a).Favorites
	c := changeSetup(t, a, "old", setup.Draft{Takeover: v.Takeover})
	replace(3, "20200101")
	replace(2, "29991231")
	before := reads.Load()
	if _, err := a.AdminApply(ctx, c); !errors.Is(err, panel.ErrConflict) || reads.Load() != before {
		t.Fatalf("accepted different episodes at the same count: %v", err)
	}
	if _, err := st.ReconcileFavorites(ctx, func(context.Context) (registry.FavoriteSnapshot, error) {
		return registry.FavoriteSnapshot{}, errors.New("private endpoint error")
	}); !errors.Is(err, store.ErrFavoriteUnavailable) {
		t.Fatal(err)
	}
	if got := adminStatus(t, a).Favorites; got == nil || got.Takeover != "" || got.Reason != "favorite_unavailable" {
		t.Fatal("offered stale takeover after a failed sync")
	}
}

func TestFavoriteEstimateRequiresTrustedEnrollment(t *testing.T) {
	ctx := context.Background()
	a, st, _, reads := estimateFixture(t, nil)
	old := adminStatus(t, a).Favorites.Takeover
	for range 2 {
		reopened, err := store.Open(filepath.Join(a.dir, "registry.db"))
		if err != nil {
			t.Fatal(err)
		}
		a.saves.active = reopened
		v := adminStatus(t, a).Favorites
		if v == nil || v.Reason != store.FavoriteSyncRequired || v.Takeover != "" || v.Estimate != nil {
			t.Fatal("restart inherited session proof")
		}
		if result, err := reopened.ReconcileFavorites(ctx, estimateFeed); err != nil || result.Created != 0 {
			t.Fatal("restart granted old favorites", err)
		}
		if v = adminStatus(t, a).Favorites; v == nil || v.Takeover == "" || v.Takeover == old || v.Estimate.Episodes != 3 {
			t.Fatal("new proof did not refresh the version")
		}
		old = v.Takeover
		reopened.Close()
	}
	a.saves.active = st
	feed, _ := estimateFeed(ctx)
	feed.Account.SubjectID = "other"
	_, err := st.EnableFavoriteFollow(ctx, registry.FavoriteEnrollment{
		Account: feed.Account,
		Policy:  registry.FavoritePolicy{Seasons: []int{2}, Kinds: []string{"bt"}, TargetQuality: "2160p", MinQuality: "1080p"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ReconcileFavorites(ctx, func(context.Context) (registry.FavoriteSnapshot, error) { return feed, nil }); err != nil {
		t.Fatal(err)
	}
	if v := adminStatus(t, a).Favorites; v == nil || v.Reason != "favorite_identity_unverified" || v.Takeover != "" || v.Estimate != nil {
		t.Fatal("accepted a different enrollment from the configured account")
	}
	if _, err := a.AdminApply(ctx, changeSetup(t, a, "other", setup.Draft{Takeover: old})); !errors.Is(err, panel.ErrConflict) || reads.Load() != 1 {
		t.Fatal("stale takeover reached the service", err)
	}
}

func TestFavoriteEstimateRechecksRulesAndReservations(t *testing.T) {
	ctx := context.Background()
	a, st, _, reads := estimateFixture(t, nil)
	job, err := st.CreateJob(ctx, registry.DownloadJob{TMDBID: 52, MediaType: "tv", Season: intPtrCLI(2), Episode: intPtrCLI(1), TargetQuality: "1080p", Authorization: registry.JobAuthorizationManual})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID, SubmissionState: registry.SubmissionUnknown}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionJob(ctx, job.ID, job.Version, registry.JobCanceled, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	old := adminStatus(t, a).Favorites
	if old.Estimate.Episodes != 2 || old.Estimate.Blocked["active_job"] != 1 {
		t.Fatal("counted an unconfirmed submission")
	}
	path := filepath.Join(a.dir, rules.RulesFile)
	config := strings.Replace(v3Rules("bt", "1080p"), "routing:\n", "routing:\n  - {when: {}, prefer: [cms]}\n", 1)
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	denied := adminStatus(t, a).Favorites
	if denied.Estimate.Episodes != 0 || denied.Estimate.Blocked["route_permission"] != 3 {
		t.Fatal("ignored first matching rule with implicit stream action")
	}
	if _, err := a.AdminApply(ctx, changeSetup(t, a, "changed-rules", setup.Draft{Takeover: old.Takeover})); !errors.Is(err, panel.ErrConflict) || reads.Load() != 1 {
		t.Fatal("accepted old review under a new configuration", err)
	}
	if _, err := a.AdminPreview(ctx, changeSetup(t, a, "mixed", setup.Draft{Takeover: denied.Takeover, MediaRoot: t.TempDir()})); !errors.Is(err, panel.ErrInvalid) {
		t.Fatal("combined takeover and configuration change", err)
	}
}

func TestFavoriteEstimateRespectsRuntimeSettings(t *testing.T) {
	a, _, env, reads := estimateFixture(t, nil)
	opts := a.saves.opts
	opts.autoExplicit, opts.autoInterval = true, 0
	disabled := adminStatus(t, a).Favorites.Estimate
	if disabled == nil || disabled.Episodes != 0 || disabled.Blocked["automation_disabled"] != 1 {
		t.Fatal("counted an automatic plan with the scheduler disabled")
	}
	opts.autoExplicit = false
	opts.autoMediaRoot = filepath.Join(t.TempDir(), "unmounted")
	missing := adminStatus(t, a).Favorites.Estimate
	if missing == nil || missing.Episodes != 0 || missing.Blocked["capacity_unknown"] != 3 || missing.Destination != opts.autoMediaRoot {
		t.Fatal("missing media root did not block the plan at the configured destination")
	}
	if _, err := os.Stat(opts.autoMediaRoot); !os.IsNotExist(err) {
		t.Fatal("preview created the media root")
	}
	opts.autoMediaRoot = ""
	t.Setenv("RK_TEST_MEDIA", env.mediaRoot)
	path := filepath.Join(a.dir, rules.SourcesFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), env.mediaRoot, "${RK_TEST_MEDIA}", 1))
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	dynamic := adminStatus(t, a).Favorites.Estimate
	if dynamic == nil || dynamic.Episodes != 3 || dynamic.Destination != "" || reads.Load() != 1 {
		t.Fatal("preview exposed an expanded environment value or contacted the account")
	}
}

func TestFavoriteEstimateUsesVerifiedSeasonSizes(t *testing.T) {
	f := newV3Run(t, false)
	f.rules(t, v3Rules("pan", "1080p"))
	f.follow(t, 2)
	body := f.deliver(t, "quark", 2, "2160p", "1080p")
	f.plan(t, 2)
	f.until(t, map[int]registry.JobState{2: registry.JobCompleted})
	f.episode(t, 3, strPtr("20240101"))
	f.episode(t, 4, strPtr("20240101"))

	a, err := newSetupApplication(newSaveController(&globalOptions{config: f.dir}, &serveOptions{}))
	if err != nil {
		t.Fatal(err)
	}
	a.saves.active = f.stack.store
	f.feed(v3Favorite)
	applySetup(t, a, changeSetup(t, a, "enable-pan", setup.Draft{
		Saving:   &setup.Saving{Follow: true, Kinds: []string{"pan"}, Preferred: "2160p", Minimum: "1080p", Seasons: []int{2}, FutureSeasons: true},
		Schedule: &setup.Schedule{Enabled: true}, ConfirmRoutes: true,
	}))
	if sync := f.sync(t).Favorites; sync == nil || sync.Created != 0 {
		t.Fatal("expected a fresh ignored baseline")
	}
	v := adminStatus(t, a).Favorites
	if v == nil || v.Estimate == nil || v.Estimate.Episodes != 2 || !v.Estimate.Estimated || v.Estimate.Bytes != 2*int64(len(body)) || v.Estimate.Destination != f.media {
		t.Fatalf("verified episode did not provide the size estimate: %+v", v)
	}
	f.rules(t, strings.Replace(v3Rules("pan", "1080p"), "download:\n", "download:\n  quality_upgrade: auto\n", 1))
	upgrades := adminStatus(t, a).Favorites.Estimate
	if upgrades.Episodes != 2 || upgrades.Blocked["upgrade_only"] != 1 {
		t.Fatal("an optional quality upgrade was counted as a missing episode")
	}
	f.rules(t, v3Rules("pan", "2160p"))
	strict := adminStatus(t, a).Favorites.Estimate
	if strict.Episodes != 2 || strict.Bytes != 0 || strict.Estimated {
		t.Fatal("a 4K label hid a measured 1080p sample under a strict 4K rule")
	}
	f.rules(t, v3Rules("bt", "1080p"))
	consent := adminStatus(t, a).Favorites.Estimate
	if consent.Episodes != 0 || consent.Blocked["channel_not_allowed"] != 3 {
		t.Fatal("a BT-only rule widened a drive-only enrollment")
	}
	f.rules(t, v3Rules("pan", "1080p"))
	if err := f.stack.store.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: v3Title, Season: 3, Episode: 1, AirDate: strPtr("20240101")}); err != nil {
		t.Fatal(err)
	}
	partial := adminStatus(t, a).Favorites.Estimate
	if partial.Episodes != 3 || partial.Bytes != 0 || partial.Estimated {
		t.Fatal("a season without verified samples was given a size estimate")
	}
}

func TestFavoriteEstimateRechecksDuringConfirmation(t *testing.T) {
	ctx := context.Background()
	a, st, _, _ := estimateFixture(t, func(st *store.Store) {
		if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 52, Season: 2, Episode: 4, AirDate: strPtr("20200101")}); err != nil {
			t.Error(err)
		}
	})
	v := adminStatus(t, a).Favorites
	raw, err := a.AdminApply(ctx, changeSetup(t, a, "race", setup.Draft{Takeover: v.Takeover}))
	if err != nil || raw.(setupReport).Applied || raw.(setupReport).Reason != "favorite_review_required" {
		t.Fatal("granted an episode added during the account read", err)
	}
	if intents, err := st.ListSaveIntents(ctx, 52, true); err != nil || len(intents) != 0 {
		t.Fatal("stale confirmation created a grant", err)
	}
}

func TestFavoriteEstimateCountsOnlyNewlyAllowedSeasons(t *testing.T) {
	ctx := context.Background()
	a, st, _, _ := estimateFixture(t, nil)
	applySetup(t, a, changeSetup(t, a, "future", setup.Draft{
		Saving: &setup.Saving{Follow: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p", Seasons: []int{2}, FutureSeasons: true},
	}))
	if _, err := st.ReconcileFavorites(ctx, estimateFeed); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 3; n++ {
		if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 52, Season: 3, Episode: n, AirDate: strPtr("20240101")}); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			continue
		}
		intent, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 52, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: intPtrCLI(3), Episode: &n, Mode: registry.SaveModeOn, TargetQuality: "1080p"})
		if err != nil {
			t.Fatal(err)
		}
		if n == 3 {
			if _, err := st.PauseSaveIntent(ctx, intent.ID, intent.Revision); err != nil {
				t.Fatal(err)
			}
		}
	}
	feed, _ := estimateFeed(ctx)
	feed.Entries = append(feed.Entries, registry.FavoriteEntry{EntryID: "new", TMDBID: 52, MediaType: "tv"})
	feed.Total++
	if res, err := st.ReconcileFavorites(ctx, func(context.Context) (registry.FavoriteSnapshot, error) { return feed, nil }); err != nil || res.Created != 1 {
		t.Fatal("second entry did not grant season two", err)
	}
	v := adminStatus(t, a).Favorites
	if len(v.Plans) != 1 || !reflect.DeepEqual(v.Plans[0].Seasons, []int{2, 3}) || v.Estimate.Episodes != 1 || v.Estimate.Blocked["manual_decision"] != 2 {
		t.Fatal("counted pre-existing season or manual decisions as new takeover work")
	}
}

func TestFavoriteEstimateRemainsValidAcrossRoutineSync(t *testing.T) {
	ctx := context.Background()
	a, st, _, reads := estimateFixture(t, nil)
	view := adminStatus(t, a).Favorites
	initial, err := st.FavoriteStatus(ctx)
	if err != nil || view == nil || view.Takeover == "" {
		t.Fatal("no verified estimate", err)
	}
	c := changeSetup(t, a, "after-sync", setup.Draft{Takeover: view.Takeover})
	for range 3 {
		if _, err = st.ReconcileFavorites(ctx, estimateFeed); err != nil {
			t.Fatal(err)
		}
		raw, err := a.AdminPreview(ctx, c)
		if err != nil || raw.(setupReport).Favorites.Takeover != view.Takeover || reads.Load() != 1 {
			t.Fatal("unchanged poll expired the review or contacted the library", err)
		}
	}
	after, err := st.FavoriteStatus(ctx)
	if err != nil || after.Revision <= initial.Revision {
		t.Fatal("poll did not advance", err)
	}
	applySetup(t, a, c)
	if plans, err := st.ListSaveIntents(ctx, 52, true); err != nil || len(plans) != 1 || reads.Load() != 2 {
		t.Fatal("confirmation missed the live check", err)
	}
}

func TestFavoriteEstimateExpiresWhenTrustOrMembersChange(t *testing.T) {
	for _, kind := range []string{"outage", "membership"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			a, st, _, reads := estimateFixture(t, nil)
			before := adminStatus(t, a).Favorites.Takeover
			_, err := st.ReconcileFavorites(ctx, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
				if kind == "outage" {
					return registry.FavoriteSnapshot{}, store.ErrFavoriteUnavailable
				}
				snap, _ := estimateFeed(ctx)
				snap.Entries = append(snap.Entries, registry.FavoriteEntry{EntryID: "temporary", MediaType: "tv"})
				snap.Total++
				return snap, nil
			})
			if kind == "outage" && !errors.Is(err, store.ErrFavoriteUnavailable) || kind == "membership" && err != nil {
				t.Fatal(err)
			}
			if _, err = st.ReconcileFavorites(ctx, estimateFeed); err != nil {
				t.Fatal(err)
			}
			fresh := adminStatus(t, a).Favorites.Takeover
			if fresh == "" || fresh == before {
				t.Fatal("stale review survived a break in continuity")
			}
			if _, err = a.AdminApply(ctx, changeSetup(t, a, "old", setup.Draft{Takeover: before})); !errors.Is(err, panel.ErrConflict) || reads.Load() != 1 {
				t.Fatal("stale takeover reached the service", err)
			}
		})
	}
}
