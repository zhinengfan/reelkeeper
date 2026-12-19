//go:build integration

package match_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/match"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// The test reads TMDB_API_KEY from the environment.
func TestIntegrationTMDBFindsCrashLanding(t *testing.T) {
	if os.Getenv("TMDB_API_KEY") == "" {
		t.Skip("TMDB_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := tmdb.New(tmdb.Config{Language: "zh-CN", Timeout: 20 * time.Second})
	results, err := client.SearchTV(ctx, "爱的迫降", 2019)
	if err != nil {
		t.Fatalf("SearchTV: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("SearchTV returned no results for 爱的迫降")
	}

	found := false
	for _, result := range results {
		if result.ID == 94796 {
			found = true
			t.Logf("found 94796: name=%q original=%q year=%d origin=%v",
				result.Name, result.OriginalName, result.Year, result.Origin)
		}
	}
	if !found {
		t.Fatalf("TMDB id 94796 not in results: %+v", results)
	}

	best, confident := match.Match(ctx, "爱的迫降", 2019, results, nil)
	if best == nil || best.Result.ID != 94796 {
		t.Fatalf("Match best = %+v, want id 94796", best)
	}
	if !confident {
		t.Errorf("exact title+year not auto-accepted: score=%v", best.Score)
	}
}
