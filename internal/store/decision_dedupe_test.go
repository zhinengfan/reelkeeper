package store_test

// Acceptance tests: concurrent-write dedupe on decision_queue's dedupe_key.
//
// All databases are built in t.TempDir(); no real registry.db is connected to,
// and NAS / Docker are never touched.

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// subjectKey is the dedupe_key PushDecision computes for a no_match payload
// without a year (the fixtures here predate the year component). year=0 is the literal
// "no year" bucket, never a wildcard, so the migrated backlog and the Go side
// still agree.
func subjectKey(subject string) string {
	return "title=" + subject + "|media_type=tv|year=0"
}

// TestPushDecisionConcurrentWritersKeepOneRow: the concurrency probe
// (4 Store handles, 8 goroutines, one payload) must end with one
// row, and every writer must report that row's id.
//
// The race window between the lookup and the INSERT is short, so one round can
// pass by luck even when the index is missing (verified by mutating the index to
// non-unique: the failure appears in most rounds but not all). The race is
// therefore repeated over several subjects; a broken implementation has to win
// every single round to stay green.
func TestPushDecisionConcurrentWritersKeepOneRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	const (
		handles    = 4
		writers    = 8
		rounds     = 12
		backlogRow = 2080
	)

	stores := make([]*store.Store, 0, handles)
	for i := 0; i < handles; i++ {
		s, err := store.Open(path)
		if err != nil {
			t.Fatalf("open store handle %d: %v", i, err)
		}
		t.Cleanup(func() { _ = s.Close() })
		stores = append(stores, s)
	}
	ctx := context.Background()

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("raw handle: %v", err)
	}
	defer raw.Close()

	// Production-sized backlog, so a payload-scanning dedupe would be slow here
	// and an index-backed one is not.
	for i := 0; i < backlogRow; i++ {
		if _, err := stores[0].PushDecision(ctx, registry.KindNoMatch, map[string]any{
			"normalized": fmt.Sprintf("backlog-%04d", i),
			"media_type": "tv",
		}); err != nil {
			t.Fatalf("seed backlog row %d: %v", i, err)
		}
	}

	for round := 0; round < rounds; round++ {
		subject := fmt.Sprintf("信号 %02d", round)
		payload := map[string]any{"raw_title": subject, "normalized": subject, "media_type": "tv"}
		ids := make([]int64, writers)
		errs := make([]error, writers)
		start := make(chan struct{})
		var wait sync.WaitGroup
		for i := 0; i < writers; i++ {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				ids[index], errs[index] = stores[index%handles].PushDecision(ctx, registry.KindNoMatch, payload)
			}(i)
		}
		close(start)
		wait.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d writer %d: %v", round, i, err)
			}
			if ids[i] != ids[0] {
				t.Fatalf("round %d: writer %d got row %d, writer 0 got %d; all writers must report the same row",
					round, i, ids[i], ids[0])
			}
		}
		if got := countRowsWhere(t, raw, ctx,
			`SELECT COUNT(*) FROM decision_queue WHERE dedupe_key = ?`, subjectKey(subject)); got != 1 {
			t.Fatalf("round %d: rows for one subject = %d, want 1 after %d concurrent pushes",
				round, got, writers)
		}
	}
	if got := countRows(t, raw, ctx, "decision_queue"); got != backlogRow+rounds {
		t.Fatalf("decision_queue rows = %d, want %d (backlog + one row per raced subject)", got, backlogRow+rounds)
	}
}

// TestPushDecisionConcurrentWritersKeepOneRowPerSubject races several distinct
// subjects at once: every subject has its own group of writers, so the dedupe
// key must collapse each group onto one row while keeping subjects apart.
// TestPushDecisionConcurrentWritersKeepOneRow only races one subject and stays
// green when keys over-collapse (every subject landing on the same row); the
// distinct-id and per-subject pending-key assertions below turn that red, and a
// disabled dedupe turns the per-round row count red.
func TestPushDecisionConcurrentWritersKeepOneRowPerSubject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "per-subject.db")
	const (
		rounds   = 8
		subjects = 6
		writers  = 3
		handles  = 3
	)

	stores := make([]*store.Store, 0, handles)
	for i := 0; i < handles; i++ {
		s, err := store.Open(path)
		if err != nil {
			t.Fatalf("open store handle %d: %v", i, err)
		}
		t.Cleanup(func() { _ = s.Close() })
		stores = append(stores, s)
	}
	ctx := context.Background()

	winners := make([]int64, rounds*subjects)
	for round := 0; round < rounds; round++ {
		start := make(chan struct{})
		ids := make([]int64, subjects*writers)
		errs := make([]error, subjects*writers)
		var wait sync.WaitGroup
		for s := 0; s < subjects; s++ {
			subject := fmt.Sprintf("并发主体 %02d-%02d", round, s)
			payload := map[string]any{"raw_title": subject, "normalized": subject, "media_type": "tv"}
			for w := 0; w < writers; w++ {
				slot := s*writers + w
				wait.Add(1)
				go func(slot int, payload map[string]any) {
					defer wait.Done()
					<-start
					ids[slot], errs[slot] = stores[slot%handles].PushDecision(ctx, registry.KindNoMatch, payload)
				}(slot, payload)
			}
		}
		close(start)
		wait.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d writer %d: %v", round, i, err)
			}
		}
		for s := 0; s < subjects; s++ {
			for w := 1; w < writers; w++ {
				if ids[s*writers+w] != ids[s*writers] {
					t.Fatalf("round %d subject %d: writer %d got row %d, writer 0 got %d",
						round, s, w, ids[s*writers+w], ids[s*writers])
				}
			}
			winners[round*subjects+s] = ids[s*writers]
		}
		seen := make(map[int64]int, subjects)
		for s := 0; s < subjects; s++ {
			id := ids[s*writers]
			if prev, dup := seen[id]; dup {
				t.Fatalf("round %d: subjects %d and %d share row %d; distinct subjects must keep distinct rows",
					round, prev, s, id)
			}
			seen[id] = s
		}
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("raw handle: %v", err)
	}
	defer raw.Close()

	pending := pendingIDsByDedupeKey(t, raw, ctx)
	if len(pending) != rounds*subjects {
		t.Fatalf("pending dedupe keys = %d, want %d (one per raced subject)", len(pending), rounds*subjects)
	}
	for round := 0; round < rounds; round++ {
		for s := 0; s < subjects; s++ {
			subject := fmt.Sprintf("并发主体 %02d-%02d", round, s)
			id, ok := pending[subjectKey(subject)]
			if !ok {
				t.Fatalf("round %d subject %d: no pending row with key %q", round, s, subjectKey(subject))
			}
			if id != winners[round*subjects+s] {
				t.Fatalf("round %d subject %d: pending row %d, writers reported %d",
					round, s, id, winners[round*subjects+s])
			}
		}
	}
	if got := countRows(t, raw, ctx, "decision_queue"); got != rounds*subjects {
		t.Fatalf("decision_queue rows = %d, want %d (one row per raced subject)", got, rounds*subjects)
	}
}

// countRowsWhere runs one counting query. Kept separate from countRows (which
// takes a table name) because the dedupe assertions need a WHERE clause.
func countRowsWhere(t *testing.T, db *sql.DB, ctx context.Context, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return count
}

// pendingIDsByDedupeKey maps dedupe_key -> id for every pending row.
func pendingIDsByDedupeKey(t *testing.T, db *sql.DB, ctx context.Context) map[string]int64 {
	t.Helper()
	rows, err := db.QueryContext(ctx, `
SELECT dedupe_key, id FROM decision_queue WHERE resolved_at IS NULL`)
	if err != nil {
		t.Fatalf("read pending dedupe keys: %v", err)
	}
	defer rows.Close()

	ids := make(map[string]int64)
	for rows.Next() {
		var (
			key string
			id  int64
		)
		if err := rows.Scan(&key, &id); err != nil {
			t.Fatalf("read pending dedupe keys: scan: %v", err)
		}
		if existing, dup := ids[key]; dup {
			t.Fatalf("dedupe_key %q is still pending twice (%d and %d)", key, existing, id)
		}
		ids[key] = id
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read pending dedupe keys: %v", err)
	}
	return ids
}
