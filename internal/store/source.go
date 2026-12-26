package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// UpsertSource inserts a source or refreshes the row with the same identity
// (tmdb_id, season, episode, kind, quality, locator) and returns its id.
//
// The comparison is NULL-safe (SQLite's IS operator), because every key column
// is nullable. On a hit, alive, priority and checked_at are overwritten only
// when the caller supplies a non-NULL value, so an upsert that only repeats the
// coordinates cannot erase probe results.
func (s *Store) UpsertSource(ctx context.Context, source *registry.Source) (int64, error) {
	if source == nil {
		return 0, errors.New("upsert source: nil source")
	}

	var id int64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
SELECT id
FROM source
WHERE tmdb_id IS ? AND season IS ? AND episode IS ? AND kind IS ? AND quality IS ? AND locator IS ?
ORDER BY id
LIMIT 1`,
			source.TMDBID,
			source.Season,
			source.Episode,
			source.Kind,
			source.Quality,
			source.Locator,
		).Scan(&id)
		switch {
		case err == nil:
			if _, err := tx.ExecContext(ctx, `
UPDATE source
SET alive = COALESCE(?, alive),
    priority = COALESCE(?, priority),
    checked_at = COALESCE(?, checked_at)
WHERE id = ?`,
				source.Alive,
				source.Priority,
				source.CheckedAt,
				id,
			); err != nil {
				return fmt.Errorf("upsert source %d: update: %w", id, err)
			}
			return nil
		case errors.Is(err, sql.ErrNoRows):
			result, err := tx.ExecContext(ctx, `
INSERT INTO source (tmdb_id, season, episode, kind, quality, locator, alive, priority, checked_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				source.TMDBID,
				source.Season,
				source.Episode,
				source.Kind,
				source.Quality,
				source.Locator,
				source.Alive,
				source.Priority,
				source.CheckedAt,
			)
			if err != nil {
				return fmt.Errorf("upsert source: insert: %w", err)
			}
			id, err = result.LastInsertId()
			if err != nil {
				return fmt.Errorf("upsert source: last insert id: %w", err)
			}
			return nil
		default:
			return fmt.Errorf("upsert source: lookup: %w", err)
		}
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// ListSources returns the sources of one episode, highest priority first
// (unknown priorities last) and stable by id. Only rows with exactly these
// coordinates are returned, so NULL coordinates never match.
func (s *Store) ListSources(ctx context.Context, tmdbID int64, season, episode int) ([]registry.Source, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, tmdb_id, season, episode, kind, quality, locator, alive, priority, checked_at
FROM source
WHERE tmdb_id = ? AND season = ? AND episode = ?
ORDER BY priority DESC, id`,
		tmdbID, season, episode)
	if err != nil {
		return nil, fmt.Errorf("list sources of %d S%02dE%02d: %w", tmdbID, season, episode, err)
	}
	defer rows.Close()

	var sources []registry.Source
	for rows.Next() {
		var source registry.Source
		if err := rows.Scan(
			&source.ID,
			&source.TMDBID,
			&source.Season,
			&source.Episode,
			&source.Kind,
			&source.Quality,
			&source.Locator,
			&source.Alive,
			&source.Priority,
			&source.CheckedAt,
		); err != nil {
			return nil, fmt.Errorf("list sources of %d S%02dE%02d: scan row: %w", tmdbID, season, episode, err)
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sources of %d S%02dE%02d: %w", tmdbID, season, episode, err)
	}
	return sources, nil
}

// MarkSourceDead records that a source failed its liveness probe: alive = 0
// and checked_at = now. It returns ErrNotFound for an unknown id.
func (s *Store) MarkSourceDead(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, `
UPDATE source
SET alive = 0, checked_at = ?
WHERE id = ?`, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("mark source %d dead: %w", id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark source %d dead: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("mark source %d dead: %w", id, ErrNotFound)
	}
	return nil
}

// ShareRef resolves only new private search results. A legacy plaintext locator
// is never sent to a downloader or returned in a diagnostic.
func (s *Store) ShareRef(ctx context.Context, id, tmdbID int64, season int) (string, error) {
	var ref string
	err := s.db.QueryRowContext(ctx, `SELECT substr(locator,7) FROM source
WHERE id=? AND kind='pan' AND (alive IS NULL OR alive=1) AND episode IS NULL
  AND (tmdb_id IS NULL OR tmdb_id=?) AND (season IS NULL OR season=?)
  AND substr(locator,1,6)='share:'`, id, tmdbID, season).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !deliveryDigest(ref) {
		return "", ErrNotFound
	}
	return ref, err
}
