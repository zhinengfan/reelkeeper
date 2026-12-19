package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestTitleRetryRollsBackWithEvent(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: 1, MediaType: "tv", State: registry.StateFailed}); err != nil {
		t.Fatal(err)
	}
	id, err := s.PushDecision(ctx, registry.KindNoSource, map[string]int{"tmdb_id": 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("CREATE TRIGGER reject BEFORE INSERT ON event BEGIN SELECT RAISE(ABORT,'event unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	retry := func() error {
		return s.ResolveTitleDecision(ctx, id, 1, registry.StateMatched, func(registry.State) (string, error) { return "retry", nil })
	}
	if err := retry(); err == nil {
		t.Fatal("event insert must fail")
	}
	title, err := s.GetTitle(ctx, 1)
	if err != nil || title.State != registry.StateFailed || title.UpdatedAt != nil {
		t.Fatalf("title after rollback: %+v, %v", title, err)
	}
	decision, err := s.GetDecision(ctx, id)
	if err != nil || decision.ResolvedAt != nil || decision.Resolution != nil {
		t.Fatalf("decision after rollback: %+v, %v", decision, err)
	}
	if _, err := s.db.Exec("DROP TRIGGER reject"); err != nil {
		t.Fatal(err)
	}
	if err := retry(); err != nil {
		t.Fatal(err)
	}
	if count, err := s.CountEventsByTopic(ctx, "title.matched"); err != nil || count != 1 {
		t.Fatalf("retry events: %d, %v", count, err)
	}
}

func TestCompetingTitleTransitionsEmitOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	a, b := open(), open()
	if err := a.CreateTitle(ctx, &registry.Title{TMDBID: 1, MediaType: "tv", State: registry.StateDiscovered}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, db := range []*Store{a, b} {
		go func() { <-start; results <- db.TransitionTitle(ctx, 1, registry.StateMatched) }()
	}
	close(start)
	first, second := <-results, <-results
	if second == nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrInvalidTransition) {
		t.Fatalf("want one commit and one rejected self-transition, got %v, %v", first, second)
	}
	if count, err := b.CountEventsByTopic(ctx, "title.matched"); err != nil || count != 1 {
		t.Fatalf("match events: %d, %v", count, err)
	}
	title, err := b.GetTitle(ctx, 1)
	if err != nil || title.State != registry.StateMatched {
		t.Fatalf("winner: %+v, %v", title, err)
	}
}
