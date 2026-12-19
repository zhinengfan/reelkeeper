package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// scanner is satisfied by *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// CreateTitle inserts a title row. It returns ErrExists when tmdb_id is
// already present; no column is defaulted or interpreted here.
func (s *Store) CreateTitle(ctx context.Context, title *registry.Title) error {
	if title == nil {
		return errors.New("create title: nil title")
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO title (
  tmdb_id, media_type, name_zh, name_en, year, origin, genres, keywords,
  popularity, state, discovered_from, discovered_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		title.TMDBID,
		title.MediaType,
		title.NameZH,
		title.NameEN,
		title.Year,
		title.Origin,
		title.Genres,
		title.Keywords,
		title.Popularity,
		string(title.State),
		title.DiscoveredFrom,
		title.DiscoveredAt,
		title.UpdatedAt,
	)
	if err != nil {
		if isConstraintViolation(err) {
			return fmt.Errorf("create title %d: %w", title.TMDBID, ErrExists)
		}
		return fmt.Errorf("create title %d: %w", title.TMDBID, err)
	}
	return nil
}

// GetTitle loads one title by TMDB ID. It returns ErrNotFound when the ID is
// unknown.
func (s *Store) GetTitle(ctx context.Context, tmdbID int64) (*registry.Title, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT tmdb_id, media_type, name_zh, name_en, year, origin, genres, keywords,
       popularity, state, discovered_from, discovered_at, updated_at
FROM title
WHERE tmdb_id = ?`, tmdbID)

	title, err := scanTitle(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get title %d: %w", tmdbID, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get title %d: %w", tmdbID, err)
	}
	return &title, nil
}

// ListTitlesByState returns the titles currently in state, ordered by TMDB ID.
// A limit <= 0 means "no limit".
func (s *Store) ListTitlesByState(ctx context.Context, state registry.State, limit int) ([]registry.Title, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT tmdb_id, media_type, name_zh, name_en, year, origin, genres, keywords,
       popularity, state, discovered_from, discovered_at, updated_at
FROM title
WHERE state = ?
ORDER BY tmdb_id
LIMIT ?`, string(state), normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list titles in state %s: %w", state, err)
	}
	defer rows.Close()

	var titles []registry.Title
	for rows.Next() {
		title, err := scanTitle(rows)
		if err != nil {
			return nil, fmt.Errorf("list titles in state %s: scan row: %w", state, err)
		}
		titles = append(titles, title)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list titles in state %s: %w", state, err)
	}
	return titles, nil
}

// ListTitlesMatching returns every registry title whose Chinese/English name
// or a trusted alias matches one of names (case-insensitive). Year, when
// positive, is an additional hard filter used to disambiguate same-name works.
// It is read-only and never invents a title: the caller decides whether the
// result is unique. Results are ordered by tmdb_id so an ambiguous match is
// reported in a stable order.
func (s *Store) ListTitlesMatching(ctx context.Context, names []string, year int) ([]registry.Title, error) {
	if len(names) == 0 {
		return nil, nil
	}
	query := `
SELECT DISTINCT t.tmdb_id, t.media_type, t.name_zh, t.name_en, t.year, t.origin,
       t.genres, t.keywords, t.popularity, t.state, t.discovered_from,
       t.discovered_at, t.updated_at
FROM title t
LEFT JOIN alias a ON a.tmdb_id = t.tmdb_id AND a.tmdb_id >= 0 AND a.raw NOT GLOB 'discover:*'
WHERE (`
	args := make([]any, 0, len(names)*3+1)
	clauses := 0
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if clauses > 0 {
			query += ` OR `
		}
		clauses++
		query += `lower(t.name_zh) = lower(?) OR lower(t.name_en) = lower(?) OR lower(a.raw) = lower(?)`
		args = append(args, name, name, name)
	}
	if len(args) == 0 {
		return nil, nil
	}
	query += `)`
	if year > 0 {
		query += ` AND t.year = ?`
		args = append(args, year)
	}
	query += ` ORDER BY t.tmdb_id`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list titles matching: %w", err)
	}
	defer rows.Close()
	var out []registry.Title
	for rows.Next() {
		title, err := scanTitle(rows)
		if err != nil {
			return nil, fmt.Errorf("list titles matching: scan row: %w", err)
		}
		out = append(out, title)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list titles matching: %w", err)
	}
	return out, nil
}

// TransitionTitle moves a title from its current state to to.
//
// The move is only attempted when registry.ValidTransition accepts it; an
// illegal move returns ErrInvalidTransition and leaves both the title row and
// the event stream untouched. A legal move updates state and updated_at and
// appends one event with topic "title.<to, lower case>" in the same
// transaction, so the two can never diverge.
//
// The store does not judge whether the move makes sense for the product — it
// only enforces the edges allowed by registry.ValidTransition.
func (s *Store) TransitionTitle(ctx context.Context, tmdbID int64, to registry.State) error {
	_, err := s.TransitionTitleWithEvent(ctx, tmdbID, to)
	return err
}

// TransitionTitleWithEvent is TransitionTitle plus the id of the event row it
// appended inside the same transaction.
//
// The delivery layer (events.Bus.EmitDelivered) has to put a real event id into
// the webhook body, and the transition event is written here rather than by the
// bus. Returning the id from the exact INSERT avoids a second "find the newest
// row" query and the race that comes with it. TransitionTitle keeps its
// signature for callers that do not deliver anything.
func (s *Store) TransitionTitleWithEvent(ctx context.Context, tmdbID int64, to registry.State) (int64, error) {
	return s.transitionTitleWithEvent(ctx, tmdbID, to, nil)
}

// A queue retry closes its decision against the current state in the same transaction.
// A title already at the retry target needs no additional transition event.
func (s *Store) transitionTitleWithEvent(ctx context.Context, tmdbID int64, to registry.State, closeDecision func(*sql.Tx, registry.State) error) (int64, error) {
	var eventID int64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT state FROM title WHERE tmdb_id = ?`, tmdbID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("transition title %d: %w", tmdbID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("transition title %d: read current state: %w", tmdbID, err)
		}

		from := registry.State(current)
		if closeDecision != nil {
			if err := closeDecision(tx, from); err != nil {
				return err
			}
			if from == to {
				return nil
			}
		}
		if !registry.ValidTransition(from, to) {
			return fmt.Errorf("transition title %d: cannot move from %s to %s: %w", tmdbID, from, to, ErrInvalidTransition)
		}

		if to == registry.StatePruned {
			intents, err := listTitleSaveIntents(ctx, tx, tmdbID)
			if err != nil {
				return err
			}
			if registry.SaveIntentsCoverTitle(intents, tmdbID) {
				return ErrSaveIntentProtected
			}
		}

		now := time.Now().Unix()
		result, err := tx.ExecContext(ctx, `
UPDATE title
SET state = ?, updated_at = ?
WHERE tmdb_id = ?`, string(to), now, tmdbID)
		if err != nil {
			return fmt.Errorf("transition title %d: update state: %w", tmdbID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("transition title %d: update state: %w", tmdbID, err)
		}
		if affected == 0 {
			return fmt.Errorf("transition title %d: %w", tmdbID, ErrNotFound)
		}

		eventPayload, err := marshalPayload(transitionPayload{
			TMDBID: tmdbID,
			From:   from.String(),
			To:     to.String(),
		})
		if err != nil {
			return fmt.Errorf("transition title %d: %w", tmdbID, err)
		}
		inserted, err := tx.ExecContext(ctx, `
INSERT INTO event (at, topic, payload)
VALUES (?, ?, ?)`, now, to.TitleTopic(), eventPayload)
		if err != nil {
			return fmt.Errorf("transition title %d: append event: %w", tmdbID, err)
		}
		eventID, err = inserted.LastInsertId()
		if err != nil {
			return fmt.Errorf("transition title %d: event id: %w", tmdbID, err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return eventID, nil
}

// transitionPayload is the JSON body written to the event stream on every
// state transition:
// {"tmdb_id":..., "from":"...", "to":"..."}.
type transitionPayload struct {
	TMDBID int64  `json:"tmdb_id"`
	From   string `json:"from"`
	To     string `json:"to"`
}

func scanTitle(row scanner) (registry.Title, error) {
	var title registry.Title
	err := row.Scan(
		&title.TMDBID,
		&title.MediaType,
		&title.NameZH,
		&title.NameEN,
		&title.Year,
		&title.Origin,
		&title.Genres,
		&title.Keywords,
		&title.Popularity,
		&title.State,
		&title.DiscoveredFrom,
		&title.DiscoveredAt,
		&title.UpdatedAt,
	)
	return title, err
}

// EnsureTitleMeta inserts a title when it is missing and otherwise fills only
// the descriptive columns that are still NULL. It never overwrites an existing
// name/year/origin (TMDB-scraped data is better than a raw filename) and never
// changes state: the lifecycle stays owned by registry.ValidTransition.
//
// created reports whether a new row was inserted.
func (s *Store) EnsureTitleMeta(ctx context.Context, title *registry.Title) (created bool, err error) {
	if title == nil {
		return false, errors.New("ensure title meta: nil title")
	}
	_, err = s.GetTitle(ctx, title.TMDBID)
	if errors.Is(err, ErrNotFound) {
		createErr := s.CreateTitle(ctx, title)
		if createErr == nil {
			return true, nil
		}
		if !errors.Is(createErr, ErrExists) {
			// Another writer inserted the row between GetTitle and CreateTitle;
			// fall through and fill its NULL columns instead of failing the match.
			return false, createErr
		}
	} else if err != nil {
		return false, err
	}

	updatedAt := title.UpdatedAt
	if updatedAt == nil {
		now := time.Now().Unix()
		updatedAt = &now
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE title
SET name_zh    = COALESCE(name_zh, ?),
    name_en    = COALESCE(name_en, ?),
    year       = COALESCE(year, ?),
    origin     = COALESCE(origin, ?),
    popularity = COALESCE(popularity, ?),
    updated_at = ?
WHERE tmdb_id = ?`,
		title.NameZH,
		title.NameEN,
		title.Year,
		title.Origin,
		title.Popularity,
		updatedAt,
		title.TMDBID,
	)
	if err != nil {
		return false, fmt.Errorf("ensure title meta %d: %w", title.TMDBID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("ensure title meta %d: %w", title.TMDBID, err)
	}
	if affected == 0 {
		return false, fmt.Errorf("ensure title meta %d: %w", title.TMDBID, ErrNotFound)
	}
	return false, nil
}
