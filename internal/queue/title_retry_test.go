package queue

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type afterDecisionRead struct {
	*store.Store
	after func()
}

func (s afterDecisionRead) GetDecision(ctx context.Context, id int64) (*registry.DecisionQueue, error) {
	row, err := s.Store.GetDecision(ctx, id)
	if err == nil {
		s.after()
	}
	return row, err
}

func TestLosingTitleRetryLeavesStateAndEventsAlone(t *testing.T) {
	for _, tc := range []struct{ kind, winner string }{
		{KindNoSource, ActionIgnore},
		{KindDownloadStuck, ActionAbandon},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := context.Background()
			db := filepath.Join(t.TempDir(), "registry.db")
			first, err := store.Open(db)
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			second, err := store.Open(db)
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()
			createTitle(t, first, 101, registry.StateFailed)
			id := pushDecision(t, first, tc.kind, map[string]int{"tmdb_id": 101})
			before, err := first.LatestEventID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			retry := afterDecisionRead{first, func() {
				if _, err := Resolve(ctx, second, ResolveOptions{ID: id, Action: tc.winner}); err != nil {
					t.Fatal(err)
				}
			}}
			_, err = Resolve(ctx, retry, ResolveOptions{ID: id, Action: ActionRetry})
			if !errors.Is(err, ErrAlreadyResolved) {
				t.Fatalf("losing retry = %v, want ErrAlreadyResolved", err)
			}
			title, err := second.GetTitle(ctx, 101)
			if err != nil {
				t.Fatal(err)
			}
			after, err := second.LatestEventID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			action := decodeResolution(t, getDecision(t, second, id))["action"]
			if action != tc.winner || title.State != registry.StateFailed || after != before {
				t.Fatalf("action=%v state=%s last event=%d (was %d)", action, title.State, after, before)
			}
		})
	}
}

func TestTitleRetryEventFailureRollsBackDecisionAndTitle(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "registry.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	createTitle(t, st, 101, registry.StateFailed)
	id := pushDecision(t, st, KindNoSource, map[string]int{"tmdb_id": 101})
	probe, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if _, err := probe.Exec(`CREATE TRIGGER reject_transition_event BEFORE INSERT ON event
		BEGIN SELECT RAISE(ABORT, 'test event failure'); END`); err != nil {
		t.Fatal(err)
	}
	_, err = Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionRetry})
	if err == nil || !strings.Contains(err.Error(), "test event failure") {
		t.Fatalf("retry = %v, want event insertion error", err)
	}
	title, err := st.GetTitle(ctx, 101)
	if err != nil {
		t.Fatal(err)
	}
	decision := getDecision(t, st, id)
	if title.State != registry.StateFailed || decision.ResolvedAt != nil || decision.Resolution != nil {
		t.Fatalf("state=%s decision=%+v, want Failed and pending", title.State, decision)
	}
}
