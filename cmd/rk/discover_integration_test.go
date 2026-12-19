//go:build integration

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// decodeDiscoverIntegrationPull decodes one --json pull document.
func decodeDiscoverIntegrationPull(t *testing.T, stdout string) discoverPullResult {
	t.Helper()
	var result discoverPullResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode JSON %q: %v", stdout, err)
	}
	return result
}

// TestDiscoverPullBangumiIntegration: the Bangumi half —
// `rk discover pull --source bangumi --limit 5` must write real rows.
func TestDiscoverPullBangumiIntegration(t *testing.T) {
	dir := t.TempDir()
	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "bangumi",
		"--tag", "rank", "--limit", "5", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("live bangumi pull: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverIntegrationPull(t, stdout)
	if result.Pulled < 5 || result.New < 5 {
		t.Errorf("result = pulled %d new %d, want >= 5/5", result.Pulled, result.New)
	}
	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) < 5 {
		t.Fatalf("titles = %d, want >= 5", len(titles))
	}
	for _, title := range titles {
		if title.State != registry.StateDiscovered {
			t.Errorf("title %d state = %s, want Discovered", title.TMDBID, title.State)
		}
		if title.TMDBID >= 0 {
			t.Errorf("title %d is not a temporary negative ID", title.TMDBID)
		}
	}
	t.Logf("bangumi: pulled=%d new=%d titles=%d", result.Pulled, result.New, len(titles))
}

// TestDiscoverPullMikanIntegration: the Mikan half.
func TestDiscoverPullMikanIntegration(t *testing.T) {
	if os.Getenv("MIKAN_BASE") == "" {
		t.Skip("MIKAN_BASE is not set")
	}
	dir := t.TempDir()
	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "mikan",
		"--limit", "5", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("live mikan pull: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverIntegrationPull(t, stdout)
	if result.Pulled < 5 || result.New < 5 {
		t.Errorf("result = pulled %d new %d, want >= 5/5", result.Pulled, result.New)
	}
	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) < 5 {
		t.Fatalf("titles = %d, want >= 5", len(titles))
	}
	for _, title := range titles {
		if title.DiscoveredFrom == nil || *title.DiscoveredFrom != "mikan:classic" {
			t.Errorf("title %d discovered_from = %v, want mikan:classic", title.TMDBID, title.DiscoveredFrom)
		}
	}
	t.Logf("mikan: pulled=%d new=%d titles=%d", result.Pulled, result.New, len(titles))
}

// TestDiscoverPullAllIntegration: `--source all --limit 5`
// must complete. Douban/TMDB may fail for environmental reasons (403 rate
// limit, missing TMDB_API_KEY); Bangumi and Mikan must still land rows and every
// failure must be explainable.
func TestDiscoverPullAllIntegration(t *testing.T) {
	if os.Getenv("MIKAN_BASE") == "" {
		t.Skip("MIKAN_BASE is not set")
	}
	dir := t.TempDir()
	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "all",
		"--limit", "5", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("live all-mode pull: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverIntegrationPull(t, stdout)
	for _, failure := range result.Errors {
		switch failure.Source {
		case discoverSourceDouban, discoverSourceTMDB:
			// Environmental (rate limit / missing key) is acceptable; anything
			// else means a source we control is broken.
		default:
			t.Errorf("unexpected source failure: %s: %s", failure.Source, failure.Error)
		}
		if strings.TrimSpace(failure.Error) == "" {
			t.Errorf("source %s failed with an empty error", failure.Source)
		}
		t.Logf("all: source %s failed (explainable): %s", failure.Source, failure.Error)
	}
	if result.New < 2 {
		t.Fatalf("result = pulled %d new %d errors=%d, want Bangumi + Mikan rows",
			result.Pulled, result.New, len(result.Errors))
	}
	titles := discoverCLIStoredTitles(t, dir)
	var bangumi, mikan int
	for _, title := range titles {
		if title.DiscoveredFrom == nil {
			continue
		}
		if strings.HasPrefix(*title.DiscoveredFrom, "bangumi:") {
			bangumi++
		}
		if strings.HasPrefix(*title.DiscoveredFrom, "mikan:") {
			mikan++
		}
	}
	if bangumi == 0 || mikan == 0 {
		t.Errorf("rows: bangumi=%d mikan=%d, want both sources represented", bangumi, mikan)
	}
	t.Logf("all: pulled=%d new=%d titles=%d (bangumi=%d mikan=%d) errors=%d",
		result.Pulled, result.New, len(titles), bangumi, mikan, len(result.Errors))
}
