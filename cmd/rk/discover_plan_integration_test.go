//go:build integration

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// TestAutoDiscoverRegionFromConfigIntegration against the
// real TMDB API: a sources.yaml discover: row with region=KR must reach
// /discover/tv?with_origin_country=KR and the stored candidates must be
// majority KR. The API key is read from TMDB_API_KEY by internal/discover and is
// never printed.
func TestAutoDiscoverRegionFromConfigIntegration(t *testing.T) {
	if os.Getenv("TMDB_API_KEY") == "" {
		t.Skip("TMDB_API_KEY is not set")
	}
	dir := writeDiscoverConfigDir(t, `discover:
  - source: tmdb
    region: KR
    limit: 20
`)

	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		sourcesPath: filepath.Join(dir, "sources.yaml"),
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	defer stack.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	discovery, err := stack.discover.DiscoverFunc(false)(ctx)
	if err != nil {
		t.Fatalf("discover with region from config: %v", err)
	}
	if discovery.New == 0 {
		t.Fatal("discovery stored no candidates")
	}

	titles, err := stack.store.ListTitlesByState(ctx, registry.StateDiscovered, 0)
	if err != nil {
		t.Fatalf("ListTitlesByState: %v", err)
	}
	if len(titles) != discovery.New {
		t.Errorf("stored titles = %d, round reported new = %d", len(titles), discovery.New)
	}
	counts := make(map[string]int, 4)
	for _, title := range titles {
		origin := ""
		if title.Origin != nil {
			origin = *title.Origin
		}
		counts[origin]++
		if title.DiscoveredFrom == nil || *title.DiscoveredFrom != "tmdb:discover:KR" {
			t.Errorf("title %d discovered_from = %v, want tmdb:discover:KR", title.TMDBID, title.DiscoveredFrom)
		}
	}
	t.Logf("tmdb discover KR from sources.yaml: new=%d origins=%v", discovery.New, counts)
	if counts["KR"] <= len(titles)/2 {
		t.Errorf("KR = %d of %d candidates, want a majority", counts["KR"], len(titles))
	}
}
