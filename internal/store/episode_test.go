package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// openEpisodeStore opens a migrated store in a temp dir.
func openEpisodeStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func episodeStateOf(state string) *registry.State {
	value := registry.State(state)
	return &value
}

func stringRef(value string) *string { return &value }

// TestUpsertEpisodeFillsTheDeadTable at the store layer:
// before episode backfill existed the episode table was never written. Upserting the TMDB list
// must create one row per episode with the TMDB name, and a second round must
// refresh names without touching the state.
func TestUpsertEpisodeFillsTheDeadTable(t *testing.T) {
	ctx := context.Background()
	st := openEpisodeStore(t)

	episodes := []registry.Episode{
		{TMDBID: 136283, Season: 1, Episode: 1, Name: stringRef("霸凌"), State: episodeStateOf(EpisodeStateDiscovered)},
		{TMDBID: 136283, Season: 1, Episode: 2, Name: stringRef("复仇"), State: episodeStateOf(EpisodeStateDiscovered)},
		{TMDBID: 136283, Season: 1, Episode: 16, Name: stringRef(""), State: episodeStateOf(EpisodeStateDiscovered)},
	}
	for i := range episodes {
		if err := st.UpsertEpisode(ctx, &episodes[i]); err != nil {
			t.Fatalf("UpsertEpisode(%d): %v", episodes[i].Episode, err)
		}
	}

	rows, err := st.ListEpisodes(ctx, 136283, 1, 0)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("episodes = %d, want 3", len(rows))
	}
	if rows[0].Episode != 1 || rows[0].Name == nil || *rows[0].Name != "霸凌" {
		t.Errorf("episode 1 = %+v, want name 霸凌", rows[0])
	}
	if rows[0].State == nil || *rows[0].State != registry.State(EpisodeStateDiscovered) {
		t.Errorf("episode 1 state = %v, want %q", rows[0].State, EpisodeStateDiscovered)
	}
	if rows[2].Episode != 16 || rows[2].Name != nil {
		t.Errorf("episode 16 = %+v, want an empty name stored as NULL", rows[2])
	}

	// A second round of the same list must not resurrect an old state or
	// duplicate a row.
	if err := st.AdvanceEpisodeState(ctx, 136283, 1, 1, EpisodeStateMaterialized); err != nil {
		t.Fatalf("AdvanceEpisodeState: %v", err)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 136283, Season: 1, Episode: 1,
		Name: stringRef("霸凌（新）"), State: episodeStateOf(EpisodeStateDiscovered),
	}); err != nil {
		t.Fatalf("UpsertEpisode again: %v", err)
	}
	rows, err = st.ListEpisodes(ctx, 136283, 1, 0)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("episodes after re-upsert = %d, want 3", len(rows))
	}
	if rows[0].State == nil || *rows[0].State != registry.State(EpisodeStateMaterialized) {
		t.Errorf("episode 1 state = %v, want it to stay materialized", rows[0].State)
	}
	if rows[0].Name == nil || *rows[0].Name != "霸凌（新）" {
		t.Errorf("episode 1 name = %v, want the refreshed name", rows[0].Name)
	}
}

// TestAdvanceEpisodeStateIsForwardOnly pins the guarded transitions: a re-run of
// the source step must never downgrade an episode that already has a file, and
// `missing` may be replaced by real progress.
func TestAdvanceEpisodeStateIsForwardOnly(t *testing.T) {
	ctx := context.Background()
	st := openEpisodeStore(t)
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 7, Season: 1, Episode: 1, State: episodeStateOf(EpisodeStateDiscovered),
	}); err != nil {
		t.Fatalf("UpsertEpisode: %v", err)
	}

	steps := []struct {
		target string
		want   string
	}{
		{EpisodeStateSourced, EpisodeStateSourced},
		{EpisodeStateDiscovered, EpisodeStateSourced}, // no downgrade
		{EpisodeStateMissing, EpisodeStateSourced},    // missing never erases progress
		{EpisodeStateMaterialized, EpisodeStateMaterialized},
		{EpisodeStateSourced, EpisodeStateMaterialized}, // no downgrade
		{EpisodeStateMissing, EpisodeStateMaterialized}, // still no downgrade
	}
	for _, step := range steps {
		if err := st.AdvanceEpisodeState(ctx, 7, 1, 1, step.target); err != nil {
			t.Fatalf("AdvanceEpisodeState(%q): %v", step.target, err)
		}
		rows, err := st.ListEpisodes(ctx, 7, 1, 0)
		if err != nil {
			t.Fatalf("ListEpisodes: %v", err)
		}
		if len(rows) != 1 || rows[0].State == nil || string(*rows[0].State) != step.want {
			t.Fatalf("after %q: rows = %+v, want state %q", step.target, rows, step.want)
		}
	}

	// missing may replace discovered: that is how a round records "no site has
	// this episode".
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 7, Season: 1, Episode: 2, State: episodeStateOf(EpisodeStateDiscovered),
	}); err != nil {
		t.Fatalf("UpsertEpisode ep2: %v", err)
	}
	if err := st.AdvanceEpisodeState(ctx, 7, 1, 2, EpisodeStateMissing); err != nil {
		t.Fatalf("AdvanceEpisodeState(missing): %v", err)
	}
	if err := st.AdvanceEpisodeState(ctx, 7, 1, 2, EpisodeStateSourced); err != nil {
		t.Fatalf("AdvanceEpisodeState(sourced): %v", err)
	}
	rows, err := st.ListEpisodes(ctx, 7, 1, 0)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	if rows[1].State == nil || string(*rows[1].State) != EpisodeStateSourced {
		t.Fatalf("episode 2 state = %v, want %q", rows[1].State, EpisodeStateSourced)
	}

	// Unknown state names and unknown episodes are loud.
	if err := st.AdvanceEpisodeState(ctx, 7, 1, 1, "watched"); err == nil {
		t.Error("AdvanceEpisodeState(watched) accepted an unknown state")
	}
	if err := st.AdvanceEpisodeState(ctx, 7, 1, 99, EpisodeStateSourced); !errors.Is(err, ErrNotFound) {
		t.Errorf("AdvanceEpisodeState(missing row) = %v, want ErrNotFound", err)
	}
}

func TestUpsertEpisodeValidatesCoordinates(t *testing.T) {
	st := openEpisodeStore(t)
	ctx := context.Background()
	for _, episode := range []registry.Episode{
		{TMDBID: 0, Season: 1, Episode: 1},
		{TMDBID: 1, Season: 0, Episode: 1},
		{TMDBID: 1, Season: 1, Episode: 0},
	} {
		candidate := episode
		if err := st.UpsertEpisode(ctx, &candidate); err == nil {
			t.Errorf("UpsertEpisode(%+v) accepted invalid coordinates", candidate)
		}
	}
	if err := st.UpsertEpisode(ctx, nil); err == nil {
		t.Error("UpsertEpisode(nil) accepted")
	}
}
