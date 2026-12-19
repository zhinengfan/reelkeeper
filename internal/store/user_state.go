package store

// Reading the synced behaviour rows.
//
// user_state is written by `rk library sync` (飞牛 favorites + watch progress)
// and by the serve timer's round sync. Until now there was no read path: an
// Agent that wanted "what does this user actually watch" had to open SQLite and
// know the schema itself. ListUserStates is that read path, and it is a plain
// SELECT so it works on the read-only connection (store.OpenReadOnly) — the
// preview/read side must not migrate a live registry (see readonly.go).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// UserStateRow is one user_state row joined with the title metadata an Agent
// needs to reason about it (name, year, type, lifecycle state).
//
// Pointer fields stay nullable: user_state allows "favorited unknown" (a sync
// that only reported watch progress) and "never watched" (watched_to NULL).
// Collapsing those to false/0 here would invent facts the source never sent.
type UserStateRow struct {
	TMDBID    int64   `json:"tmdb_id"`
	Favorited *bool   `json:"favorited,omitempty"`
	WatchedTo *int    `json:"watched_to,omitempty"`
	LastSeen  *int64  `json:"last_seen,omitempty"`
	NameZH    *string `json:"name_zh,omitempty"`
	NameEN    *string `json:"name_en,omitempty"`
	Year      *int    `json:"year,omitempty"`
	MediaType *string `json:"media_type,omitempty"`
	State     *string `json:"state,omitempty"`
}

// IsFavorited reads the current synced favorite flag for a routing decision.
func (s *Store) IsFavorited(ctx context.Context, tmdbID int64) (bool, error) {
	var favorited sql.NullBool
	err := s.db.QueryRowContext(ctx, "SELECT favorited FROM user_state WHERE tmdb_id = ?", tmdbID).Scan(&favorited)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return favorited.Bool, err
}

// ListUserStates returns every synced behaviour row, favourites first, then the
// furthest watch progress, then tmdb_id. The ordering is fixed so that two runs
// over the same data produce the same document.
//
// A registry without a user_state table is an error, not an empty list: that is
// an old schema, and silently answering "no behaviour" would make an Agent
// generate rules from missing data.
func (s *Store) ListUserStates(ctx context.Context) ([]UserStateRow, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("list user_state: store is closed")
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT u.tmdb_id, u.favorited, u.watched_to, u.last_seen,
       t.name_zh, t.name_en, t.year, t.media_type, t.state
FROM user_state AS u
LEFT JOIN title AS t ON t.tmdb_id = u.tmdb_id
ORDER BY (CASE WHEN u.favorited = 1 THEN 0 ELSE 1 END),
         (CASE WHEN u.watched_to IS NULL THEN 1 ELSE 0 END),
         COALESCE(u.watched_to, 0) DESC,
         u.tmdb_id`)
	if err != nil {
		return nil, fmt.Errorf("list user_state: %w", err)
	}
	defer rows.Close()

	out := make([]UserStateRow, 0, 32)
	for rows.Next() {
		var row UserStateRow
		if err := rows.Scan(&row.TMDBID, &row.Favorited, &row.WatchedTo, &row.LastSeen,
			&row.NameZH, &row.NameEN, &row.Year, &row.MediaType, &row.State); err != nil {
			return nil, fmt.Errorf("list user_state: scan: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list user_state: %w", err)
	}
	return out, nil
}
