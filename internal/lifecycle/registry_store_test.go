package lifecycle

// The scheduling input of the favorites-first catch-up pass: one read-only query
// for the favorited tmdb_ids.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// TestFavoriteTitleIDs is the scheduling input: the catch-up pass must be able
// to put favorites first with one read-only query, and an unsynced, false or NULL
// flag must never look favorited.
func TestFavoriteTitleIDs(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "registry.db")
	if _, err := store.Open(dbPath); err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	aux, err := OpenRegistry(dbPath)
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	defer aux.Close()

	ctx := context.Background()
	favorited, notFavorited := true, false
	watched := 3
	for _, state := range []*registry.UserState{
		{TMDBID: 11, Favorited: &favorited},
		{TMDBID: 12, Favorited: &notFavorited, WatchedTo: &watched},
		{TMDBID: 13, WatchedTo: &watched}, // favorited never synced (NULL)
	} {
		if err := aux.PutUserState(ctx, state); err != nil {
			t.Fatalf("PutUserState(%d): %v", state.TMDBID, err)
		}
	}

	ids, err := aux.FavoriteTitleIDs(ctx)
	if err != nil {
		t.Fatalf("FavoriteTitleIDs: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("FavoriteTitleIDs = %v, want only 11", ids)
	}
	if _, ok := ids[11]; !ok {
		t.Errorf("favorited title 11 is missing from %v", ids)
	}
	if _, ok := ids[12]; ok {
		t.Errorf("explicitly not-favorited title 12 is in %v", ids)
	}
	if _, ok := ids[13]; ok {
		t.Errorf("title 13 has no favorited flag and must not count as favorited")
	}
}
