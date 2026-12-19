package store_test

// Acceptance tests: PushDecision dedupe + decision_queue backlog pruning.
//
// Everything runs on a temporary SQLite under t.TempDir(); it never connects to a real registry.db.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// ptrInt64 / ptrInt / ptrString build the nullable fixture fields.
func ptrInt64(value int64) *int64    { return &value }
func ptrInt(value int) *int          { return &value }
func ptrString(value string) *string { return &value }

// countPendingDecisions counts unresolved rows of kind ("" = every kind).
func countPendingDecisions(t *testing.T, s *store.Store, ctx context.Context, kind string) int {
	t.Helper()
	decisions, err := s.PullDecisions(ctx, kind, 0)
	if err != nil {
		t.Fatalf("PullDecisions(%q): %v", kind, err)
	}
	return len(decisions)
}

// countRows returns SELECT COUNT(*) for one table through a second connection.
// Used to prove prune only ever writes decision_queue.
func countRows(t *testing.T, db *sql.DB, ctx context.Context, table string) int64 {
	t.Helper()
	var count int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

// TestPushDecisionDedupesIdenticalNoMatchPayload:
// the same no_match payload pushed 100 times must leave exactly one row, and
// every push must report that same row's id (that is what `rk match run` uses
// as Outcome.QueueID).
func TestPushDecisionDedupesIdenticalNoMatchPayload(t *testing.T) {
	s, ctx := newStore(t)

	payload := map[string]any{
		"normalized": "signal",
		"raw_title":  "Signal",
		"media_type": "tv",
		"year":       2016,
	}
	firstID, err := s.PushDecision(ctx, registry.KindNoMatch, payload)
	if err != nil {
		t.Fatalf("first push: %v", err)
	}
	for i := 0; i < 99; i++ {
		id, err := s.PushDecision(ctx, registry.KindNoMatch, payload)
		if err != nil {
			t.Fatalf("push #%d: %v", i+2, err)
		}
		if id != firstID {
			t.Fatalf("push #%d returned id %d, want the existing row %d", i+2, id, firstID)
		}
	}

	if got := countPendingDecisions(t, s, ctx, registry.KindNoMatch); got != 1 {
		t.Fatalf("pending no_match rows = %d, want 1 after 100 identical pushes", got)
	}
}

// TestPushDecisionKeepsDistinctBusinessSubjects: different
// subjects each get their own row, including the media_type half of the key.
func TestPushDecisionKeepsDistinctBusinessSubjects(t *testing.T) {
	s, ctx := newStore(t)

	payloads := []map[string]any{
		{"normalized": "signal", "media_type": "tv"},
		{"normalized": "signal", "media_type": "movie"},
		{"normalized": "reply 1988", "media_type": "tv"},
	}
	ids := make([]int64, 0, len(payloads))
	for _, payload := range payloads {
		id, err := s.PushDecision(ctx, registry.KindNoMatch, payload)
		if err != nil {
			t.Fatalf("push %v: %v", payload, err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 3 || ids[0] == ids[1] || ids[1] == ids[2] || ids[0] == ids[2] {
		t.Fatalf("ids = %v, want three distinct rows", ids)
	}

	// Re-pushing an existing subject still does not add a row.
	if _, err := s.PushDecision(ctx, registry.KindNoMatch, payloads[0]); err != nil {
		t.Fatalf("re-push: %v", err)
	}
	if got := countPendingDecisions(t, s, ctx, registry.KindNoMatch); got != 3 {
		t.Fatalf("pending no_match rows = %d, want 3", got)
	}
}

// TestPushDecisionInsertsAfterPreviousResolved: resolving
// (or ignoring) a row must never permanently silence its subject.
func TestPushDecisionInsertsAfterPreviousResolved(t *testing.T) {
	s, ctx, path := newStoreAt(t)

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("direct open: %v", err)
	}
	defer raw.Close()

	payload := map[string]any{"normalized": "signal", "media_type": "tv"}
	first, err := s.PushDecision(ctx, registry.KindNoMatch, payload)
	if err != nil {
		t.Fatalf("first push: %v", err)
	}
	if err := s.ResolveDecision(ctx, first, `{"action":"ignore"}`); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	second, err := s.PushDecision(ctx, registry.KindNoMatch, payload)
	if err != nil {
		t.Fatalf("push after resolve: %v", err)
	}
	if second == first {
		t.Fatalf("push after resolve returned the resolved row %d, want a new row", first)
	}
	if got := countPendingDecisions(t, s, ctx, registry.KindNoMatch); got != 1 {
		t.Fatalf("pending no_match rows = %d, want 1 (only the new row)", got)
	}
	if got := countRows(t, raw, ctx, "decision_queue"); got != 2 {
		t.Fatalf("decision_queue rows = %d, want 2 (the resolved row is kept as history)", got)
	}
}

// TestDecisionBusinessKeyPerKind documents, case by case, which payload fields
// make up the business subject of every kind.
func TestDecisionBusinessKeyPerKind(t *testing.T) {
	cases := []struct {
		name     string
		kind     string
		first    any
		second   any
		distinct bool
		note     string
	}{
		{
			name: "no_match same normalized title and media_type", kind: registry.KindNoMatch,
			first:    map[string]any{"normalized": "signal", "media_type": "tv"},
			second:   map[string]any{"normalized": "  SIGNAL ", "media_type": "tv", "candidates": []any{}},
			distinct: false,
			note:     "候选不同、主语相同 → 同一行",
		},
		{
			name: "no_match falls back to raw_title", kind: registry.KindNoMatch,
			first:    map[string]any{"raw_title": "信号", "media_type": "tv", "year": 2016},
			second:   map[string]any{"raw_title": "信号", "media_type": "tv", "year": 2016, "candidates": []any{}},
			distinct: false,
			note:     "normalized 缺失时用 raw_title",
		},
		{
			// 信号/2016 and 信号/2018 are two different works
			// (the project hit this with 黑暗荣耀 2022 vs 2024). Before the year
			// component the year was not in the key, so the second work reused the first row
			// and its candidate list was lost.
			name: "no_match same title different year is two subjects", kind: registry.KindNoMatch,
			first:    map[string]any{"raw_title": "信号", "media_type": "tv", "year": 2016},
			second:   map[string]any{"raw_title": "信号", "media_type": "tv", "year": 2018},
			distinct: true,
			note:     "同名不同年 = 两部作品，必须各占一行",
		},
		{
			// Missing year is its own bucket, never a wildcard for "any year"
			// (the same convention as internal/discover.TitleKey).
			name: "no_match missing year is not a wildcard", kind: registry.KindNoMatch,
			first:    map[string]any{"raw_title": "信号", "media_type": "tv"},
			second:   map[string]any{"raw_title": "信号", "media_type": "tv", "year": 2016},
			distinct: true,
			note:     "year 缺失（0）按独立桶处理，吞掉 2016 那条就是丢数据",
		},
		{
			name: "no_match falls back to name", kind: registry.KindNoMatch,
			first:    map[string]any{"name": "信号", "media_type": "tv", "reason": "engine"},
			second:   map[string]any{"name": "信号", "media_type": "tv", "engine_note": "other"},
			distinct: false,
			note:     "lifecycle 生产的负载只有 name",
		},
		{
			name: "match_ambiguous keyed the same way", kind: registry.KindMatchAmbiguous,
			first:    map[string]any{"normalized": "signal", "media_type": "tv"},
			second:   map[string]any{"normalized": "signal", "media_type": "tv"},
			distinct: false,
			note:     "match_ambiguous 与 no_match 同一套字段",
		},
		{
			name: "no_source keyed by tmdb_id", kind: registry.KindNoSource,
			first:    map[string]any{"tmdb_id": 100, "tried": []any{"cms"}},
			second:   map[string]any{"tmdb_id": 100, "tried": []any{"cms", "pan"}},
			distinct: false,
			note:     "同一部剧反复找源不该重复占行",
		},
		{
			name: "no_source different title", kind: registry.KindNoSource,
			first:    map[string]any{"tmdb_id": 100},
			second:   map[string]any{"tmdb_id": 101},
			distinct: true,
		},
		{
			name: "no_source without tmdb_id is never deduped", kind: registry.KindNoSource,
			first:    map[string]any{"title": "A"},
			second:   map[string]any{"title": "A"},
			distinct: true,
			note:     "身份字段缺失 → 保留每一条，别把生产者 bug 抹掉",
		},
		{
			name: "scan_failed keyed by library", kind: registry.KindScanFailed,
			first:    map[string]any{"library": "tv-lib", "path": "/tv/a.strm"},
			second:   map[string]any{"library": "tv-lib", "path": "/tv/b.strm"},
			distinct: false,
			note:     "同一个库重复扫描失败只有一条要处理",
		},
		{
			name: "download_stuck keyed by tmdb_id plus episode", kind: registry.KindDownloadStuck,
			first:    map[string]any{"tmdb_id": 200, "season": 1, "episode": 2},
			second:   map[string]any{"tmdb_id": 200, "season": 1, "episode": 3},
			distinct: true,
			note:     "同一部剧卡在不同集是两个主体",
		},
		{
			name: "unknown kind is never deduped", kind: "mystery",
			first:    map[string]any{"normalized": "signal", "media_type": "tv"},
			second:   map[string]any{"normalized": "signal", "media_type": "tv"},
			distinct: true,
			note:     "未知 kind 不去重，保持可见",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx := newStore(t)
			firstID, err := s.PushDecision(ctx, tc.kind, tc.first)
			if err != nil {
				t.Fatalf("first push: %v", err)
			}
			secondID, err := s.PushDecision(ctx, tc.kind, tc.second)
			if err != nil {
				t.Fatalf("second push: %v", err)
			}
			pending := countPendingDecisions(t, s, ctx, tc.kind)
			if tc.distinct {
				if secondID == firstID || pending != 2 {
					t.Fatalf("pending = %d ids = %d,%d; want 2 distinct rows (note: %s)",
						pending, firstID, secondID, tc.note)
				}
				return
			}
			if secondID != firstID || pending != 1 {
				t.Fatalf("pending = %d ids = %d,%d; want one deduplicated row (note: %s)",
					pending, firstID, secondID, tc.note)
			}
		})
	}
}

// TestPruneDecisionsDryRunAndApply:
// dry-run writes nothing, --apply lowers the pending count, and every other
// table keeps exactly the same row count.
func TestPruneDecisionsDryRunAndApply(t *testing.T) {
	s, ctx, path := newStoreAt(t)

	// decision_queue fixture: 100 historical no_match rows and 3 live no_source
	// rows the filter must not touch.
	for i := 0; i < 100; i++ {
		if _, err := s.PushDecision(ctx, registry.KindNoMatch, map[string]any{
			"normalized": fmt.Sprintf("junk-%02d", i),
			"media_type": "tv",
		}); err != nil {
			t.Fatalf("seed no_match %d: %v", i, err)
		}
	}
	for i := 0; i < 3; i++ {
		if _, err := s.PushDecision(ctx, registry.KindNoSource, map[string]any{"tmdb_id": 900 + i}); err != nil {
			t.Fatalf("seed no_source %d: %v", i, err)
		}
	}

	// Neighbouring tables that prune must never touch.
	seedTitle(t, s, ctx)
	if err := s.PutAlias(ctx, "junk-00", 85552, "prune fixture"); err != nil {
		t.Fatalf("PutAlias: %v", err)
	}
	artifactPath := "/tmp/reelkeeper-prune-fixture/S01E01.strm"
	if err := s.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: ptrInt64(85552), Season: ptrInt(1), Episode: ptrInt(1),
		Path: ptrString(artifactPath), Kind: ptrString("strm"),
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}
	if _, err := s.UpsertSource(ctx, &registry.Source{
		TMDBID: ptrInt64(85552), Kind: ptrString("cms"), Locator: ptrString("cms-1"),
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	if err := s.AppendEvent(ctx, "title.matched", map[string]any{"tmdb_id": 85552}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("direct open: %v", err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO episode (tmdb_id, season, episode, name, state) VALUES (85552, 1, 1, 'Pilot', 'Available')`); err != nil {
		t.Fatalf("seed episode: %v", err)
	}

	tables := []string{"title", "episode", "artifact", "alias", "source", "event"}
	before := make(map[string]int64, len(tables))
	for _, table := range tables {
		before[table] = countRows(t, raw, ctx, table)
		if before[table] == 0 {
			t.Fatalf("fixture is incomplete: %s is empty", table)
		}
	}
	queueRowsBefore := countRows(t, raw, ctx, "decision_queue")

	dry, err := s.PruneDecisions(ctx, store.PruneDecisionsOptions{Kind: registry.KindNoMatch})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dry.Matched != 100 || dry.Closed != 0 || dry.PendingInScope != 100 || dry.PendingTotal != 103 {
		t.Fatalf("dry-run = %+v, want matched=100 closed=0 remaining=100 total=103", dry)
	}
	if got := countPendingDecisions(t, s, ctx, registry.KindNoMatch); got != 100 {
		t.Fatalf("dry-run changed the queue: %d no_match rows still pending, want 100", got)
	}
	if got := countRows(t, raw, ctx, "decision_queue"); got != queueRowsBefore {
		t.Fatalf("dry-run changed decision_queue row count: %d, want %d", got, queueRowsBefore)
	}

	applied, err := s.PruneDecisions(ctx, store.PruneDecisionsOptions{
		Kind:       registry.KindNoMatch,
		Apply:      true,
		Resolution: `{"action":"prune","by":"human"}`,
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.Matched != 100 || applied.Closed != 100 || applied.PendingInScope != 0 || applied.PendingTotal != 3 {
		t.Fatalf("apply = %+v, want matched=100 closed=100 remaining=0 total=3", applied)
	}
	if got := countPendingDecisions(t, s, ctx, registry.KindNoMatch); got != 0 {
		t.Fatalf("no_match still pending after apply: %d", got)
	}
	if got := countPendingDecisions(t, s, ctx, registry.KindNoSource); got != 3 {
		t.Fatalf("no_source pending = %d, want 3 (filter must be exact)", got)
	}
	// Closed rows stay in the table as history, not deleted.
	if got := countRows(t, raw, ctx, "decision_queue"); got != queueRowsBefore {
		t.Fatalf("apply deleted rows: decision_queue = %d, want %d", got, queueRowsBefore)
	}

	for _, table := range tables {
		if got := countRows(t, raw, ctx, table); got != before[table] {
			t.Fatalf("%s rows changed: %d -> %d (prune must only touch decision_queue)",
				table, before[table], got)
		}
	}
}

// TestPruneDecisionsAgeFilter pins the --older-than semantics: only rows older
// than the cutoff match, and a NULL created_at never matches an age filter
// (its age is unknown) although it still matches an unfiltered prune.
func TestPruneDecisionsAgeFilter(t *testing.T) {
	s, ctx, path := newStoreAt(t)

	oldID, err := s.PushDecision(ctx, registry.KindNoMatch, map[string]any{"normalized": "old", "media_type": "tv"})
	if err != nil {
		t.Fatalf("push old: %v", err)
	}
	freshID, err := s.PushDecision(ctx, registry.KindNoMatch, map[string]any{"normalized": "fresh", "media_type": "tv"})
	if err != nil {
		t.Fatalf("push fresh: %v", err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("direct open: %v", err)
	}
	defer raw.Close()

	// Keep rows immediately before and at the Unix epoch, plus one of unknown age.
	if _, err := raw.ExecContext(ctx,
		`UPDATE decision_queue SET created_at = CASE WHEN id = ? THEN -1 ELSE 0 END`, oldID); err != nil {
		t.Fatalf("age old row: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO decision_queue (kind, payload, created_at) VALUES ('no_match', '{"normalized":"unknown-age"}', NULL)`); err != nil {
		t.Fatalf("seed NULL created_at: %v", err)
	}

	result, err := s.PruneDecisions(ctx, store.PruneDecisionsOptions{
		Kind:   registry.KindNoMatch,
		Before: ptrInt64(0),
		Apply:  true,
	})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if result.Matched != 1 || result.Closed != 1 || result.PendingInScope != 2 {
		t.Fatalf("prune = %+v, want only the pre-epoch row closed", result)
	}

	remaining, err := s.PullDecisions(ctx, registry.KindNoMatch, 0)
	if err != nil {
		t.Fatalf("pull remaining: %v", err)
	}
	survivors := make(map[int64]bool, len(remaining))
	for _, decision := range remaining {
		survivors[decision.ID] = true
	}
	if survivors[oldID] {
		t.Fatalf("aged row %d is still pending", oldID)
	}
	if !survivors[freshID] {
		t.Fatalf("fresh row %d was closed by the age filter", freshID)
	}
	if len(survivors) != 2 {
		t.Fatalf("survivors = %v, want the fresh row plus the NULL created_at row", survivors)
	}

	// Without an age filter the NULL created_at row is reachable again.
	applied, err := s.PruneDecisions(ctx, store.PruneDecisionsOptions{Kind: registry.KindNoMatch, Apply: true})
	if err != nil {
		t.Fatalf("prune without age filter: %v", err)
	}
	if applied.Closed != 2 || applied.PendingInScope != 0 {
		t.Fatalf("prune without age filter = %+v, want both remaining rows closed", applied)
	}
}

func TestResolveDecisionUnknownID(t *testing.T) {
	st, ctx, _ := newStoreAt(t)
	if err := st.ResolveDecision(ctx, 404, "ignore"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resolve missing decision = %v, want ErrNotFound", err)
	}
}

// TestResolvePendingByKeyAndPrefix pins the bounded convergence queries the playback
// queue uses: an exact key closes one scope, a prefix closes only the
// items under it, LIKE metacharacters in a key cannot widen the match, and the
// limit keeps a success path from touching an unbounded backlog.
func TestResolvePendingByKeyAndPrefix(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	_ = err

	push := func(scopeKey string) int64 {
		t.Helper()
		id, err := st.PushDecision(ctx, "playback_unhealthy", map[string]any{
			"scope": "site", "scope_key": scopeKey, "class": "not_media",
		})
		if err != nil {
			t.Fatalf("PushDecision(%s): %v", scopeKey, err)
		}
		return id
	}

	target := push("site=slowcms|endpoint=e1|vod=7788|line=主线|class=not_media")
	other := push("site=slowcms|endpoint=e2|vod=7788|line=主线|class=not_media")
	underscore := push("site=slow_cms|endpoint=e1|vod=7788|line=主线|class=not_media")

	key, ok := store.DecisionDedupeKeyFor("playback_unhealthy", map[string]any{
		"scope": "site", "scope_key": "site=slowcms|endpoint=e1|vod=7788|line=主线|class=not_media",
	})
	if !ok {
		t.Fatalf("DecisionDedupeKeyFor returned no key")
	}

	// Exact key: only the target.
	if n, err := st.ResolvePendingByKey(ctx, "playback_unhealthy", key, `{"action":"recovered"}`); err != nil || n != 1 {
		t.Fatalf("ResolvePendingByKey = (%d, %v), want (1, nil)", n, err)
	}
	pending, err := st.PullDecisions(ctx, "playback_unhealthy", 0)
	if err != nil {
		t.Fatalf("PullDecisions: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending = %d after one exact resolve, want 2", len(pending))
	}
	for _, row := range pending {
		if row.ID == target {
			t.Fatalf("the exact target is still pending")
		}
	}

	// Prefix: closes both lines of endpoint e1 for this vod, but not e2.
	n, err := st.ResolvePendingByKeyPrefix(ctx, "playback_unhealthy", "scope=site=slowcms|endpoint=e1|vod=7788|line=主线", `{"action":"recovered"}`, 8)
	if err != nil {
		t.Fatalf("ResolvePendingByKeyPrefix: %v", err)
	}
	if n != 0 {
		// The target was already resolved; the underscore site must not match.
		t.Fatalf("prefix resolved %d rows, want 0 (target already closed, slow_cms is another site)", n)
	}
	pending, _ = st.PullDecisions(ctx, "playback_unhealthy", 0)
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2 (slow_cms must not be matched by the slowcms prefix)", len(pending))
	}
	if pending[0].ID != other && pending[1].ID != other {
		t.Fatalf("the other endpoint's item disappeared")
	}
	if pending[0].ID != underscore && pending[1].ID != underscore {
		t.Fatalf("the underscore site was matched by a prefix that must not match it")
	}

	// The limit bounds the work one call does.
	more := make([]int64, 0, 3)
	for i := 0; i < 3; i++ {
		more = append(more, push("site=slowcms|endpoint=e1|vod=90"+string(rune('0'+i))+"|line=主线|class=not_media"))
	}
	_ = more
	n, err = st.ResolvePendingByKeyPrefix(ctx, "playback_unhealthy", "scope=site=slowcms|endpoint=e1|vod=90", `{"action":"recovered"}`, 2)
	if err != nil {
		t.Fatalf("ResolvePendingByKeyPrefix(limit=2): %v", err)
	}
	if n != 2 {
		t.Fatalf("limited prefix resolved %d rows, want 2", n)
	}
}
