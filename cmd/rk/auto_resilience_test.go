package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// failingTMDB is an httptest TMDB that drops every connection (the production
// "request failed: EOF") and records the query of every request it received.
type failingTMDB struct {
	server *httptest.Server

	mu      sync.Mutex
	queries []string
}

func newFailingTMDB(t *testing.T) *failingTMDB {
	t.Helper()
	fake := &failingTMDB{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.queries = append(fake.queries, r.URL.Query().Get("query"))
		fake.mu.Unlock()

		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("httptest ResponseWriter cannot hijack; EOF cannot be simulated")
			return
		}
		connection, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack connection: %v", err)
			return
		}
		_ = connection.Close()
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// snapshot returns a copy of the queries received so far. Callers diff two
// snapshots to see what one round requested.
func (f *failingTMDB) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.queries...)
}

// uniqueQueries deduplicates a query snapshot. One title appears twice when the
// client retried its EOF.
func uniqueQueries(queries []string) []string {
	seen := make(map[string]struct{}, len(queries))
	out := make([]string, 0, len(queries))
	for _, query := range queries {
		if _, ok := seen[query]; ok {
			continue
		}
		seen[query] = struct{}{}
		out = append(out, query)
	}
	return out
}

// A permanent EOF is a real failure in round 1, but round 2
// must still request TMDB. An autoMatcher cache living on the
// autoStack made round 2 (and every round until a restart) skip the poisoned
// titles without a single request.
//
// The round boundary really has to hit the cache for this test to prove anything
// One Discovered title means both rounds select the same row
// (the advance cursor wraps after a single row), so a cache that survived the
// boundary would turn round 2 into a skip with zero requests. Turning the
// beginRound call in autoStack.Run into a no-op makes this test red; the
// rotation-over-a-backlog behaviour lives in the lifecycle/pipeline tests.
func TestAutoRoundsReRequestTitlesThatFailedInAnEarlierRound(t *testing.T) {
	env := newAutoTestEnv(t)
	// newAutoTestEnv clears TMDB_API_KEY so no auto test can reach the real API;
	// this test needs a key because it counts the requests its own stub receives.
	t.Setenv("TMDB_API_KEY", "test-key")
	env.seedDiscovered(t, -3001, "抖动剧A")

	fake := newFailingTMDB(t)
	stack, err := newAutoStack(&globalOptions{config: env.dir}, autoBuildOptions{
		sourcesPath: filepath.Join(env.dir, "sources.yaml"),
		tmdbBase:    fake.server.URL,
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	defer closeAutoStack(stack)

	ctx := context.Background()
	round1, err := stack.Run(ctx, pipeline.Options{MatchLimit: 20, AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if round1.Failed != 1 {
		t.Errorf("round 1 failed = %d, want 1 real TMDB failure", round1.Failed)
	}
	if round1.Skipped != 0 {
		t.Errorf("round 1 skipped = %d, want 0 (no failure happened before)", round1.Skipped)
	}
	afterRound1 := fake.snapshot()
	round1Queries := uniqueQueries(afterRound1)
	if len(round1Queries) != 1 {
		t.Fatalf("round 1 requested %d distinct titles, want the single seeded one (visited=%d deferred=%d)",
			len(round1Queries), round1.Visited, round1.Deferred)
	}
	round1Requests := len(afterRound1)

	round2, err := stack.Run(ctx, pipeline.Options{MatchLimit: 20, AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("round 2: %v", err)
	}
	if len(fake.snapshot()) <= round1Requests {
		t.Fatalf("round 2 sent no request (total %d, round 1 %d): the failure cache survived the round boundary",
			len(fake.snapshot()), round1Requests)
	}
	if round2.Skipped != 0 {
		t.Errorf("round 2 skipped = %d, want 0 (the cache must start empty every round)", round2.Skipped)
	}
	if round2.Failed != 1 {
		t.Errorf("round 2 failed = %d, want 1 real TMDB failure", round2.Failed)
	}
	round2Queries := uniqueQueries(fake.snapshot()[len(afterRound1):])
	if len(round2Queries) != 1 {
		t.Fatalf("round 2 requested %d distinct titles, want the single seeded one (visited=%d deferred=%d)",
			len(round2Queries), round2.Visited, round2.Deferred)
	}
	if round2Queries[0] != round1Queries[0] {
		t.Errorf("round 2 requested %q, want %q (one Discovered row wraps around, so only the round-scoped cache may skip it)",
			round2Queries[0], round1Queries[0])
	}
}

// The unit-level contract behind the round boundary: beginRound drops the cache,
// and a cached hit is recognisable as lifecycle.ErrMatchSkipped.
func TestAutoMatcherCacheIsScopedToOneRound(t *testing.T) {
	matcher := &autoMatcher{failed: map[int64]string{-42: "request failed: EOF"}}

	_, err := matcher.Match(context.Background(), &registry.Title{TMDBID: -42})
	if !errors.Is(err, lifecycle.ErrMatchSkipped) {
		t.Fatalf("cached Match error = %v, want ErrMatchSkipped", err)
	}

	matcher.beginRound()
	if len(matcher.failed) != 0 {
		t.Fatalf("after beginRound failed = %v, want an empty cache", matcher.failed)
	}
}
