// User state and artifact reads live outside store.Store on purpose: user_state is
// exactly the table `rk library sync` has to write and prune has to read. This file
// opens a second, read-mostly SQLite handle on the same registry.db and uses only the
// registry DDL. It never changes title.state: all transitions
// still go through store.TransitionTitle.
package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite" // Registers the pure-Go "sqlite" driver.

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// UserStateStore reads and writes user_state.
//
// A missing row is (zero, false, nil), not an error: "never synced" is a
// normal state, and prune treats it conservatively (it skips the title).
type UserStateStore interface {
	GetUserState(ctx context.Context, tmdbID int64) (registry.UserState, bool, error)
	SyncUserStates(ctx context.Context, states []registry.UserState, replaceFavorites bool) error
}

// ArtifactStore lists the materialized files of one title. The engine needs the
// whole set because prune decides per artifact, and only kind=mp4 is eligible.
type ArtifactStore interface {
	ListArtifactsByTitle(ctx context.Context, tmdbID int64) ([]registry.Artifact, error)
}

// SourceStore lists every source row of a title, regardless of season/episode.
// store.ListSources is keyed by (tmdb, season, episode); a title-level source
// recorded before materialization has NULL coordinates and would be invisible
// to it.
type SourceStore interface {
	ListSourcesByTitle(ctx context.Context, tmdbID int64) ([]registry.Source, error)
}

// RegistryStore is the SQLite implementation of the three interfaces above.
// Close it before closing the matching store.Store.
type RegistryStore struct {
	db             *sql.DB
	path           string
	favoriteSchema bool
}

// OpenRegistry opens path for the auxiliary tables. The caller must run
// store.Open first to initialize a new registry.
func OpenRegistry(path string) (*RegistryStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("lifecycle: registry path is empty")
	}
	db, err := sql.Open("sqlite", registryDSN(path))
	if err != nil {
		return nil, fmt.Errorf("lifecycle: open registry %q: %w", path, err)
	}
	if strings.Contains(path, ":memory:") || strings.Contains(path, "mode=memory") {
		// Every pooled connection to :memory: would be a separate database.
		db.SetMaxOpenConns(1)
	}
	if err := store.CheckSchema(context.Background(), db); err != nil {
		db.Close()
		return nil, fmt.Errorf("lifecycle: open registry %q: %w", path, err)
	}
	var favoriteSchema bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='favorite_sync')").Scan(&favoriteSchema); err != nil {
		db.Close()
		return nil, err
	}
	return &RegistryStore{db: db, path: path, favoriteSchema: favoriteSchema}, nil
}

// Close closes the auxiliary handle.
func (r *RegistryStore) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	if err := r.db.Close(); err != nil {
		return fmt.Errorf("lifecycle: close registry %q: %w", r.path, err)
	}
	return nil
}

// registryDSN mirrors internal/store's connection settings: WAL for concurrent
// readers, a busy timeout instead of SQLITE_BUSY, and immediate transactions so
// a read-modify-write cannot lose a race with the primary store handle.
func registryDSN(path string) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator +
		"_txlock=immediate" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=foreign_keys(1)" +
		"&_pragma=synchronous(NORMAL)"
}

// GetUserState loads the synced state of one title.
func (r *RegistryStore) GetUserState(ctx context.Context, tmdbID int64) (registry.UserState, bool, error) {
	var (
		favorited sql.NullBool
		watchedTo sql.NullInt64
		lastSeen  sql.NullInt64
	)
	err := r.db.QueryRowContext(ctx, `
SELECT favorited, watched_to, last_seen
FROM user_state
WHERE tmdb_id = ?`, tmdbID).Scan(&favorited, &watchedTo, &lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.UserState{}, false, nil
	}
	if err != nil {
		return registry.UserState{}, false, fmt.Errorf("get user_state %d: %w", tmdbID, err)
	}

	state := registry.UserState{TMDBID: tmdbID}
	if favorited.Valid {
		state.Favorited = boolPtr(favorited.Bool)
	}
	if watchedTo.Valid {
		state.WatchedTo = intPtr(int(watchedTo.Int64))
	}
	if lastSeen.Valid {
		state.LastSeen = int64Ptr(lastSeen.Int64)
	}
	return state, true, nil
}

// PutUserState upserts one user_state row. NULL fields mean "not provided by
// this endpoint", so an update uses COALESCE and never erases a value that a
// previous sync learned from the other endpoint (favorites vs play history).
func (r *RegistryStore) PutUserState(ctx context.Context, state *registry.UserState) error {
	if state == nil {
		return errors.New("lifecycle: put user_state: nil state")
	}
	if state.TMDBID == 0 {
		return errors.New("lifecycle: put user_state: tmdb_id is zero")
	}
	return r.SyncUserStates(ctx, []registry.UserState{*state}, false)
}

// Apply removals and additions together. A display-only request may finish
// after follow was enabled, in which case it only owns playback progress.
func (r *RegistryStore) SyncUserStates(ctx context.Context, states []registry.UserState, replaceFavorites bool) error {
	if !replaceFavorites && len(states) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var following bool
	if r.favoriteSchema {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM favorite_sync WHERE closed_at IS NULL)`).Scan(&following); err != nil {
			return err
		}
	}
	if replaceFavorites && !following {
		if _, err := tx.ExecContext(ctx, `UPDATE user_state SET favorited=0 WHERE favorited=1`); err != nil {
			return err
		}
	}
	for _, state := range states {
		if following {
			state.Favorited = nil
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO user_state (tmdb_id, favorited, watched_to, last_seen)
VALUES (?, ?, ?, ?)
ON CONFLICT(tmdb_id) DO UPDATE SET
  favorited  = COALESCE(excluded.favorited, user_state.favorited),
  watched_to = COALESCE(excluded.watched_to, user_state.watched_to),
  last_seen  = COALESCE(excluded.last_seen, user_state.last_seen)`,
			state.TMDBID, nullableBool(state.Favorited), nullableInt(state.WatchedTo), nullableInt64(state.LastSeen))
		if err != nil {
			return fmt.Errorf("put user_state %d: %w", state.TMDBID, err)
		}
	}
	return tx.Commit()
}

// FavoriteTitleIDs returns the tmdb_ids the user_state table marks as favorited — the
// scheduling input of the round's catch-up pass: one read-only query instead of one
// GetUserState per title, so the pass can put favorites first. A NULL or false favorited
// column means "not favorited"; "never synced" is not an error.
func (r *RegistryStore) FavoriteTitleIDs(ctx context.Context) (map[int64]struct{}, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT tmdb_id
FROM user_state
WHERE favorited = 1 AND tmdb_id > 0`)
	if err != nil {
		return nil, fmt.Errorf("list favorited titles: %w", err)
	}
	defer rows.Close()

	favorites := make(map[int64]struct{})
	for rows.Next() {
		var tmdbID int64
		if err := rows.Scan(&tmdbID); err != nil {
			return nil, fmt.Errorf("list favorited titles: scan: %w", err)
		}
		favorites[tmdbID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list favorited titles: %w", err)
	}
	return favorites, nil
}

// ListArtifactsByTitle returns every artifact of a title, oldest first.
func (r *RegistryStore) ListArtifactsByTitle(ctx context.Context, tmdbID int64) ([]registry.Artifact, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT id, tmdb_id, season, episode, path, kind, written_at, scanned
FROM artifact
WHERE tmdb_id = ?
ORDER BY id`, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("list artifacts of title %d: %w", tmdbID, err)
	}
	defer rows.Close()

	var artifacts []registry.Artifact
	for rows.Next() {
		var (
			artifact  registry.Artifact
			season    sql.NullInt64
			episode   sql.NullInt64
			path      sql.NullString
			kind      sql.NullString
			writtenAt sql.NullInt64
			scanned   sql.NullBool
		)
		if err := rows.Scan(
			&artifact.ID,
			&artifact.TMDBID,
			&season,
			&episode,
			&path,
			&kind,
			&writtenAt,
			&scanned,
		); err != nil {
			return nil, fmt.Errorf("list artifacts of title %d: scan row: %w", tmdbID, err)
		}
		if season.Valid {
			artifact.Season = intPtr(int(season.Int64))
		}
		if episode.Valid {
			artifact.Episode = intPtr(int(episode.Int64))
		}
		if path.Valid {
			artifact.Path = stringPtr(path.String)
		}
		if kind.Valid {
			artifact.Kind = stringPtr(kind.String)
		}
		if writtenAt.Valid {
			artifact.WrittenAt = int64Ptr(writtenAt.Int64)
		}
		if scanned.Valid {
			artifact.Scanned = boolPtr(scanned.Bool)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list artifacts of title %d: %w", tmdbID, err)
	}
	return artifacts, nil
}

// ListSourcesByTitle returns the source rows of a title in priority order.
func (r *RegistryStore) ListSourcesByTitle(ctx context.Context, tmdbID int64) ([]registry.Source, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT id, tmdb_id, season, episode, kind, quality, locator, alive, priority, checked_at
FROM source
WHERE tmdb_id = ?
ORDER BY priority DESC, id`, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("list sources of title %d: %w", tmdbID, err)
	}
	defer rows.Close()

	var sources []registry.Source
	for rows.Next() {
		var (
			source    registry.Source
			season    sql.NullInt64
			episode   sql.NullInt64
			kind      sql.NullString
			quality   sql.NullString
			locator   sql.NullString
			alive     sql.NullBool
			priority  sql.NullInt64
			checkedAt sql.NullInt64
		)
		if err := rows.Scan(
			&source.ID,
			&source.TMDBID,
			&season,
			&episode,
			&kind,
			&quality,
			&locator,
			&alive,
			&priority,
			&checkedAt,
		); err != nil {
			return nil, fmt.Errorf("list sources of title %d: scan row: %w", tmdbID, err)
		}
		if season.Valid {
			source.Season = intPtr(int(season.Int64))
		}
		if episode.Valid {
			source.Episode = intPtr(int(episode.Int64))
		}
		if kind.Valid {
			source.Kind = stringPtr(kind.String)
		}
		if quality.Valid {
			source.Quality = stringPtr(quality.String)
		}
		if locator.Valid {
			source.Locator = stringPtr(locator.String)
		}
		if alive.Valid {
			source.Alive = boolPtr(alive.Bool)
		}
		if priority.Valid {
			source.Priority = intPtr(int(priority.Int64))
		}
		if checkedAt.Valid {
			source.CheckedAt = int64Ptr(checkedAt.Int64)
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sources of title %d: %w", tmdbID, err)
	}
	return sources, nil
}

func nullableBool(v *bool) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}
