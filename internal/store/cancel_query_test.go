package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"modernc.org/sqlite"
)

func TestCanceledGrantReleasesWriterAndCheckpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Stop the service while SQLite is returning the episode row. A leaked
	// result here can hold the write lock even after the registry is closed.
	fn := fmt.Sprintf("cancel_episode_%d", time.Now().UnixNano())
	err := sqlite.RegisterScalarFunction(fn, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		cancel()
		time.Sleep(15 * time.Millisecond)
		return args[0], nil
	})
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "registry.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.db.SetMaxOpenConns(1)
	if err := st.CreateTitle(ctx, &registry.Title{TMDBID: 936, MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 936, Season: 1, Episode: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("CREATE TEMP VIEW episode AS SELECT tmdb_id,season," + fn + "(episode) AS episode FROM main.episode"); err != nil {
		t.Fatal(err)
	}

	other, err := sql.Open("sqlite", path+"?_txlock=immediate&_pragma=busy_timeout(1500)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Ping(); err != nil {
		t.Fatal(err)
	}
	_, err = st.DecideEpisodeSave(ctx, registry.EpisodeKey{MediaType: "tv", TMDBID: 936, Season: 1, Episode: 2})
	if ctx.Err() == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, sql.ErrTxDone)) {
		t.Fatalf("decision did not stop on cancellation: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	tx, err := other.Begin()
	if err != nil {
		t.Fatalf("next writer blocked: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var busy, frames, copied int
	if err := other.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied); err != nil || busy != 0 {
		t.Fatalf("checkpoint busy=%d: %v", busy, err)
	}
	var count int
	if err := other.QueryRow("SELECT COUNT(*) FROM episode WHERE tmdb_id=936 AND season=1 AND episode=2").Scan(&count); err != nil || count != 1 {
		t.Fatal("episode changed during cancellation", err)
	}
}
