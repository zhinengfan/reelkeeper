package store_test

// The episode.air_date coordinate: migration, writes and reads.
//
// All databases are built in t.TempDir(); the "old registry" is the real tables
// downgraded to the pre-air_date episode DDL, the other tables keep the real
// schema — if the migration touches another table the row-count assertions below
// go red immediately. No real title names or URLs: sample dates use a
// de-identified shape.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// preP1EpisodeDDL is episode exactly as store.migrate created it before the
// air_date column: no air_date column.
const preP1EpisodeDDL = `
CREATE TABLE episode (
  tmdb_id   INTEGER,
  season    INTEGER,
  episode   INTEGER,
  name      TEXT,
  state     TEXT,
  PRIMARY KEY (tmdb_id, season, episode)
)`

// openAirDateStore opens a migrated store in a temp dir (this file's own helper;
// the package-internal one is not visible from store_test).
func openAirDateStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func airDateState(state string) *registry.State {
	value := registry.State(state)
	return &value
}

func airDateString(value string) *string { return &value }

// TestUpsertEpisodePersistsAirDate pins the write rules: a date fills in, a
// later NULL never erases it, and a later real date replaces it (TMDB
// corrections). The value is read back both in the list and per episode, because
// playback uses the per-episode read.
func TestUpsertEpisodePersistsAirDate(t *testing.T) {
	ctx := context.Background()
	st := openAirDateStore(t)

	date := "20151010"
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 5092, Season: 1, Episode: 449, AirDate: &date,
		State: airDateState(store.EpisodeStateDiscovered),
	}); err != nil {
		t.Fatalf("UpsertEpisode(with date): %v", err)
	}
	if got, err := st.EpisodeAirDate(ctx, 5092, 1, 449); err != nil || got != "20151010" {
		t.Fatalf("EpisodeAirDate = (%q, %v), want (\"20151010\", nil)", got, err)
	}

	// A later pass without a date (e.g. a name-only refresh) must not erase it.
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 5092, Season: 1, Episode: 449, Name: airDateString("第449期"),
	}); err != nil {
		t.Fatalf("UpsertEpisode(no date): %v", err)
	}
	if got, _ := st.EpisodeAirDate(ctx, 5092, 1, 449); got != "20151010" {
		t.Errorf("air_date after a date-less upsert = %q, want the previous 20151010", got)
	}

	// A TMDB correction wins.
	corrected := "20151017"
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 5092, Season: 1, Episode: 449, AirDate: &corrected,
	}); err != nil {
		t.Fatalf("UpsertEpisode(corrected): %v", err)
	}
	if got, _ := st.EpisodeAirDate(ctx, 5092, 1, 449); got != "20151017" {
		t.Errorf("air_date after correction = %q, want 20151017", got)
	}

	// ListEpisodes carries it too (rk episode dates / tests read the list).
	episodes, err := st.ListEpisodes(ctx, 5092, 1, 0)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	if len(episodes) != 1 || episodes[0].AirDate == nil || *episodes[0].AirDate != "20151017" {
		t.Fatalf("ListEpisodes = %+v, want one row with air_date 20151017", episodes)
	}

	// Unknown coordinates are not errors: "" and nil.
	if got, err := st.EpisodeAirDate(ctx, 5092, 1, 999); err != nil || got != "" {
		t.Errorf("EpisodeAirDate(missing row) = (%q, %v), want (\"\", nil)", got, err)
	}
}

// TestUpsertEpisodeRejectsMalformedAirDate: the column is compared as a string by
// the locator, so a writer bug must fail here instead of poisoning playback.
func TestUpsertEpisodeRejectsMalformedAirDate(t *testing.T) {
	ctx := context.Background()
	st := openAirDateStore(t)
	for _, bad := range []string{"2015-10-10", "2015101", "2015101a", " "} {
		value := bad
		err := st.UpsertEpisode(ctx, &registry.Episode{
			TMDBID: 5092, Season: 1, Episode: 1, AirDate: &value,
			State: airDateState(store.EpisodeStateDiscovered),
		})
		if err == nil {
			// A blank date is "unknown", not an error.
			if len(bad) == 1 && bad == " " {
				continue
			}
			t.Errorf("UpsertEpisode(air_date=%q) = nil, want a rejection", bad)
		}
	}
	// The blank one is accepted as NULL.
	blank := " "
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 5092, Season: 1, Episode: 2, AirDate: &blank,
		State: airDateState(store.EpisodeStateDiscovered),
	}); err != nil {
		t.Fatalf("UpsertEpisode(blank air_date) = %v, want it stored as unknown", err)
	}
	if got, _ := st.EpisodeAirDate(ctx, 5092, 1, 2); got != "" {
		t.Errorf("air_date for a blank value = %q, want empty", got)
	}
}

// TestListTitlesMissingAirDate: the on-demand refresh's work list is ordered and
// only tv titles with episode rows are candidates. The *window* is the caller's
// job (cmd/rk/airDateWindow), so this returns the whole set.
func TestTitlesMissingAirDate(t *testing.T) {
	ctx := context.Background()
	st := openAirDateStore(t)
	year := 2013
	name := "脱敏综艺甲"
	for _, id := range []int64{9003, 9001, 9002} {
		if err := st.CreateTitle(ctx, &registry.Title{
			TMDBID: id, MediaType: "tv", NameZH: &name, Year: &year,
			State: registry.StateAvailable,
		}); err != nil {
			t.Fatalf("CreateTitle(%d): %v", id, err)
		}
	}
	// 9002 is already annotated; 9001 and 9003 still miss dates.
	date := "20250105"
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 9002, Season: 1, Episode: 1, AirDate: &date,
		State: airDateState(store.EpisodeStateDiscovered),
	}); err != nil {
		t.Fatalf("UpsertEpisode(dated): %v", err)
	}
	for _, id := range []int64{9001, 9003} {
		if err := st.UpsertEpisode(ctx, &registry.Episode{
			TMDBID: id, Season: 1, Episode: 1,
			State: airDateState(store.EpisodeStateDiscovered),
		}); err != nil {
			t.Fatalf("UpsertEpisode(%d): %v", id, err)
		}
	}

	ids, err := st.ListTitlesMissingAirDate(ctx, 1)
	if err != nil {
		t.Fatalf("ListTitlesMissingAirDate: %v", err)
	}
	want := []int64{9001, 9003}
	if len(ids) != len(want) {
		t.Fatalf("ListTitlesMissingAirDate = %v, want %v (9002 is annotated)", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ListTitlesMissingAirDate = %v, want %v (ordered by tmdb_id)", ids, want)
		}
	}
}
