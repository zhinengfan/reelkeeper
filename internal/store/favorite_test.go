package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func enrollment() registry.FavoriteEnrollment {
	return registry.FavoriteEnrollment{
		Account: registry.FavoriteAccount{ServerID: "screen", SubjectID: "viewer"},
		Policy:  registry.FavoritePolicy{Seasons: []int{2}, Kinds: []string{"bt"}, TargetQuality: "2160p", MinQuality: "1080p"},
	}
}

func favorite(id int64, key string) registry.FavoriteEntry {
	return registry.FavoriteEntry{EntryID: key, TMDBID: id, Name: "Example", MediaType: "tv"}
}

func favoriteList(entries ...registry.FavoriteEntry) store.FavoriteReader {
	return func(context.Context) (registry.FavoriteSnapshot, error) {
		return registry.FavoriteSnapshot{Account: enrollment().Account, Complete: true, Total: len(entries), Entries: entries}, nil
	}
}

func syncList(t *testing.T, s *store.Store, entries ...registry.FavoriteEntry) store.FavoriteResult {
	t.Helper()
	r, err := s.ReconcileFavorites(context.Background(), favoriteList(entries...))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func registerFavoriteTitle(t *testing.T, s *store.Store, id int64) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: id, NameZH: p("Example"), MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	for season := 1; season <= 2; season++ {
		for episode := 1; episode <= 3; episode++ {
			if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: season, Episode: episode}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func favoriteDecision(t *testing.T, s *store.Store, id int64, season, episode int, reason string) registry.SaveDecision {
	t.Helper()
	d, err := s.DecideEpisodeSave(context.Background(), registry.EpisodeKey{TMDBID: id, MediaType: "tv", Season: season, Episode: episode})
	if err != nil || d.Reason != reason || d.AllowsKind("bt") != (reason == "") {
		t.Fatalf("title %d S%dE%d decision=%+v err=%v want reason %q", id, season, episode, d, err, reason)
	}
	return d
}

func followNew(t *testing.T, s *store.Store, id int64) registry.LocalSaveIntent {
	t.Helper()
	registerFavoriteTitle(t, s, id)
	if _, err := s.EnableFavoriteFollow(context.Background(), enrollment()); err != nil {
		t.Fatal(err)
	}
	syncList(t, s)
	if r := syncList(t, s, favorite(id, "new")); r.Created != 1 {
		t.Fatalf("added=%+v", r)
	}
	return favoriteDecision(t, s, id, 2, 1, "").Intent
}

func TestFavoriteBaselineRestartAndTakeover(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	old, newer := favorite(11, "old"), favorite(12, "new")
	registerFavoriteTitle(t, s, 11)
	registerFavoriteTitle(t, s, 12)
	if r, err := s.ReconcileFavorites(ctx, func(context.Context) (registry.FavoriteSnapshot, error) {
		t.Fatal("disabled following fetched a snapshot")
		return registry.FavoriteSnapshot{}, nil
	}); err != nil || r.Reason != store.FavoriteDisabled {
		t.Fatalf("%+v %v", r, err)
	}
	version, err := s.EnableFavoriteFollow(ctx, enrollment())
	if err != nil {
		t.Fatal(err)
	}
	if state, err := s.FavoriteStatus(ctx); err != nil || state.Reason != store.FavoriteBaseline || state.Completed != 0 {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	if _, err := s.ReconcileFavorites(ctx, nil); !errors.Is(err, store.ErrFavoriteUnavailable) {
		t.Fatalf("missing baseline reader: %v", err)
	}
	if r := syncList(t, s, old); r.Created != 0 || r.Count != 1 {
		t.Fatalf("baseline=%+v", r)
	}
	for i := 0; i < 2; i++ {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		opened := s
		t.Cleanup(func() { opened.Close() })
		if v, err := s.EnableFavoriteFollow(ctx, enrollment()); err != nil || v.Generation != version.Generation {
			t.Fatalf("retry enrollment=%+v %v", v, err)
		}
		if r := syncList(t, s, old); r.Created != 0 || len(r.ChangedTitles) != 0 {
			t.Fatalf("restart %d replay=%+v", i, r)
		}
		favoriteDecision(t, s, 11, 2, 1, "intent_missing")
	}
	if r := syncList(t, s, newer, old); r.Created != 1 || !slices.Equal(r.ChangedTitles, []int64{12}) {
		t.Fatalf("added=%+v", r)
	}
	if r := syncList(t, s, old, newer); r.Created != 0 || len(r.ChangedTitles) != 0 {
		t.Fatalf("reordered=%+v", r)
	}
	previewDB, err := store.OpenReadOnly(path, "favorite_sync")
	if err != nil {
		t.Fatal(err)
	}
	preview, err := previewDB.PreviewFavoriteTakeover(ctx)
	previewDB.Close()
	if err != nil || preview.Account != enrollment().Account || len(preview.Plans) != 1 || preview.Plans[0].TMDBID != 11 || !slices.Equal(preview.Plans[0].Seasons, []int{2}) {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	raw, err := json.Marshal(preview)
	if err != nil {
		t.Fatal(err)
	}
	var confirmed store.FavoritePreview
	if err := json.Unmarshal(raw, &confirmed); err != nil {
		t.Fatal(err)
	}
	r, err := s.ConfirmFavoriteTakeover(ctx, confirmed, favoriteList(old, newer))
	if err != nil || r.Created != len(preview.Plans) {
		t.Fatalf("confirmed=%+v %v", r, err)
	}
	if _, err := s.ConfirmFavoriteTakeover(ctx, preview, favoriteList(old, newer)); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("stale retry=%v", err)
	}
	d := favoriteDecision(t, s, 11, 2, 1, "")
	if d.Intent.Mode != registry.SaveModeFollowFavorite || d.Intent.Scope != "title" || d.Intent.MinQuality != "1080p" || d.Intent.TargetQuality != "2160p" || d.AllowsKind("pan") {
		t.Fatalf("wrong grant=%+v", d)
	}
	favoriteDecision(t, s, 11, 1, 1, "favorite_season_not_allowed")
	other, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	favoriteDecision(t, other, 11, 2, 1, store.FavoriteSyncRequired)
	if r := syncList(t, other, old, newer); r.Created != 0 || favoriteDecision(t, other, 11, 2, 1, "").Intent.ID != d.Intent.ID {
		t.Fatalf("lost old grant after restart: %+v", r)
	}
	if err := s.DisableFavoriteFollow(ctx, version.Generation); err != nil {
		t.Fatal(err)
	}
	favoriteDecision(t, other, 11, 2, 1, "intent_missing")
	next, err := s.EnableFavoriteFollow(ctx, enrollment())
	if err != nil || next.Generation == version.Generation {
		t.Fatalf("re-enable=%+v %v", next, err)
	}
	if r := syncList(t, s, old, newer); r.Created != 0 {
		t.Fatalf("reactivated after close=%+v", r)
	}
	if err := s.DisableFavoriteFollow(ctx, version.Generation); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("disabled new enrollment: %v", err)
	}
}

func TestFavoriteTakeoverAndMatchRecheckCurrentMembers(t *testing.T) {
	s, ctx := newStore(t)
	registerFavoriteTitle(t, s, 21)
	registerFavoriteTitle(t, s, 22)
	if _, err := s.EnableFavoriteFollow(ctx, enrollment()); err != nil {
		t.Fatal(err)
	}
	old, unmatched := favorite(21, "old"), favorite(0, "unknown")
	syncList(t, s, old, unmatched)
	preview, err := s.PreviewFavoriteTakeover(ctx)
	if err != nil || len(preview.Plans) != 1 || preview.Members[1].Reason != "favorite_unmatched" {
		t.Fatalf("preview=%+v %v", preview, err)
	}
	if r, err := s.ConfirmFavoriteTakeover(ctx, preview, favoriteList(unmatched)); !errors.Is(err, store.ErrVersionConflict) || r.Created != 0 {
		t.Fatalf("stale membership=%+v %v", r, err)
	}
	cur, err := s.PreviewFavoriteTakeover(ctx)
	if err != nil || len(cur.Plans) != 0 || len(cur.Members) != 1 {
		t.Fatalf("refresh=%+v %v", cur, err)
	}
	match, err := s.PreviewFavoriteMatch(ctx, cur.Version, "unknown", 22)
	if err != nil || match.Authorized || match.Action != "none" || match.Reason != "favorite_takeover_required" {
		t.Fatalf("unexpected old favorite preview: %v", err)
	}
	if r, err := s.MatchFavorite(ctx, match, favoriteList(unmatched)); err != nil || r.Created != 0 {
		t.Fatalf("matched ignored old entry=%+v %v", r, err)
	}
	favoriteDecision(t, s, 22, 2, 1, "intent_missing")
	next := favorite(0, "another")
	added := syncList(t, s, unmatched, next)
	if added.Pending != 1 || added.Created != 0 {
		t.Fatalf("guessed same-name show=%+v", added)
	}
	match, err = s.PreviewFavoriteMatch(ctx, added.Version, "another", 21)
	if err != nil || !match.Authorized || match.Action != "create" || !slices.Equal(match.Seasons, []int{2}) {
		t.Fatalf("unexpected new favorite preview: %v", err)
	}
	if r, err := s.MatchFavorite(ctx, match, favoriteList(unmatched)); !errors.Is(err, store.ErrVersionConflict) || r.Created != 0 {
		t.Fatalf("late match=%+v %v", r, err)
	}
	added = syncList(t, s, unmatched, next)
	match, err = s.PreviewFavoriteMatch(ctx, added.Version, "another", 21)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := s.MatchFavorite(ctx, match, favoriteList(next, unmatched)); err != nil || r.Created != 1 {
		t.Fatalf("authorized match=%+v %v", r, err)
	}
	favoriteDecision(t, s, 21, 2, 1, "")
	if r := syncList(t, s, next, unmatched); r.Created != 0 || r.Ended != 0 {
		t.Fatalf("forgot match=%+v", r)
	}
}

func TestFavoriteUntrustedSnapshotFreezesOnlyFollow(t *testing.T) {
	s, ctx := newStore(t)
	follow := followNew(t, s, 31)
	registerFavoriteTitle(t, s, 32)
	if _, err := s.CreateSaveIntent(ctx, intentRow(32, "title", nil, nil)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		read   store.FavoriteReader
		reason error
	}{
		{"error", func(context.Context) (registry.FavoriteSnapshot, error) {
			return registry.FavoriteSnapshot{}, errors.New("private remote failure")
		}, store.ErrFavoriteUnavailable},
		{"missing page", func(context.Context) (registry.FavoriteSnapshot, error) {
			return registry.FavoriteSnapshot{Account: enrollment().Account, Complete: true, Total: 1}, nil
		}, store.ErrFavoriteIncomplete},
		{"unproven empty", func(context.Context) (registry.FavoriteSnapshot, error) {
			return registry.FavoriteSnapshot{Account: enrollment().Account}, nil
		}, store.ErrFavoriteIncomplete},
		{"identity", func(context.Context) (registry.FavoriteSnapshot, error) {
			return registry.FavoriteSnapshot{Account: registry.FavoriteAccount{ServerID: "screen", SubjectID: "other"}, Complete: true}, nil
		}, store.ErrFavoriteIdentity},
		{"duplicate", favoriteList(favorite(31, "new"), favorite(31, "new")), store.ErrFavoriteIncomplete},
		{"retarget", favoriteList(favorite(32, "new")), store.ErrFavoriteIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := s.ReconcileFavorites(ctx, tc.read)
			if !errors.Is(err, tc.reason) || r.Reason != tc.reason.Error() || r.Ended != 0 {
				t.Fatalf("failed sync=%+v %v", r, err)
			}
			favoriteDecision(t, s, 31, 2, 1, r.Reason)
			favoriteDecision(t, s, 32, 2, 1, "")
			if yes, err := s.IsFavorited(ctx, 31); err != nil || !yes {
				t.Fatalf("lost flag %v %v", yes, err)
			}
			if rows, err := s.ListSaveIntents(ctx, 31, true); err != nil || len(rows) != 1 || rows[0].Revision != follow.Revision || rows[0].State != "active" {
				t.Fatalf("changed intents=%+v %v", rows, err)
			}
		})
	}
	count := 0
	if _, err := s.ReconcileFavorites(ctx, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		count++
		if count == 1 {
			return favoriteList()(ctx)
		}
		return favoriteList(favorite(31, "new"))(ctx)
	}); !errors.Is(err, store.ErrFavoriteUnconfirmed) {
		t.Fatalf("inconsistent reread=%v", err)
	}
	favoriteDecision(t, s, 31, 2, 1, store.ErrFavoriteUnconfirmed.Error())
	if r := syncList(t, s); r.Ended != 1 {
		t.Fatalf("confirmed removal=%+v", r)
	}
	if yes, err := s.IsFavorited(ctx, 31); err != nil || yes {
		t.Fatalf("stale flag %v %v", yes, err)
	}
	old, err := s.GetSaveIntent(ctx, follow.ID)
	if err != nil || old.EndReason != "favorite_removed" || old.State != "canceled" || old.Revision != 2 {
		t.Fatalf("canceled=%+v %v", old, err)
	}
	if r := syncList(t, s, favorite(31, "new")); r.Created != 1 || favoriteDecision(t, s, 31, 2, 1, "").Intent.ID == old.ID {
		t.Fatalf("re-favorite=%+v", r)
	}
}

func TestFavoriteLateResponseCannotReplaceNewerAccountOrRevision(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	follow := followNew(t, s, 41)
	registerFavoriteTitle(t, s, 42)
	other, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	newer := favorite(42, "other")
	_, err = s.ReconcileFavorites(ctx, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		syncList(t, other, favorite(41, "new"), newer)
		return favoriteList(favorite(41, "new"))(ctx)
	})
	if !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("late response=%v", err)
	}
	favoriteDecision(t, other, 42, 2, 1, "")
	e := enrollment()
	e.Account.SubjectID = "viewer-two"
	_, err = other.ReconcileFavorites(ctx, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		if _, err := s.EnableFavoriteFollow(ctx, e); err != nil {
			t.Fatal(err)
		}
		return favoriteList(newer)(ctx)
	})
	if !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("late account=%v", err)
	}
	old, err := s.GetSaveIntent(ctx, follow.ID)
	if err != nil || old.EndReason != "favorite_account_changed" {
		t.Fatalf("old intent=%+v %v", old, err)
	}
	if yes, err := s.IsFavorited(ctx, 42); yes || err != nil {
		t.Fatalf("old account leaked: %v %v", yes, err)
	}
	r, err := s.ReconcileFavorites(ctx, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		snapshot, _ := favoriteList(newer)(ctx)
		snapshot.Account = e.Account
		return snapshot, nil
	})
	if err != nil || r.Created != 0 || r.Count != 1 {
		t.Fatalf("new baseline=%+v %v", r, err)
	}
	favoriteDecision(t, s, 42, 2, 1, "intent_missing")
}

func TestFavoriteTransactionRollsBackPublishedFlagsAndPlans(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	registerFavoriteTitle(t, s, 51)
	if _, err := s.EnableFavoriteFollow(ctx, enrollment()); err != nil {
		t.Fatal(err)
	}
	base := syncList(t, s)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER fail_plan BEFORE INSERT ON local_save_intent
BEGIN SELECT RAISE(ABORT,'refuse plan'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReconcileFavorites(ctx, favoriteList(favorite(51, "new"))); err == nil {
		t.Fatal("ignored write failure")
	}
	if yes, err := s.IsFavorited(ctx, 51); yes || err != nil {
		t.Fatalf("partial favorite flag %v %v", yes, err)
	}
	if cur, err := s.FavoriteStatus(ctx); err != nil || cur.Completed != base.Version.Revision || cur.Reason == "" {
		t.Fatalf("partial version=%+v %v", cur, err)
	}
	if _, err := raw.Exec("DROP TRIGGER fail_plan"); err != nil {
		t.Fatal(err)
	}
	if r := syncList(t, s, favorite(51, "new")); r.Created != 1 {
		t.Fatalf("retry lost member=%+v", r)
	}
}

func TestFavoriteManualOverridesAndBoundGrants(t *testing.T) {
	s, ctx := newStore(t)
	follow := followNew(t, s, 61)
	job := tvJob(61, 2, 1, "2160p")
	job.Authorization = registry.JobAuthorizationIntent
	job.IntentID, job.IntentRevision = &follow.ID, &follow.Revision
	job, err := s.CreateJob(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	check := func(kind, reason string) {
		t.Helper()
		d, err := s.CheckJobSaveGrant(ctx, job, kind)
		if err != nil || d.Reason != reason || d.AllowsKind(kind) != (reason == "") {
			t.Fatalf("bound grant=%+v %v want %q", d, err, reason)
		}
	}
	check("bt", "")
	check("pan", "channel_not_allowed")
	if _, err := s.ReconcileFavorites(ctx, nil); !errors.Is(err, store.ErrFavoriteUnavailable) {
		t.Fatal(err)
	}
	check("bt", store.ErrFavoriteUnavailable.Error())
	syncList(t, s, favorite(61, "new"))
	check("bt", "")
	season, err := s.CreateSaveIntent(ctx, intentRow(61, "season", p(2), nil))
	if err != nil {
		t.Fatal(err)
	}
	check("bt", "intent_stale")
	if _, err := s.PauseSaveIntent(ctx, season.ID, season.Revision); err != nil {
		t.Fatal(err)
	}
	favoriteDecision(t, s, 61, 2, 1, "intent_paused")
	episode, err := s.CreateSaveIntent(ctx, intentRow(61, "episode", p(2), p(1)))
	if err != nil {
		t.Fatal(err)
	}
	if d := favoriteDecision(t, s, 61, 2, 1, ""); d.Intent.ID != episode.ID || d.Favorite != nil {
		t.Fatalf("manual episode=%+v", d)
	}
	key := registry.SaveIntentKey{TMDBID: 61, MediaType: "tv", Scope: "episode", Season: 2, Episode: 2}
	if _, err := s.CreateSaveOff(ctx, key); err != nil {
		t.Fatal(err)
	}
	favoriteDecision(t, s, 61, 2, 2, "intent_off")
	favoriteDecision(t, s, 61, 2, 3, "intent_paused")
	if _, _, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{TMDBID: 61, MediaType: "tv", Season: p(2), Episode: p(1)}); err != nil {
		t.Fatal(err)
	}
	favoriteDecision(t, s, 61, 2, 1, "excluded")
	check("bt", "excluded")
	if _, _, err := s.AddWithdrawal(ctx, registry.Withdrawal{TMDBID: 61, Scope: "episode", Season: p(2), Episode: p(2)}); err != nil {
		t.Fatal(err)
	}
	favoriteDecision(t, s, 61, 2, 2, "withdrawn")
	favoriteDecision(t, s, 61, 2, 3, "intent_paused")
	manual, err := s.CreateSaveIntent(ctx, intentRow(61, "title", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	retired, err := s.GetSaveIntent(ctx, follow.ID)
	if err != nil || retired.EndReason != "manual_takeover" || retired.State != "canceled" {
		t.Fatalf("retired=%+v %v", retired, err)
	}
	if _, err := s.PauseSaveIntent(ctx, manual.ID, manual.Revision); err != nil {
		t.Fatal(err)
	}
	syncList(t, s)
	if r := syncList(t, s, favorite(61, "new")); r.Created != 0 || r.Ended != 0 {
		t.Fatalf("recreated over manual=%+v", r)
	}
	favoriteDecision(t, s, 61, 1, 1, "intent_paused")
	favoriteDecision(t, s, 61, 2, 3, "intent_paused")
	stored, err := s.GetJob(ctx, job.ID)
	if err != nil || *stored.IntentID != follow.ID || *stored.IntentRevision != follow.Revision || stored.Version != job.Version {
		t.Fatalf("follow job was rebound=%+v %v", stored, err)
	}
	if _, _, err := s.AddWithdrawal(ctx, registry.Withdrawal{TMDBID: 61, Scope: "title"}); err != nil {
		t.Fatal(err)
	}
	favoriteDecision(t, s, 61, 2, 1, "withdrawn")
}

func TestFavoritePauseAndCancelDoNotResurrect(t *testing.T) {
	s, ctx := newStore(t)
	follow := followNew(t, s, 62)
	paused, err := s.PauseSaveIntent(ctx, follow.ID, follow.Revision)
	if err != nil {
		t.Fatal(err)
	}
	syncList(t, s)
	syncList(t, s, favorite(62, "new"))
	if d := favoriteDecision(t, s, 62, 2, 1, "intent_paused"); d.Intent.ID != paused.ID || d.Intent.Revision != paused.Revision {
		t.Fatalf("changed pause=%+v", d)
	}
	if _, err := s.CancelSaveIntent(ctx, paused.ID, paused.Revision); err != nil {
		t.Fatal(err)
	}
	if r := syncList(t, s, favorite(62, "new")); r.Created != 0 {
		t.Fatalf("recreated canceled grant=%+v", r)
	}
	syncList(t, s)
	if r := syncList(t, s, favorite(62, "new")); r.Created != 1 {
		t.Fatalf("new consent=%+v", r)
	}
}

func TestFavoriteScopeAndPendingTitles(t *testing.T) {
	for _, future := range []bool{false, true} {
		name := "chosen only"
		if future {
			name = "future regular seasons"
		}
		t.Run(name, func(t *testing.T) {
			s, ctx := newStore(t)
			e := enrollment()
			e.Policy.FutureSeasons = future
			if _, err := s.EnableFavoriteFollow(ctx, e); err != nil {
				t.Fatal(err)
			}
			ignored := favorite(71, "unregistered-at-baseline")
			syncList(t, s, ignored)
			other := favorite(72, "unregistered-when-added")
			movie := registry.FavoriteEntry{EntryID: "film", MediaType: "movie", TMDBID: 73}
			special := registry.FavoriteEntry{EntryID: "extra", MediaType: "special", TMDBID: 72}
			entries := []registry.FavoriteEntry{ignored, other, movie, special}
			if r := syncList(t, s, entries...); r.Pending != 4 || r.Created != 0 {
				t.Fatalf("unregistered=%+v", r)
			}
			registerFavoriteTitle(t, s, 71)
			registerFavoriteTitle(t, s, 72)
			if err := s.CreateTitle(ctx, &registry.Title{TMDBID: 73, MediaType: "movie", State: registry.StateAvailable}); err != nil {
				t.Fatal(err)
			}
			if r := syncList(t, s, entries...); r.Created != 1 || r.Pending != 2 {
				t.Fatalf("registered=%+v", r)
			}
			favoriteDecision(t, s, 71, 2, 1, "intent_missing")
			d := favoriteDecision(t, s, 72, 2, 1, "")
			if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 72, Season: 3, Episode: 1}); err != nil {
				t.Fatal(err)
			}
			syncList(t, s, entries...)
			reason := "favorite_season_not_allowed"
			if future {
				reason = ""
			}
			favoriteDecision(t, s, 72, 3, 1, reason)
			favoriteDecision(t, s, 72, 1, 1, "favorite_season_not_allowed")
			favoriteDecision(t, s, 72, 0, 1, "invalid_episode")
			if r := syncList(t, s, other, favorite(72, "also-72")); r.Created != 0 || r.Ended != 0 {
				t.Fatalf("duplicate work=%+v", r)
			}
			if r := syncList(t, s, other); r.Ended != 0 || favoriteDecision(t, s, 72, 2, 1, "").Intent.ID != d.Intent.ID {
				t.Fatalf("lost remaining member=%+v", r)
			}
		})
	}
}

func TestFavoriteIgnoredDuplicateNeverBroadensAnActiveGrant(t *testing.T) {
	s, ctx := newStore(t)
	registerFavoriteTitle(t, s, 74)
	e := enrollment()
	e.Policy.FutureSeasons = true
	if _, err := s.EnableFavoriteFollow(ctx, e); err != nil {
		t.Fatal(err)
	}
	old := favorite(74, "old")
	syncList(t, s, old)
	if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 74, Season: 3, Episode: 1}); err != nil {
		t.Fatal(err)
	}
	newer := favorite(74, "new")
	if r := syncList(t, s, old, newer); r.Created != 1 {
		t.Fatalf("new grant=%+v", r)
	}
	favoriteDecision(t, s, 74, 2, 1, "")
	favoriteDecision(t, s, 74, 3, 1, "favorite_season_not_allowed")
	preview, err := s.PreviewFavoriteTakeover(ctx)
	if err != nil || len(preview.Plans) != 0 || len(preview.UpdatedPlans) != 1 || !slices.Equal(preview.UpdatedPlans[0].Seasons, []int{2, 3}) {
		t.Fatalf("unreported scope change=%+v %v", preview, err)
	}
	preview.UpdatedPlans = nil
	if _, err := s.ConfirmFavoriteTakeover(ctx, preview, favoriteList(old, newer)); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("silently expanded existing scope: %v", err)
	}
	favoriteDecision(t, s, 74, 3, 1, "favorite_season_not_allowed")
	if r := syncList(t, s, old); r.Ended != 1 {
		t.Fatalf("ignored duplicate kept the grant=%+v", r)
	}
	favoriteDecision(t, s, 74, 2, 1, "intent_missing")
	if yes, err := s.IsFavorited(ctx, 74); err != nil || !yes {
		t.Fatalf("lost display membership=%v %v", yes, err)
	}
}

func TestFavoriteManualJobChecksIdentityAndGlobalVetoes(t *testing.T) {
	s, ctx := newStore(t)
	registerFavoriteTitle(t, s, 75)
	job, err := s.CreateJob(ctx, tvJob(75, 2, 2, "1080p"))
	if err != nil {
		t.Fatal(err)
	}
	if d, err := s.CheckJobSaveGrant(ctx, job, "bt"); err != nil || !d.AllowsKind("bt") || d.Authorization != registry.JobAuthorizationManual {
		t.Fatalf("one-time grant=%+v %v", d, err)
	}
	other := job
	other.Episode = p(1)
	if d, err := s.CheckJobSaveGrant(ctx, other, "bt"); !errors.Is(err, store.ErrVersionConflict) || d.AllowsKind("bt") {
		t.Fatalf("changed job=%+v %v", d, err)
	}
	if _, _, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{TMDBID: 75, MediaType: "tv", Season: p(2), Episode: p(2)}); err != nil {
		t.Fatal(err)
	}
	if d, err := s.CheckJobSaveGrant(ctx, job, "bt"); err != nil || d.Reason != "excluded" || d.AllowsKind("bt") {
		t.Fatalf("one-time exclusion=%+v %v", d, err)
	}
	if _, _, err := s.AddWithdrawal(ctx, registry.Withdrawal{TMDBID: 75, Scope: "title"}); err != nil {
		t.Fatal(err)
	}
	if d, err := s.CheckJobSaveGrant(ctx, job, "bt"); err != nil || d.Reason != "withdrawn" || d.AllowsKind("bt") {
		t.Fatalf("one-time withdrawal=%+v %v", d, err)
	}
}

func TestFavoriteDisableDuringReadSupersedesInFlightSnapshot(t *testing.T) {
	s, ctx := newStore(t)
	follow := followNew(t, s, 76)
	run, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := s.ReconcileFavorites(run, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
			close(started)
			select {
			case <-release:
				return favoriteList(favorite(76, "new"))(ctx)
			case <-ctx.Done():
				return registry.FavoriteSnapshot{}, ctx.Err()
			}
		})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("read never started: %v", err)
	case <-run.Done():
		t.Fatal(run.Err())
	}
	favoriteDecision(t, s, 76, 2, 1, "favorite_syncing")
	if err := s.DisableFavoriteFollow(run, *follow.FavoriteGeneration); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("late response=%v", err)
	}
	if old, err := s.GetSaveIntent(ctx, follow.ID); err != nil || old.EndReason != store.FavoriteDisabled {
		t.Fatalf("old grant=%+v %v", old, err)
	}
	favoriteDecision(t, s, 76, 2, 1, "intent_missing")
}

func TestFavoriteCanceledReadAndMassReplacementNeedFreshProof(t *testing.T) {
	s, ctx := newStore(t)
	followNew(t, s, 77)
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := s.ReconcileFavorites(interrupted, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		cancel()
		return registry.FavoriteSnapshot{}, ctx.Err()
	}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	favoriteDecision(t, s, 77, 2, 1, store.ErrFavoriteUnavailable.Error())
	original := favorite(77, "new")
	syncList(t, s, original, favorite(78, "another"))
	reads := 0
	if _, err := s.ReconcileFavorites(ctx, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		reads++
		if reads == 1 {
			return favoriteList(favorite(79, "replacement"), favorite(78, "another"))(ctx)
		}
		return favoriteList(original, favorite(78, "another"))(ctx)
	}); !errors.Is(err, store.ErrFavoriteUnconfirmed) || reads != 2 {
		t.Fatalf("reads=%d err=%v", reads, err)
	}
	if yes, err := s.IsFavorited(ctx, 77); err != nil || !yes {
		t.Fatalf("unconfirmed change=%v %v", yes, err)
	}
	favoriteDecision(t, s, 77, 2, 1, store.ErrFavoriteUnconfirmed.Error())
}

func TestFavoriteEnrollmentRejectsInvalidPolicyAndClearsPreviousAccount(t *testing.T) {
	s, ctx := newStore(t)
	follow := followNew(t, s, 80)
	for _, edit := range []func(*registry.FavoriteEnrollment){
		func(e *registry.FavoriteEnrollment) { e.Account.SubjectID = "" },
		func(e *registry.FavoriteEnrollment) { e.Account.ServerID = "" },
		func(e *registry.FavoriteEnrollment) { e.Policy.Seasons = nil },
		func(e *registry.FavoriteEnrollment) { e.Policy.Seasons = []int{0} },
		func(e *registry.FavoriteEnrollment) { e.Policy.Seasons = []int{2, 2} },
		func(e *registry.FavoriteEnrollment) { e.Policy.Kinds = []string{"cms"} },
		func(e *registry.FavoriteEnrollment) { e.Policy.Kinds = nil },
		func(e *registry.FavoriteEnrollment) { e.Policy.TargetQuality = "720p" },
		func(e *registry.FavoriteEnrollment) { e.Policy.MinQuality = "invalid" },
	} {
		e := enrollment()
		edit(&e)
		if _, err := s.EnableFavoriteFollow(ctx, e); err == nil {
			t.Fatalf("accepted invalid enrollment %+v", e)
		}
	}
	if d := favoriteDecision(t, s, 80, 2, 1, ""); d.Intent.ID != follow.ID {
		t.Fatal("invalid request replaced the current policy")
	}
	if err := s.DisableFavoriteFollow(ctx, *follow.FavoriteGeneration); err != nil {
		t.Fatal(err)
	}
	e := enrollment()
	e.Account.SubjectID = "another-viewer"
	if _, err := s.EnableFavoriteFollow(ctx, e); err != nil {
		t.Fatal(err)
	}
	if yes, err := s.IsFavorited(ctx, 80); err != nil || yes {
		t.Fatalf("inherited previous membership=%v %v", yes, err)
	}
}

func TestFavoriteMetadataCanCompleteButCannotRetargetASeenEntry(t *testing.T) {
	s, ctx := newStore(t)
	registerFavoriteTitle(t, s, 83)
	if _, err := s.EnableFavoriteFollow(ctx, enrollment()); err != nil {
		t.Fatal(err)
	}
	syncList(t, s)
	if r := syncList(t, s, registry.FavoriteEntry{EntryID: "unresolved"}); r.Created != 0 || r.Pending != 1 {
		t.Fatalf("unresolved=%+v", r)
	}
	entry := favorite(83, "unresolved")
	if r := syncList(t, s, entry); r.Created != 1 || r.Pending != 0 {
		t.Fatalf("enriched=%+v", r)
	}
	favoriteDecision(t, s, 83, 2, 1, "")
	entry.MediaType = "movie"
	if _, err := s.ReconcileFavorites(ctx, favoriteList(entry)); !errors.Is(err, store.ErrFavoriteIncomplete) {
		t.Fatalf("changed type=%v", err)
	}
}
