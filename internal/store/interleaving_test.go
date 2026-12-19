package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Reusing a pooled connection runs the competing writer between SQL statements.
// A single statement or transaction finishes before the competing writer runs.
type interleavedSQLite struct {
	dsn  string
	next func()
}

func (c interleavedSQLite) Driver() driver.Driver { return registrySQLiteDriver }
func (c interleavedSQLite) Connect(context.Context) (driver.Conn, error) {
	conn, err := openSQLiteConnection(c.dsn)
	if err != nil {
		return nil, err
	}
	return interleavedConnection{conn, c.next}, nil
}

type interleavedConnection struct {
	sqliteConnection
	next func()
}

func (c interleavedConnection) ResetSession(ctx context.Context) error {
	c.next()
	return c.sqliteConnection.ResetSession(ctx)
}

func interleave(t *testing.T, st *Store, competing, operation func(*Store)) {
	t.Helper()
	next := sync.OnceFunc(func() { competing(st) })
	db := sql.OpenDB(interleavedSQLite{dataSourceName(st.path), next})
	defer db.Close()
	db.SetMaxOpenConns(1)
	operation(&Store{db: db, path: st.path})
	next()
}

func TestAdvanceEpisodeStateWhilePublishing(t *testing.T) {
	ctx := context.Background()
	st := openEpisodeStore(t)
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 7, Season: 1, Episode: 1, State: episodeStateOf(EpisodeStateDiscovered)}); err != nil {
		t.Fatal(err)
	}
	advance := func(state string) func(*Store) {
		return func(writer *Store) {
			if err := writer.AdvanceEpisodeState(ctx, 7, 1, 1, state); err != nil {
				t.Fatal(err)
			}
		}
	}
	interleave(t, st, advance(EpisodeStateMaterialized), advance(EpisodeStateSourced))
	row, err := st.GetEpisode(ctx, 7, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if row.State == nil {
		t.Fatal("episode state is NULL")
	}
	if string(*row.State) != EpisodeStateMaterialized {
		t.Fatalf("final state %v; want materialized", *row.State)
	}
}

func TestPrefixResolutionCountsOnlyPendingDecisions(t *testing.T) {
	ctx := context.Background()
	st := openEpisodeStore(t)
	const kind = registry.KindPlaybackUnhealthy
	_, err := st.PushDecision(ctx, kind, map[string]string{"scope_key": "site/a"})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	interleave(t, st, func(writer *Store) {
		n, err := writer.ResolvePendingByKey(ctx, kind, "scope=site/a", "first")
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}, func(writer *Store) {
		n, err := writer.ResolvePendingByKeyPrefix(ctx, kind, "scope=site/", "second", 1)
		if err != nil {
			t.Fatal(err)
		}
		total += n
	})
	if total != 1 {
		t.Errorf("reported %d resolutions for one pending decision", total)
	}
}
