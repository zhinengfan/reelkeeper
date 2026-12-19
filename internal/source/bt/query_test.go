package bt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// queryStub answers Prowlarr searches per query and records what it was asked.
type queryStub struct {
	mu       sync.Mutex
	queries  []string
	answers  map[string][]map[string]any
	failures map[string]int // query -> HTTP status
}

func newQueryStub(t *testing.T, answers map[string][]map[string]any, failures map[string]int) (*queryStub, *ProwlarrClient) {
	t.Helper()
	stub := &queryStub{answers: answers, failures: failures}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/search" {
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query().Get("query")
		stub.mu.Lock()
		stub.queries = append(stub.queries, query)
		stub.mu.Unlock()
		if status, fail := failures[query]; fail {
			w.WriteHeader(status)
			return
		}
		payload, ok := answers[query]
		if !ok {
			payload = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			t.Errorf("encode stub answer: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewProwlarr(ProwlarrConfig{URL: server.URL, APIKey: "key"})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	return stub, client
}

func (s *queryStub) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.queries...)
}

func stubRelease(magnetOrGUID, title, indexer string) map[string]any {
	return map[string]any{
		"guid":     magnetOrGUID,
		"title":    title,
		"size":     int64(3) << 30,
		"seeders":  10,
		"indexer":  indexer,
		"protocol": "torrent",
	}
}

// TestSearchQueriesMergesAndDedupes is the contract: one search per trusted
// name, one merged list, and the same torrent found twice is one candidate.
func TestSearchQueriesMergesAndDedupes(t *testing.T) {
	first := stubRelease("magnet:?xt=urn:btih:1111111111111111111111111111111111111111",
		"The.Untamed.2019.S01.1080p.WEB-DL", "idx-a")
	second := stubRelease("magnet:?xt=urn:btih:2222222222222222222222222222222222222222",
		"The.Untamed.2019.S01E02.1080p.WEB-DL", "idx-a")
	// Same torrent as first but reported by a second indexer under a different
	// magnet spelling: the infohash still says "duplicate".
	firstAgain := stubRelease("magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=x",
		"The.Untamed.S01.1080p", "idx-b")
	// No magnet at all: dedupe falls back to (normalized title, indexer).
	noMagnet := stubRelease("", "Chen.Qing.Ling.2019.S01.720p.WEB-DL", "idx-c")
	noMagnetAgain := stubRelease("", "Chen Qing Ling 2019 S01 720p WEB-DL", "idx-c")

	stub, client := newQueryStub(t, map[string][]map[string]any{
		"陈情令":         {noMagnet},
		"The Untamed": {first, second, firstAgain},
		"The.Untamed": {noMagnetAgain},
	}, nil)

	releases, failures := client.SearchQueries(context.Background(),
		[]string{"陈情令", "The Untamed", "The.Untamed", "陈情令"}, []int{5000}, nil)
	if len(failures) != 0 {
		t.Fatalf("failures = %v, want none", failures)
	}
	if got := stub.seen(); len(got) != 3 {
		t.Fatalf("queries = %v, want 3 (duplicate query dropped)", got)
	}
	if len(releases) != 3 {
		t.Fatalf("releases = %d (%v), want 3 merged candidates", len(releases), titles(releases))
	}
	if got := titles(releases); got[0] != "Chen.Qing.Ling.2019.S01.720p.WEB-DL" ||
		got[1] != "The.Untamed.2019.S01.1080p.WEB-DL" ||
		got[2] != "The.Untamed.2019.S01E02.1080p.WEB-DL" {
		t.Fatalf("merged order = %v, want the primary query's hits first", got)
	}
}

// TestSearchQueriesKeepsDistinctKnownHashes is the merge-boundary regression: two
// *different* known infohashes that share a release name and indexer are two
// torrents (a repack, a remux vs a re-encode), so the fallback must survive. The
// name key may only stand in for a hash that cannot be determined.
func TestSearchQueriesKeepsDistinctKnownHashes(t *testing.T) {
	first := stubRelease("magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"Show.S01.1080p.WEB-DL", "idx-a")
	repack := stubRelease("magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"Show.S01.1080p.WEB-DL", "idx-a")
	proxy := map[string]any{
		"title":       "Show.S01.1080p.WEB-DL",
		"size":        int64(3) << 30,
		"seeders":     7,
		"indexer":     "idx-a",
		"protocol":    "torrent",
		"downloadUrl": "https://indexer.example/download/1",
	}
	stub, client := newQueryStub(t, map[string][]map[string]any{
		"Show":       {first, repack},
		"Show (alt)": {proxy, first, repack},
	}, nil)

	releases, failures := client.SearchQueries(context.Background(),
		[]string{"Show", "Show (alt)"}, []int{5000}, nil)
	if len(failures) != 0 {
		t.Fatalf("failures = %v, want none", failures)
	}
	if len(releases) != 3 || releases[2].DownloadURL != proxy["downloadUrl"] || releases[2].MagnetURL != "" {
		t.Fatalf("want both distinct hashes and the unverified proxy: %+v", releases)
	}
	if got := releases; len(got[0].MagnetURL) == 0 || got[0].MagnetURL == got[1].MagnetURL {
		t.Fatalf("releases = %v, want two different known hashes", titles(got))
	}
	if got := stub.seen(); len(got) != 2 {
		t.Fatalf("queries = %v, want both searched", got)
	}
}

// TestSearchQueriesDedupesHashlessByTitleIndexer keeps the degraded path honest:
// when no hash can be determined, the same (title, indexer) pair is one
// candidate, so a proxy-only indexer answer cannot flood the table.
func TestSearchQueriesDedupesHashlessByTitleIndexer(t *testing.T) {
	first := map[string]any{
		"title":       "Show.S01.1080p.WEB-DL",
		"size":        int64(3) << 30,
		"seeders":     7,
		"indexer":     "idx-a",
		"protocol":    "torrent",
		"downloadUrl": "https://indexer.example/download/1",
	}
	second := map[string]any{
		"title":       "Show S01 1080p WEB-DL",
		"size":        int64(3) << 30,
		"seeders":     7,
		"indexer":     "idx-a",
		"protocol":    "torrent",
		"downloadUrl": "https://indexer.example/download/1",
	}
	differentIndexer := map[string]any{
		"title":       "Show.S01.1080p.WEB-DL",
		"size":        int64(3) << 30,
		"seeders":     7,
		"indexer":     "idx-b",
		"protocol":    "torrent",
		"downloadUrl": "https://indexer.example/download/2",
	}
	_, client := newQueryStub(t, map[string][]map[string]any{
		"Show": {first, second, differentIndexer},
	}, nil)

	releases, failures := client.SearchQueries(context.Background(), []string{"Show"}, []int{5000}, nil)
	if len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if len(releases) != 2 {
		t.Fatalf("releases = %d, want one per (title, indexer)", len(releases))
	}
}

// TestSearchQueriesToleratesPartialFailure keeps one broken indexer query from
// failing the whole fetch, and still reports every failure to the caller.
func TestSearchQueriesToleratesPartialFailure(t *testing.T) {
	release := stubRelease("magnet:?xt=urn:btih:3333333333333333333333333333333333333333",
		"The.Untamed.2019.S01.1080p.WEB-DL", "idx-a")
	stub, client := newQueryStub(t, map[string][]map[string]any{
		"The Untamed": {release},
	}, map[string]int{"陈情令": http.StatusBadGateway})

	releases, failures := client.SearchQueries(context.Background(),
		[]string{"陈情令", "The Untamed"}, []int{5000}, nil)
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "陈情令") {
		t.Fatalf("failures = %v, want the failing query reported", failures)
	}
	if len(releases) != 1 {
		t.Fatalf("releases = %d, want the surviving query's hit", len(releases))
	}
	if got := stub.seen(); len(got) != 2 {
		t.Fatalf("queries = %v, want both attempted", got)
	}
}

// TestSearchQueriesAllFailed exercises the caller's "no query worked" branch.
func TestSearchQueriesAllFailed(t *testing.T) {
	_, client := newQueryStub(t, nil, map[string]int{
		"陈情令":         http.StatusBadGateway,
		"The Untamed": http.StatusServiceUnavailable,
	})
	releases, failures := client.SearchQueries(context.Background(),
		[]string{"陈情令", "The Untamed"}, []int{5000}, nil)
	if len(releases) != 0 || len(failures) != 2 {
		t.Fatalf("releases = %d, failures = %v, want 0 and 2", len(releases), failures)
	}
}

// TestNormalizeQueries keeps the query budget honest: the primary term stays
// first and no fetch may fan out into unbounded indexer traffic.
func TestNormalizeQueries(t *testing.T) {
	queries := normalizeQueries([]string{"", " 陈情令 ", "陈情令", "A", "B", "C", "D", "E"})
	if len(queries) != MaxQueries {
		t.Fatalf("queries = %v, want %d entries", queries, MaxQueries)
	}
	if queries[0] != "陈情令" || queries[1] != "A" {
		t.Fatalf("queries = %v, want the caller's order preserved after trimming", queries)
	}
}

func titles(releases []Release) []string {
	names := make([]string, 0, len(releases))
	for _, release := range releases {
		names = append(names, release.Title)
	}
	return names
}

func TestSearchQueriesDedupesAliasOfKnownHash(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)
	_, client := newQueryStub(t, map[string][]map[string]any{
		"Show": {
			stubRelease(magnet, "Show", "A"),
			stubRelease(magnet, "Other spelling", "B"),
			stubRelease("", "Other spelling", "B"),
		},
	}, nil)
	releases, failures := client.SearchQueries(context.Background(), []string{"Show"}, nil, nil)
	if len(failures) != 0 || len(releases) != 1 || releases[0].MagnetURL != magnet {
		t.Fatalf("merged releases = %v, errors = %v, want one magnet", titles(releases), failures)
	}
}

func TestProxyMetadataSurvivesMatchingMagnetTitle(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)
	proxy := stubRelease("", "Show", "A")
	proxy["downloadUrl"] = "https://indexer.example/download/42"
	_, client := newQueryStub(t, map[string][]map[string]any{
		"Show": {stubRelease(magnet, "Show", "A"), stubRelease("", "Show", "A"), proxy},
	}, nil)
	releases, failures := client.SearchQueries(context.Background(), []string{"Show"}, nil, nil)
	if len(failures) != 0 || len(releases) != 2 || releases[1].DownloadURL == "" || releases[0].DownloadURL != "" {
		t.Fatalf("separate, unverified manifest lost or grafted onto another hash: %+v %v", releases, failures)
	}
}
