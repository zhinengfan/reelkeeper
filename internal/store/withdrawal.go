package store

// persisted withdrawal markers. The marker is the authority that keeps a work/episode out of
// the media library: `rk library withdraw --apply` writes it *before* deleting any file, so an
// interrupted run still means "withdrawn", and every normal write and registration path consults it
// (lifecycle materialize/download guard, reconcile planner, migrate/verify, artifact INSERT). Restore
// is deliberately a soft state change, not a DELETE: `restored_at` is set and the row stays as
// history, which lets an old plan prove "the intent I approved was already restored" — a re-run after
// withdraw → restore → refill cannot silently withdraw again. The active scope is unique (partial
// index); restored rows accumulate per scope; a new preview after restore gets a new `intent_id`. No
// foreign key to title: it must be usable while the title row is being repaired, and a marker for a
// vanished title is stale data the list command reports, not a cascade delete.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Withdrawal intent errors. They are matched by the withdraw CLI so an old plan
// is refused with a precise message instead of a generic failure.
var (
	// ErrWithdrawalConflict means the scope already has an active marker created by
	// a different plan/intent. Applying this plan would overwrite someone else's
	// reviewed decision, so it is refused.
	ErrWithdrawalConflict = errors.New("withdrawal: scope already has a different active intent")
	// ErrWithdrawalRestored means this plan's intent (or the marker it was
	// previewed under) was restored after the plan was made. Re-applying the old
	// plan must not re-withdraw or delete files; a new preview is required.
	ErrWithdrawalRestored = errors.New("withdrawal: intent was restored; the old plan is stale")
)

// Withdrawal intent statuses returned by EnsureWithdrawalIntent.
const (
	WithdrawalIntentCreated = "created"
	WithdrawalIntentResumed = "resumed"
)

// AddWithdrawal persists one marker for callers that are not plan-bound (tests,
// fixtures, future admin tooling). Re-adding the same active scope is
// idempotent; a scope that was restored gets a *new* active row (history is
// kept), with a new id. The returned id is the active row; created reports
// whether this call inserted it.
//
// The withdraw CLI does not use this function: it uses EnsureWithdrawalIntent so
// an old plan cannot re-create a restored intent.
func (s *Store) AddWithdrawal(ctx context.Context, w registry.Withdrawal) (id int64, created bool, err error) {
	err = s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := validateNewWithdrawal(ctx, tx, w); err != nil {
			return err
		}
		active, err := s.findActiveWithdrawal(ctx, tx, w.Key())
		if err != nil {
			return err
		}
		if active != nil {
			_, err := tx.ExecContext(ctx, `UPDATE withdrawal SET media_type = ?, note = ?, updated_at = ? WHERE id = ?`,
				w.MediaType, w.Note, w.UpdatedAt, active.ID)
			if err != nil {
				return fmt.Errorf("update withdrawal tmdb=%d %s: %w", w.TMDBID, w.Label(), err)
			}
			id = active.ID
			return nil
		}
		id, err = s.insertWithdrawal(ctx, tx, w, "")
		created = err == nil
		return err
	})
	if err != nil {
		return 0, false, err
	}
	return id, created, nil
}

func validateNewWithdrawal(ctx context.Context, tx *sql.Tx, w registry.Withdrawal) error {
	if err := registry.ValidWithdrawal(&w); err != nil {
		return err
	}
	if w.Scope != registry.WithdrawalScopeEpisode {
		return nil
	}
	var movie bool
	err := tx.QueryRowContext(ctx, `
SELECT lower(trim(COALESCE(?, ''))) = 'movie' OR EXISTS (
  SELECT 1 FROM title WHERE tmdb_id = ? AND lower(trim(media_type)) = 'movie'
)`, w.MediaType, w.TMDBID).Scan(&movie)
	if err != nil {
		return fmt.Errorf("check withdrawal media type for tmdb=%d: %w", w.TMDBID, err)
	}
	if movie {
		return errors.New("withdrawal: a movie can only carry a title-scope marker")
	}
	return nil
}

// CheckWithdrawalIntent checks a saved plan without writing a marker. A
// nonzero id identifies the active marker the plan can resume.
func (s *Store) CheckWithdrawalIntent(ctx context.Context, key registry.WithdrawalKey, intent string, approvedActiveID, approvedRestoredID int64) (int64, error) {
	return s.checkWithdrawalIntent(ctx, s.db, key, intent, approvedActiveID, approvedRestoredID)
}

func (s *Store) checkWithdrawalIntent(ctx context.Context, q queryer, key registry.WithdrawalKey, intent string, approvedActiveID, approvedRestoredID int64) (int64, error) {
	if strings.TrimSpace(intent) == "" {
		return 0, errors.New("withdrawal: plan intent_id is empty")
	}
	latest, err := s.latestRestoredID(ctx, q, key)
	if err != nil {
		return 0, err
	}
	if latest != approvedRestoredID {
		return 0, ErrWithdrawalRestored
	}
	if latest != 0 {
		restored, err := s.findRestoredIntent(ctx, q, key, intent)
		if err != nil {
			return 0, err
		}
		if restored != nil {
			return 0, ErrWithdrawalRestored
		}
	}
	active, err := s.findActiveWithdrawal(ctx, q, key)
	if err != nil {
		return 0, err
	}
	if active == nil {
		if approvedActiveID != 0 {
			return 0, ErrWithdrawalRestored
		}
		return 0, nil
	}
	if active.ID == approvedActiveID || (active.IntentID != nil && *active.IntentID == intent) {
		return active.ID, nil
	}
	return 0, ErrWithdrawalConflict
}

// EnsureWithdrawalIntent repeats the history check in the same immediate
// transaction as the insert. Resuming a marker never changes its note or intent.
func (s *Store) EnsureWithdrawalIntent(ctx context.Context, w registry.Withdrawal, intentID string, approvedActiveID, approvedRestoredID int64) (int64, string, error) {
	var id int64
	var status string
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := validateNewWithdrawal(ctx, tx, w); err != nil {
			return err
		}
		active, err := s.checkWithdrawalIntent(ctx, tx, w.Key(), intentID, approvedActiveID, approvedRestoredID)
		if err != nil {
			return err
		}
		if active != 0 {
			id, status = active, WithdrawalIntentResumed
			return nil
		}
		id, err = s.insertWithdrawal(ctx, tx, w, intentID)
		status = WithdrawalIntentCreated
		return err
	})
	if err != nil {
		return 0, "", err
	}
	return id, status, nil
}

// IsWithdrawalWriteRefused distinguishes a rejected row from an unreliable
// database. The caller can continue with other targets only in the first case.
func IsWithdrawalWriteRefused(err error) bool {
	return errors.Is(err, ErrVersionConflict) || isConstraintViolation(err)
}

// ListWithdrawals returns the *active* markers, ordered by id. tmdbID 0 means
// every work; a positive id limits the result. Restored history is not returned
// (it exists only to protect old plans); the query is read-only and works on
// OpenReadOnly.
func (s *Store) ListWithdrawals(ctx context.Context, tmdbID int64) ([]registry.Withdrawal, error) {
	return s.listWithdrawals(ctx, s.db, tmdbID, false)
}

// ListWithdrawalHistory returns every marker including restored rows, newest
// first. It is for diagnostics only; writes/guards use ListWithdrawals.
func (s *Store) ListWithdrawalHistory(ctx context.Context, tmdbID int64) ([]registry.Withdrawal, error) {
	return s.listWithdrawals(ctx, s.db, tmdbID, true)
}

func (s *Store) listWithdrawals(ctx context.Context, q queryer, tmdbID int64, includeRestored bool) ([]registry.Withdrawal, error) {
	query := `
SELECT id, tmdb_id, media_type, scope, season, episode, intent_id, note, created_at, updated_at, restored_at
FROM withdrawal`
	clauses := make([]string, 0, 2)
	args := []any{}
	if tmdbID != 0 {
		clauses = append(clauses, "tmdb_id = ?")
		args = append(args, tmdbID)
	}
	if !includeRestored {
		clauses = append(clauses, "restored_at IS NULL")
	}
	if len(clauses) > 0 {
		query += `
WHERE ` + strings.Join(clauses, " AND ")
	}
	query += `
ORDER BY id`
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list withdrawals (tmdb=%d): %w", tmdbID, err)
	}
	defer rows.Close()

	var out []registry.Withdrawal
	for rows.Next() {
		w, err := scanWithdrawal(rows)
		if err != nil {
			return nil, fmt.Errorf("list withdrawals (tmdb=%d): %w", tmdbID, err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list withdrawals (tmdb=%d): %w", tmdbID, err)
	}
	return out, nil
}

// WithdrawalBlocks reports whether the active markers cover
// (tmdbID, season, episode). A title-scope marker covers every coordinate; an
// episode-scope marker only matches a positive (season, episode). Restored
// markers never block.
func (s *Store) WithdrawalBlocks(ctx context.Context, tmdbID int64, season, episode int) (bool, error) {
	var blocked bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM withdrawal
  WHERE tmdb_id = ?
    AND restored_at IS NULL
    AND (scope = 'title'
      OR (scope = 'episode' AND season IS ? AND episode IS ?))
)`, tmdbID, season, episode).Scan(&blocked)
	if err != nil {
		return false, fmt.Errorf("check withdrawal tmdb=%d S%02dE%02d: %w", tmdbID, season, episode, err)
	}
	return blocked, nil
}

// RestoreWithdrawalChecked soft-restores exactly the marker the caller
// inspected. The predicate is the row identity (id + scope key) and
// `restored_at IS NULL`, so a marker that was removed and re-created between
// preview and apply has a new id and is not touched. It returns false when no
// active row matched, which is the idempotent "already restored" answer.
func (s *Store) RestoreWithdrawalChecked(ctx context.Context, w registry.Withdrawal, at int64) (bool, error) {
	if w.ID <= 0 {
		return false, errors.New("restore withdrawal: id is zero")
	}
	if err := registry.ValidWithdrawal(&w); err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE withdrawal
SET restored_at = ?, updated_at = ?
WHERE id = ?
  AND tmdb_id = ?
  AND scope = ?
  AND season IS ?
  AND episode IS ?
  AND restored_at IS NULL`,
		at, at, w.ID, w.TMDBID, w.Scope, w.Season, w.Episode)
	if err != nil {
		return false, fmt.Errorf("restore withdrawal %d: %w", w.ID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("restore withdrawal %d: rows affected: %w", w.ID, err)
	}
	return affected > 0, nil
}

// findActiveWithdrawal reads the active marker for a scope key. Nil = no active
// row (a restored row may still exist).
func (s *Store) findActiveWithdrawal(ctx context.Context, q queryer, key registry.WithdrawalKey) (*registry.Withdrawal, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, tmdb_id, media_type, scope, season, episode, intent_id, note, created_at, updated_at, restored_at
FROM withdrawal
WHERE tmdb_id = ? AND scope = ? AND season IS ? AND episode IS ? AND restored_at IS NULL`,
		key.TMDBID, key.Scope, nullableInt(key.Season, key.Scope == registry.WithdrawalScopeEpisode),
		nullableInt(key.Episode, key.Scope == registry.WithdrawalScopeEpisode))
	w, err := scanWithdrawalRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read active withdrawal tmdb=%d %s: %w", key.TMDBID, key.Scope, err)
	}
	return w, nil
}

// latestRestoredID returns the highest restored row id for a scope (0 = none).
func (s *Store) latestRestoredID(ctx context.Context, q queryer, key registry.WithdrawalKey) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, `
SELECT COALESCE(MAX(id), 0) FROM withdrawal
WHERE tmdb_id = ? AND scope = ? AND season IS ? AND episode IS ? AND restored_at IS NOT NULL`,
		key.TMDBID, key.Scope, nullableInt(key.Season, key.Scope == registry.WithdrawalScopeEpisode),
		nullableInt(key.Episode, key.Scope == registry.WithdrawalScopeEpisode)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("read restored history id: %w", err)
	}
	return id, nil
}

// LatestRestoredWithdrawalID is the read side used by the withdraw preview to put
// the current history version into the plan.
func (s *Store) LatestRestoredWithdrawalID(ctx context.Context, tmdbID int64, scope string, season, episode int) (int64, error) {
	key := registry.WithdrawalKey{TMDBID: tmdbID, Scope: scope, Season: season, Episode: episode}
	return s.latestRestoredID(ctx, s.db, key)
}

// findRestoredIntent looks for a restored row carrying this plan intent.
func (s *Store) findRestoredIntent(ctx context.Context, q queryer, key registry.WithdrawalKey, intentID string) (*registry.Withdrawal, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, tmdb_id, media_type, scope, season, episode, intent_id, note, created_at, updated_at, restored_at
FROM withdrawal
WHERE tmdb_id = ? AND scope = ? AND season IS ? AND episode IS ?
  AND intent_id = ? AND restored_at IS NOT NULL
ORDER BY id DESC
LIMIT 1`,
		key.TMDBID, key.Scope, nullableInt(key.Season, key.Scope == registry.WithdrawalScopeEpisode),
		nullableInt(key.Episode, key.Scope == registry.WithdrawalScopeEpisode), intentID)
	w, err := scanWithdrawalRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read restored withdrawal intent: %w", err)
	}
	return w, nil
}

// insertWithdrawal inserts one active row and returns its id. intentID empty
// means "not plan-bound" (AddWithdrawal / fixtures).
func (s *Store) insertWithdrawal(ctx context.Context, tx *sql.Tx, w registry.Withdrawal, intentID string) (int64, error) {
	var intent any
	if strings.TrimSpace(intentID) != "" {
		intent = strings.TrimSpace(intentID)
	}
	if w.IntentID != nil && strings.TrimSpace(*w.IntentID) != "" {
		intent = strings.TrimSpace(*w.IntentID)
	}
	result, err := tx.ExecContext(ctx, `
INSERT INTO withdrawal (tmdb_id, media_type, scope, season, episode, intent_id, note, created_at, updated_at, restored_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
		w.TMDBID, w.MediaType, w.Scope, w.Season, w.Episode, intent, w.Note, w.CreatedAt, w.UpdatedAt)
	if err != nil {
		return 0, fmt.Errorf("insert withdrawal tmdb=%d %s: %w", w.TMDBID, w.Label(), err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("insert withdrawal: rows affected: %w", err)
	}
	if affected != 1 {
		return 0, ErrVersionConflict
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("insert withdrawal tmdb=%d %s: last insert id: %w", w.TMDBID, w.Label(), err)
	}
	return id, nil
}

// scanWithdrawal scans a full withdrawal row in the canonical column order.
func scanWithdrawal(rows *sql.Rows) (registry.Withdrawal, error) {
	var w registry.Withdrawal
	err := rows.Scan(&w.ID, &w.TMDBID, &w.MediaType, &w.Scope, &w.Season, &w.Episode,
		&w.IntentID, &w.Note, &w.CreatedAt, &w.UpdatedAt, &w.RestoredAt)
	return w, err
}

// scanWithdrawalRow is scanWithdrawal for a single QueryRow.
func scanWithdrawalRow(row *sql.Row) (*registry.Withdrawal, error) {
	var w registry.Withdrawal
	err := row.Scan(&w.ID, &w.TMDBID, &w.MediaType, &w.Scope, &w.Season, &w.Episode,
		&w.IntentID, &w.Note, &w.CreatedAt, &w.UpdatedAt, &w.RestoredAt)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// nullableInt maps a key's zero coordinate back to NULL for a title marker and
// to a pointer for an episode marker.
func nullableInt(value int, real bool) any {
	if !real {
		return nil
	}
	return value
}

// CheckActiveWithdrawal verifies that the same marker still owns this scope
// before a destructive step. A restored and re-created marker has a new id.
func (s *Store) CheckActiveWithdrawal(ctx context.Context, key registry.WithdrawalKey, id int64) error {
	active, err := s.findActiveWithdrawal(ctx, s.db, key)
	if err != nil {
		return err
	}
	if active == nil {
		return ErrWithdrawalRestored
	}
	if active.ID != id {
		return ErrWithdrawalConflict
	}
	return nil
}
