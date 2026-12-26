package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

func TestMetadataUsesTheRequestedSeasonAndCachesMissingDates(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/tv/25/season/2" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"season_number":2,"episodes":[{"episode_number":1,"air_date":"2020-02-03"},{"episode_number":2}]}`))
	}))
	defer srv.Close()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateTitle(ctx, &registry.Title{TMDBID: 25, MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	if got := seasonDates(st, tmdb.Config{BaseURL: srv.URL})(ctx, 25, 2); got != "tmdb_key_missing" {
		t.Fatal(got)
	}
	refresh := seasonDates(st, tmdb.Config{BaseURL: srv.URL, APIKey: "test-only"})
	for i := 0; i < 2; i++ {
		if got := refresh(ctx, 25, 2); got != "tmdb_no_date" {
			t.Fatal(got)
		}
	}
	got, err := st.EpisodeAirDate(ctx, 25, 2, 1)
	if err != nil || got != "20200203" || calls.Load() != 1 {
		t.Fatalf("date=%q calls=%d err=%v", got, calls.Load(), err)
	}
}
