package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// PutAlias records (or replaces) the mapping from a raw title to a TMDB ID.
func (s *Store) PutAlias(ctx context.Context, raw string, tmdbID int64, note string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO alias (raw, tmdb_id, note)
VALUES (?, ?, ?)
ON CONFLICT(raw) DO UPDATE SET tmdb_id = excluded.tmdb_id, note = excluded.note`,
		raw, tmdbID, note)
	if err != nil {
		return fmt.Errorf("put alias %q: %w", raw, err)
	}
	return nil
}

// A translated work can share its original title with another registry entry.
func (s *Store) AddOriginalName(ctx context.Context, raw string, tmdbID int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO alias (raw,tmdb_id,note)
VALUES (?,?,'tmdb original_name') ON CONFLICT(raw) DO NOTHING`, raw, tmdbID)
	return err
}

// GetAlias looks up the TMDB ID of a raw title. found is false when the alias
// does not exist or exists without a TMDB ID.
func (s *Store) GetAlias(ctx context.Context, raw string) (int64, bool, error) {
	var tmdbID *int64
	err := s.db.QueryRowContext(ctx, `
SELECT tmdb_id
FROM alias
WHERE raw = ?`, raw).Scan(&tmdbID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get alias %q: %w", raw, err)
	}
	if tmdbID == nil {
		return 0, false, nil
	}
	return *tmdbID, true, nil
}

// AliasKind says where an alias row came from. The table has three writers
// with different trust levels, so a consumer that treats every row as "the
// operator confirmed this name" would be wrong:
//
//   - AliasKindExternal: internal/discover's dedupe keys
//     ("discover:douban:37042229"), written together with a negative temporary
//     TMDB ID. Raw is an identifier, not a title.
//   - AliasKindAccepted: the match layer accepted an automatic match
//     (note "tmdb score=…") or a corrections.yaml rule hit (note
//     "correction <pattern>").
//   - AliasKindConfirmed: a human wrote it through `rk match confirm`
//     (note "confirmed from decision_queue #N" or the operator's --note) or
//     through a direct PutAlias call.
type AliasKind string

const (
	AliasKindExternal  AliasKind = "external"
	AliasKindAccepted  AliasKind = "accepted"
	AliasKindConfirmed AliasKind = "confirmed"
)

// AliasRef is one alias row with the provenance a caller needs to decide
// whether Raw may be used as a title.
type AliasRef struct {
	Raw  string
	Note string
	Kind AliasKind
}

// classifyAlias derives the provenance from what the writers actually store:
// the key shape (discover keys are prefixed and carry a negative TMDB ID) and
// the note prefix written by internal/match.
func classifyAlias(raw string, tmdbID *int64, note string) AliasKind {
	note = strings.TrimSpace(note)
	switch {
	case strings.HasPrefix(raw, "discover:"),
		tmdbID == nil, tmdbID != nil && *tmdbID < 0:
		return AliasKindExternal
	case strings.HasPrefix(note, "tmdb "), strings.HasPrefix(note, "tmdb_auto score="), strings.HasPrefix(note, "correction "):
		return AliasKindAccepted
	default:
		return AliasKindConfirmed
	}
}

// ListAliasesByTitle returns the alias rows recorded for one TMDB ID, ordered by
// raw text so repeated runs produce the same list. Every row is returned with
// its kind: filtering out AliasKindExternal is the caller's decision, because
// only the caller knows whether it wants identifiers or titles.
func (s *Store) ListAliasesByTitle(ctx context.Context, tmdbID int64) ([]AliasRef, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT raw, tmdb_id, COALESCE(note, '')
FROM alias
WHERE tmdb_id = ?
ORDER BY raw`, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("list aliases of title %d: %w", tmdbID, err)
	}
	defer rows.Close()

	var aliases []AliasRef
	for rows.Next() {
		var (
			raw   string
			rowID *int64
			note  string
		)
		if err := rows.Scan(&raw, &rowID, &note); err != nil {
			return nil, fmt.Errorf("scan alias of title %d: %w", tmdbID, err)
		}
		aliases = append(aliases, AliasRef{Raw: raw, Note: note, Kind: classifyAlias(raw, rowID, note)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list aliases of title %d: %w", tmdbID, err)
	}
	return aliases, nil
}
