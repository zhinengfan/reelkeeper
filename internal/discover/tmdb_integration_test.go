//go:build integration

package discover_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/discover"
)

// TestIntegrationTMDBPull (tmdb half). The key is read
// from TMDB_API_KEY by NewTMDB and never appears in the source or the output.
func TestIntegrationTMDBPull(t *testing.T) {
	if os.Getenv("TMDB_API_KEY") == "" {
		t.Skip("TMDB_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	source := discover.NewTMDB(discover.TMDBConfig{})
	candidates, err := source.Pull(ctx, discover.Options{Limit: 5})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) == 0 {
		t.Fatal("Pull returned no candidates from trending")
	}
	for i, candidate := range candidates {
		if candidate.Title == "" || candidate.ExternalID == "" {
			t.Errorf("candidate %d has an empty title/id: %+v", i, candidate)
		}
		if candidate.Source != "tmdb" {
			t.Errorf("candidate %d source = %q", i, candidate.Source)
		}
		t.Logf("tmdb trending[%d]: title=%q id=%s year=%d origin=%q score=%.1f remark=%q",
			i, candidate.Title, candidate.ExternalID, candidate.Year,
			candidate.Origin, candidate.Score, candidate.Remark)
	}
}

// TestIntegrationTMDBDiscoverRegion checks the discover endpoint with an
// origin-country filter.
func TestIntegrationTMDBDiscoverRegion(t *testing.T) {
	if os.Getenv("TMDB_API_KEY") == "" {
		t.Skip("TMDB_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	source := discover.NewTMDB(discover.TMDBConfig{})
	candidates, err := source.Pull(ctx, discover.Options{Limit: 3, Region: "KR"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) == 0 {
		t.Fatal("Pull returned no candidates for with_origin_country=KR")
	}
	for i, candidate := range candidates {
		if candidate.Origin != "KR" {
			t.Errorf("candidate %d origin = %q, want KR", i, candidate.Origin)
		}
		t.Logf("tmdb discover KR[%d]: title=%q id=%s year=%d",
			i, candidate.Title, candidate.ExternalID, candidate.Year)
	}
}
