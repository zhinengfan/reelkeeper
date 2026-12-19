package store_test

// Regression tests: the core contracts of the Registry persistence layer,
// written once and kept forever (a throwaway test would leave every later change
// without a regression net).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func p[T any](v T) *T { return &v }

func newStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, context.Background()
}

// newStoreAt is the same as newStore but also returns the db file path,
// for tests that verify schema constraints directly, bypassing the store API.
func newStoreAt(t *testing.T) (*store.Store, context.Context, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, context.Background(), path
}

func seedTitle(t *testing.T, s *store.Store, ctx context.Context) {
	t.Helper()
	err := s.CreateTitle(ctx, &registry.Title{
		TMDBID: 85552, MediaType: "tv", NameZH: p("爱的迫降"), NameEN: p("CLOY"),
		Year: p(2019), Origin: p("KR"), Genres: p("[]"), Keywords: p("[]"),
		Popularity: p(1.0), State: registry.StateDiscovered,
		DiscoveredFrom: p("test"), DiscoveredAt: p(int64(1)), UpdatedAt: p(int64(1)),
	})
	if err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
}

func TestTitleCRUD(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)

	got, err := s.GetTitle(ctx, 85552)
	if err != nil || got.State != registry.StateDiscovered {
		t.Fatalf("GetTitle: %v state=%v", err, got)
	}
	if _, err := s.GetTitle(ctx, 99999999); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("不存在应返回 ErrNotFound, got %v", err)
	}
	// duplicate creation
	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: 85552, MediaType: "tv", State: registry.StateDiscovered}); !errors.Is(err, store.ErrExists) {
		t.Fatalf("重复创建应返回 ErrExists, got %v", err)
	}
}

func TestTransitionLegalWritesEvent(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)

	if err := s.TransitionTitle(ctx, 85552, registry.StateMatched); err != nil {
		t.Fatalf("合法转移: %v", err)
	}
	evs, _ := s.EventsSince(ctx, 0, 50)
	found := false
	for _, e := range evs {
		if e.Topic != nil && *e.Topic == "title.matched" {
			found = true
		}
	}
	if !found {
		t.Fatalf("同事务应写入 title.matched 事件，实际 %d 条", len(evs))
	}
}

func TestTransitionIllegalLeavesStateUntouched(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)
	if err := s.TransitionTitle(ctx, 85552, registry.StateMatched); err != nil {
		t.Fatal(err)
	}
	before, _ := s.EventsSince(ctx, 0, 100)

	err := s.TransitionTitle(ctx, 85552, registry.StatePruned) // Matched→Pruned is illegal
	got, _ := s.GetTitle(ctx, 85552)
	after, _ := s.EventsSince(ctx, 0, 100)

	if !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("应返回 ErrInvalidTransition, got %v", err)
	}
	if got.State != registry.StateMatched {
		t.Fatalf("非法转移后状态被改动: %v", got.State)
	}
	if len(after) != len(before) {
		t.Fatalf("非法转移不应写事件: %d → %d", len(before), len(after))
	}
}

func TestSourceUpsertDedup(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)
	src := &registry.Source{
		TMDBID: p(int64(85552)), Season: p(1), Episode: p(1), Kind: p("cms"),
		Quality: p("1080p"), Locator: p("demoalpha|12345"), Alive: p(true),
		Priority: p(10), CheckedAt: p(int64(1)),
	}
	if _, err := s.UpsertSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	list, _ := s.ListSources(ctx, 85552, 1, 1)
	if len(list) != 1 {
		t.Fatalf("同参数插入两次应去重为 1 行, got %d", len(list))
	}
}

func TestArtifactPathConflictAndScan(t *testing.T) {
	s, ctx := newStore(t)
	a := &registry.Artifact{
		TMDBID: p(int64(85552)), Season: p(1), Episode: p(1),
		Path: p("/tmp/qa/S01E01.strm"), Kind: p("strm"), WrittenAt: p(int64(1)),
	}
	if err := s.WriteArtifact(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteArtifact(ctx, a); !errors.Is(err, store.ErrExists) {
		t.Fatalf("path 冲突应返回 ErrExists, got %v", err)
	}
	if err := s.MarkArtifactScanned(ctx, *a.Path); err != nil {
		t.Fatal(err)
	}
	if pend, _ := s.ListPendingScan(ctx, 10); len(pend) != 0 {
		t.Fatalf("扫描后不应有待扫描项, got %d", len(pend))
	}
}

func TestDecisionQueueLifecycle(t *testing.T) {
	s, ctx := newStore(t)
	id, err := s.PushDecision(ctx, "match_ambiguous", map[string]any{"raw": "信号", "n": 3})
	if err != nil {
		t.Fatal(err)
	}
	ds, _ := s.PullDecisions(ctx, "match_ambiguous", 5)
	if len(ds) != 1 || ds[0].Payload == nil {
		t.Fatalf("Push 后应能 Pull 到且 payload 为 JSON")
	}
	if err := s.ResolveDecision(ctx, id, "picked 65432"); err != nil {
		t.Fatal(err)
	}
	if left, _ := s.PullDecisions(ctx, "match_ambiguous", 5); len(left) != 0 {
		t.Fatalf("resolve 后不应再出现在待决策, got %d", len(left))
	}
}

func TestConcurrentWrites(t *testing.T) {
	s, ctx := newStore(t)
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := s.AppendEvent(ctx, fmt.Sprintf("test.c.%d", n), map[string]int{"n": n}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发写失败（应是 database is locked）: %v", err)
	}
}

func TestAliasRoundTrip(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.PutAlias(ctx, "Clash Landing", 85552, "别名"); err != nil {
		t.Fatal(err)
	}
	id, found, err := s.GetAlias(ctx, "Clash Landing")
	if err != nil || !found || id != 85552 {
		t.Fatalf("alias roundtrip: id=%d found=%v err=%v", id, found, err)
	}
}

func TestSourceUniqueIndexNullSafe(t *testing.T) {
	s, ctx, _ := newStoreAt(t)
	seedTitle(t, s, ctx)

	// Both sources carry NULL quality — the table-level UNIQUE would let both rows
	// through; the expression index must reject the second one.
	a := &registry.Source{TMDBID: p(int64(85552)), Season: p(1), Episode: p(1),
		Kind: p("cms"), Quality: nil, Locator: p("same-locator")}
	b := &registry.Source{TMDBID: p(int64(85552)), Season: p(1), Episode: p(1),
		Kind: p("cms"), Quality: nil, Locator: p("same-locator")}

	if _, err := s.UpsertSource(ctx, a); err != nil {
		t.Fatalf("首次插入: %v", err)
	}
	// UpsertSource dedupes inside a transaction: it should update, not insert
	if _, err := s.UpsertSource(ctx, b); err != nil {
		t.Fatalf("Upsert 应更新而非冲突: %v", err)
	}
	lst, _ := s.ListSources(ctx, 85552, 1, 1)
	if len(lst) != 1 {
		t.Fatalf("空 quality 的两条应折叠为 1 行, got %d", len(lst))
	}
}

func TestSourceUniqueIndexRejectsDuplicate(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	seedTitle(t, s, ctx)

	// Insert directly via a separate connection, bypassing UpsertSource, to verify the index constraint really exists (not just the transaction dedupe)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("直连: %v", err)
	}
	defer raw.Close()

	stmt := `INSERT INTO source (tmdb_id, season, episode, kind, quality, locator)
	         VALUES (85552, 1, 2, 'bt', NULL, 'infohash-x')`
	if _, err := raw.ExecContext(ctx, stmt); err != nil {
		t.Fatalf("首次直插: %v", err)
	}
	if _, err := raw.ExecContext(ctx, stmt); err == nil {
		t.Fatal("重复直插应被 ux_source_identity 拒绝（quality 为 NULL 也要拦）")
	}
}
