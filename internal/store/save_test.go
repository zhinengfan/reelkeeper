package store_test

// Persistence contract for save intents and exclusions.
//
// Key constraints: an active/paused intent is unique per coordinate (NULL coordinates
// are intercepted too); pause/cancel only changes the row, never the local files; a
// revision CAS conflict must error and leave the row untouched; a canceled intent is
// history and no longer blocks new intents. A restored exclusion is history and no
// longer intercepts.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// intentRow builds a minimal valid intent for the given coordinate. scope picks
// the shape; season/episode are used only when the scope needs them.
func intentRow(tmdbID int64, scope string, season, episode *int) registry.LocalSaveIntent {
	intent := registry.LocalSaveIntent{
		TMDBID:        tmdbID,
		MediaType:     "tv",
		Scope:         scope,
		Mode:          registry.SaveModeOn,
		TargetQuality: "1080p",
	}
	if scope == registry.SaveScopeSeason || scope == registry.SaveScopeEpisode {
		intent.Season = season
	}
	if scope == registry.SaveScopeEpisode {
		intent.Episode = episode
	}
	return intent
}

// TestSaveIntentRoundTrip: create title/season/episode scopes and read them
// back with the exact coordinates.
func TestSaveIntentRoundTrip(t *testing.T) {
	s, ctx := newStore(t)

	title, err := s.CreateSaveIntent(ctx, intentRow(8601, "title", nil, nil))
	if err != nil {
		t.Fatalf("create title intent: %v", err)
	}
	if title.State != registry.SaveIntentActive || title.Revision != 1 || title.CanceledAt != nil {
		t.Fatalf("title intent = %+v, want active/revision 1/no canceled_at", title)
	}

	season, err := s.CreateSaveIntent(ctx, intentRow(8601, "season", p(1), nil))
	if err != nil {
		t.Fatalf("create season intent: %v", err)
	}
	if season.Season == nil || *season.Season != 1 || season.Episode != nil {
		t.Fatalf("season intent coordinates = %+v, want S1/nil episode", season)
	}

	episode, err := s.CreateSaveIntent(ctx, intentRow(8601, "episode", p(1), p(2)))
	if err != nil {
		t.Fatalf("create episode intent: %v", err)
	}
	if episode.Season == nil || *episode.Season != 1 || episode.Episode == nil || *episode.Episode != 2 {
		t.Fatalf("episode intent coordinates = %+v, want S01E02", episode)
	}

	got, err := s.GetSaveIntent(ctx, episode.ID)
	if err != nil {
		t.Fatalf("GetSaveIntent: %v", err)
	}
	if got.Scope != registry.SaveScopeEpisode {
		t.Fatalf("GetSaveIntent scope = %q, want episode", got.Scope)
	}

	intents, err := s.ListSaveIntents(ctx, 8601, false)
	if err != nil {
		t.Fatalf("ListSaveIntents: %v", err)
	}
	if len(intents) != 3 {
		t.Fatalf("ListSaveIntents = %d rows, want 3", len(intents))
	}
}

// TestSaveIntentActiveUniquenessIncludesNULLCoordinates: the partial unique
// index must catch duplicates for every scope shape, including the NULL
// coordinates of title/season scopes, and paused must block like active.
func TestSaveIntentActiveUniquenessIncludesNULLCoordinates(t *testing.T) {
	s, ctx := newStore(t)

	if _, err := s.CreateSaveIntent(ctx, intentRow(8602, "title", nil, nil)); err != nil {
		t.Fatalf("first title intent: %v", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8602, "title", nil, nil)); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate title intent = %v, want ErrExists (NULL coordinates must still collide)", err)
	}

	if _, err := s.CreateSaveIntent(ctx, intentRow(8603, "season", p(1), nil)); err != nil {
		t.Fatalf("first season intent: %v", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8603, "season", p(1), nil)); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate season intent = %v, want ErrExists", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8603, "season", p(2), nil)); err != nil {
		t.Fatalf("second season intent: %v", err)
	}

	if _, err := s.CreateSaveIntent(ctx, intentRow(8604, "episode", p(1), p(1))); err != nil {
		t.Fatalf("first episode intent: %v", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8604, "episode", p(1), p(1))); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate episode intent = %v, want ErrExists", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8604, "episode", p(1), p(2))); err != nil {
		t.Fatalf("different episode intent: %v", err)
	}

	// paused still occupies the coordinate; only canceled frees it.
	paused, err := s.CreateSaveIntent(ctx, intentRow(8605, "title", nil, nil))
	if err != nil {
		t.Fatalf("create intent to pause: %v", err)
	}
	if _, err := s.PauseSaveIntent(ctx, paused.ID, paused.Revision); err != nil {
		t.Fatalf("PauseSaveIntent: %v", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8605, "title", nil, nil)); !errors.Is(err, store.ErrExists) {
		t.Fatalf("intent under a paused one = %v, want ErrExists", err)
	}
	if _, err := s.CancelSaveIntent(ctx, paused.ID, paused.Revision+1); err != nil {
		t.Fatalf("CancelSaveIntent: %v", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8605, "title", nil, nil)); err != nil {
		t.Fatalf("intent after cancel: %v", err)
	}

	// The canceled row is history, not visible by default.
	intents, err := s.ListSaveIntents(ctx, 8605, false)
	if err != nil {
		t.Fatalf("ListSaveIntents: %v", err)
	}
	if len(intents) != 1 {
		t.Fatalf("active list = %d rows, want 1", len(intents))
	}
	history, err := s.ListSaveIntents(ctx, 8605, true)
	if err != nil {
		t.Fatalf("ListSaveIntents(includeCanceled): %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history = %d rows, want 2 (canceled rows remain)", len(history))
	}
}

// TestSaveIntentPauseCancelCAS: pause/cancel are revision CAS transitions; a
// stale revision leaves the row untouched, and canceled is terminal.
func TestSaveIntentPauseCancelCAS(t *testing.T) {
	s, ctx := newStore(t)

	intent, err := s.CreateSaveIntent(ctx, intentRow(8606, "title", nil, nil))
	if err != nil {
		t.Fatalf("CreateSaveIntent: %v", err)
	}
	localPath := filepath.Join(t.TempDir(), "S01E01.mkv")
	localBytes := []byte("already-published")
	if err := os.WriteFile(localPath, localBytes, 0o600); err != nil {
		t.Fatalf("write local fixture: %v", err)
	}

	if _, err := s.PauseSaveIntent(ctx, intent.ID, intent.Revision+7); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("pause with a stale revision = %v, want ErrVersionConflict", err)
	}
	after, err := s.GetSaveIntent(ctx, intent.ID)
	if err != nil {
		t.Fatalf("GetSaveIntent: %v", err)
	}
	if after.State != registry.SaveIntentActive || after.Revision != intent.Revision {
		t.Fatalf("row changed by a failed CAS: state=%s revision=%d", after.State, after.Revision)
	}

	paused, err := s.PauseSaveIntent(ctx, intent.ID, intent.Revision)
	if err != nil {
		t.Fatalf("PauseSaveIntent: %v", err)
	}
	if paused.State != registry.SaveIntentPaused || paused.Revision != intent.Revision+1 {
		t.Fatalf("paused row = state %s revision %d, want paused/%d",
			paused.State, paused.Revision, intent.Revision+1)
	}
	if _, err := s.PauseSaveIntent(ctx, intent.ID, paused.Revision); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("pause a paused intent = %v, want ErrInvalidTransition", err)
	}

	canceled, err := s.CancelSaveIntent(ctx, intent.ID, paused.Revision)
	if err != nil {
		t.Fatalf("CancelSaveIntent: %v", err)
	}
	if canceled.State != registry.SaveIntentCanceled || canceled.CanceledAt == nil {
		t.Fatalf("canceled row = %+v, want canceled with canceled_at", canceled)
	}
	if _, err := s.CancelSaveIntent(ctx, intent.ID, canceled.Revision); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("cancel a canceled intent = %v, want ErrInvalidTransition", err)
	}
	if _, err := s.PauseSaveIntent(ctx, intent.ID, canceled.Revision); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("pause a canceled intent = %v, want ErrInvalidTransition", err)
	}
	gotBytes, err := os.ReadFile(localPath)
	if err != nil || string(gotBytes) != string(localBytes) {
		t.Fatalf("pause/cancel changed the local file: bytes=%q err=%v", gotBytes, err)
	}
}

// TestSaveIntentFollowFavoriteRejected: the first version only enables an
// explicit "on"; a follow_favorite intent must not be creatable through the
// store, so no planner can start downloads from a favorite.
func TestSaveIntentFollowFavoriteRejected(t *testing.T) {
	s, ctx := newStore(t)

	intent := intentRow(8607, "title", nil, nil)
	intent.Mode = registry.SaveModeFollowFavorite
	if _, err := s.CreateSaveIntent(ctx, intent); !errors.Is(err, store.ErrSaveModeUnsupported) {
		t.Fatalf("create follow_favorite intent = %v, want ErrSaveModeUnsupported", err)
	}

	off := intentRow(8607, "title", nil, nil)
	off.Mode = registry.SaveModeOff
	if _, err := s.CreateSaveIntent(ctx, off); !errors.Is(err, store.ErrSaveModeUnsupported) {
		t.Fatalf("create off intent = %v, want ErrSaveModeUnsupported", err)
	}
}

func TestSaveOffTitleRechecksManualDecisions(t *testing.T) {
	s, ctx := newStore(t)
	follow := followNew(t, s, 8605)
	key := follow.Key()
	preview, err := s.PreviewSaveOff(ctx, key)
	if err != nil || preview != follow.ID {
		t.Fatalf("missing takeover in preview: %d %v", preview, err)
	}
	paused, err := s.PauseSaveIntent(ctx, follow.ID, follow.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSaveOff(ctx, key); !errors.Is(err, store.ErrExists) {
		t.Fatalf("replaced a pause made after preview: %v", err)
	}
	if d := favoriteDecision(t, s, 8605, 2, 1, "intent_paused"); d.Intent.ID != paused.ID || d.Intent.Revision != paused.Revision {
		t.Fatal("changed pause")
	}
	if _, err := s.CancelSaveIntent(ctx, paused.ID, paused.Revision); err != nil {
		t.Fatal(err)
	}
	syncList(t, s)
	syncList(t, s, favorite(8605, "new"))
	active := favoriteDecision(t, s, 8605, 2, 1, "").Intent
	off, err := s.CreateSaveOff(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.GetSaveIntent(ctx, active.ID)
	if err != nil || old.EndReason != "manual_takeover" || old.State != "canceled" || old.Revision != active.Revision+1 {
		t.Fatalf("old follow: %+v %v", old, err)
	}
	syncList(t, s)
	syncList(t, s, favorite(8605, "new"))
	if d := favoriteDecision(t, s, 8605, 2, 1, "intent_off"); d.Intent.ID != off.ID || d.Intent.Revision != off.Revision {
		t.Fatal("refollow changed the block")
	}
	if _, err := s.CancelSaveIntent(ctx, off.ID, off.Revision+1); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("stale cancellation: %v", err)
	}
	favoriteDecision(t, s, 8605, 2, 1, "intent_off")
}

// TestExclusionAddRestoreList: adding is idempotent while active, restore keeps
// the row as history, and a restored coordinate may be added again as a new row.
func TestExclusionAddRestoreList(t *testing.T) {
	s, ctx := newStore(t)

	first, created, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8611, MediaType: "tv", Season: p(1), Episode: p(3),
		Reason: "explicit-delete",
	})
	if err != nil {
		t.Fatalf("AddExclusion: %v", err)
	}
	if !created {
		t.Fatal("first AddExclusion should create a row")
	}

	duplicate, created, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8611, MediaType: "tv", Season: p(1), Episode: p(3),
		Reason: "explicit-delete",
	})
	if err != nil {
		t.Fatalf("duplicate AddExclusion: %v", err)
	}
	if created || duplicate != first {
		t.Fatalf("duplicate AddExclusion = (id %d, created %v), want the same row and created=false", duplicate, created)
	}

	if _, created, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8611, MediaType: "tv", Season: p(1), Episode: p(4), Reason: "explicit-delete",
	}); err != nil || !created {
		t.Fatalf("AddExclusion(other episode) = (created %v, err %v), want created", created, err)
	}

	restored, err := s.RestoreExclusion(ctx, first, 0)
	if err != nil {
		t.Fatalf("RestoreExclusion: %v", err)
	}
	if !restored {
		t.Fatal("RestoreExclusion should report the restore")
	}
	if restored, err := s.RestoreExclusion(ctx, first, 0); err != nil || restored {
		t.Fatalf("second RestoreExclusion = (%v, %v), want (false, nil)", restored, err)
	}

	active, err := s.ListExclusions(ctx, 8611, false)
	if err != nil {
		t.Fatalf("ListExclusions: %v", err)
	}
	if len(active) != 1 || active[0].Episode == nil || *active[0].Episode != 4 {
		t.Fatalf("active exclusions = %+v, want only S01E04", active)
	}
	history, err := s.ListExclusions(ctx, 8611, true)
	if err != nil {
		t.Fatalf("ListExclusions(includeRestored): %v", err)
	}
	if len(history) != 2 || history[0].RestoredAt == nil {
		t.Fatalf("exclusion history = %+v, want the restored row kept as history", history)
	}

	recreated, created, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8611, MediaType: "tv", Season: p(1), Episode: p(3), Reason: "explicit-delete",
	})
	if err != nil || !created {
		t.Fatalf("re-add after restore = (created %v, err %v), want a new row", created, err)
	}
	if recreated == first {
		t.Fatal("re-add must create a new row, not resurrect the restored one")
	}
}

// TestExclusionWholeWorkScope: a marker without season/episode covers the whole
// work and is distinct from any episode marker.
func TestExclusionWholeWorkScope(t *testing.T) {
	s, ctx := newStore(t)

	id, created, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8612, MediaType: "tv", Reason: "owner-decision",
	})
	if err != nil || !created {
		t.Fatalf("AddExclusion(whole work) = (created %v, err %v), want created", created, err)
	}
	again, created, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8612, MediaType: "tv", Reason: "owner-decision",
	})
	if err != nil || created || again != id {
		t.Fatalf("duplicate whole-work exclusion = (id %d, created %v, err %v), want the same row", again, created, err)
	}
	// An episode marker still works while the whole work is excluded.
	if _, created, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8612, MediaType: "tv", Season: p(1), Episode: p(1), Reason: "explicit-delete",
	}); err != nil || !created {
		t.Fatalf("episode exclusion under a whole-work one = (created %v, err %v), want created", created, err)
	}
	if _, _, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{
		TMDBID: 8612, MediaType: "tv", Season: p(1), Reason: "half-scoped",
	}); err == nil {
		t.Fatal("season-only exclusion = nil, want a rejection")
	}
}
