package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// CreateSaveIntent accepts only a manual "on". Only the favorite sync
// transaction can issue a follow_favorite grant.
func (s *Store) CreateSaveIntent(ctx context.Context, intent registry.LocalSaveIntent) (registry.LocalSaveIntent, error) {
	if !registry.SaveModeEnabled(intent.Mode) {
		return registry.LocalSaveIntent{}, ErrSaveModeUnsupported
	}
	if intent.MinQuality != "" {
		if err := rules.ValidateQuality(intent.TargetQuality, intent.MinQuality); err != nil {
			return registry.LocalSaveIntent{}, err
		}
	}
	return s.createManualDecision(ctx, intent)
}

// CreateSaveOff records a persistent manual veto at the specified scope.
// Canceling an individual download does not imply this decision.
func (s *Store) CreateSaveOff(ctx context.Context, key registry.SaveIntentKey) (registry.LocalSaveIntent, error) {
	intent := registry.LocalSaveIntent{TMDBID: key.TMDBID, MediaType: key.MediaType, Scope: key.Scope, Mode: registry.SaveModeOff}
	if key.Season != 0 {
		intent.Season = &key.Season
	}
	if key.Episode != 0 {
		intent.Episode = &key.Episode
	}
	return s.createManualDecision(ctx, intent)
}

// PreviewSaveOff returns the ID of the follow plan this block would end, or zero.
// A pause is a manual decision, even on a plan created by favorite sync.
func (s *Store) PreviewSaveOff(ctx context.Context, key registry.SaveIntentKey) (int64, error) {
	return checkSaveOff(ctx, s.db, key)
}

func checkSaveOff(ctx context.Context, q queryer, key registry.SaveIntentKey) (int64, error) {
	rows, err := querySaveIntents(ctx, q, `tmdb_id=? AND media_type=? AND scope=?
AND COALESCE(season,0)=? AND COALESCE(episode,0)=? AND state IN ('active','paused')`,
		key.TMDBID, key.MediaType, key.Scope, key.Season, key.Episode)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	current := &rows[0]
	if current.Scope == registry.SaveScopeTitle && current.Mode == registry.SaveModeFollowFavorite && current.State == registry.SaveIntentActive {
		return current.ID, nil
	}
	return 0, fmt.Errorf("decision id=%d revision=%d %w at this scope", current.ID, current.Revision, ErrExists)
}

func (s *Store) createManualDecision(ctx context.Context, intent registry.LocalSaveIntent) (registry.LocalSaveIntent, error) {
	if intent.FavoriteGeneration != nil || len(intent.AllowedSeasons) != 0 || intent.CanceledAt != nil || intent.EndReason != "" {
		return registry.LocalSaveIntent{}, ErrInvalidTransition
	}
	if intent.State == "" {
		intent.State = registry.SaveIntentActive
	}
	if intent.State != registry.SaveIntentActive {
		return registry.LocalSaveIntent{}, fmt.Errorf("create save intent tmdb=%d: new intent must be active: %w",
			intent.TMDBID, ErrInvalidTransition)
	}
	if err := registry.ValidSaveIntent(&intent); err != nil {
		return registry.LocalSaveIntent{}, err
	}
	if intent.Revision == 0 {
		intent.Revision = 1
	}
	if intent.Revision != 1 {
		return registry.LocalSaveIntent{}, fmt.Errorf("create save intent tmdb=%d: new intent revision must be 1", intent.TMDBID)
	}
	now := time.Now().Unix()
	if intent.CreatedAt == 0 {
		intent.CreatedAt = now
	}
	if intent.UpdatedAt == 0 {
		intent.UpdatedAt = now
	}

	var out registry.LocalSaveIntent
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if intent.Mode == registry.SaveModeOff {
			if _, err := checkSaveOff(ctx, tx, intent.Key()); err != nil {
				return err
			}
		}
		if intent.Scope == registry.SaveScopeTitle {
			if err := retireFollowForManual(ctx, tx, intent.TMDBID, intent.MediaType, now); err != nil {
				return err
			}
		}
		var err error
		out, err = insertSaveIntent(ctx, tx, intent)
		return err
	})
	return out, err
}

func insertSaveIntent(ctx context.Context, tx *sql.Tx, intent registry.LocalSaveIntent) (registry.LocalSaveIntent, error) {
	seasons, err := json.Marshal(intent.AllowedSeasons)
	if err != nil {
		return registry.LocalSaveIntent{}, err
	}
	result, err := tx.ExecContext(ctx, `
INSERT INTO local_save_intent (
  tmdb_id, media_type, scope, season, episode, mode, target_quality,
  state, revision, created_at, updated_at, favorite_generation, allowed_seasons, min_quality
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		intent.TMDBID, intent.MediaType, intent.Scope, intent.Season, intent.Episode,
		intent.Mode, intent.TargetQuality, intent.State, intent.Revision,
		intent.CreatedAt, intent.UpdatedAt, intent.FavoriteGeneration, string(seasons), intent.MinQuality)
	if err != nil {
		if isConstraintViolation(err) {
			return registry.LocalSaveIntent{}, fmt.Errorf("create save intent tmdb=%d %s: %w",
				intent.TMDBID, intent.Scope, ErrExists)
		}
		return registry.LocalSaveIntent{}, fmt.Errorf("create save intent tmdb=%d: %w", intent.TMDBID, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return registry.LocalSaveIntent{}, fmt.Errorf("create save intent tmdb=%d: last insert id: %w", intent.TMDBID, err)
	}
	intent.ID = id
	return intent, nil
}

// GetSaveIntent returns one intent by id.
func (s *Store) GetSaveIntent(ctx context.Context, id int64) (registry.LocalSaveIntent, error) {
	return getSaveIntent(ctx, s.db, id)
}

func getSaveIntent(ctx context.Context, q queryer, id int64) (registry.LocalSaveIntent, error) {
	rows, err := querySaveIntents(ctx, q, "id = ?", id)
	if err != nil {
		return registry.LocalSaveIntent{}, err
	}
	if len(rows) == 0 {
		return registry.LocalSaveIntent{}, fmt.Errorf("save intent %d: %w", id, ErrNotFound)
	}
	return rows[0], nil
}

// ListSaveIntents returns intents oldest first. tmdbID 0 means every work;
// includeCanceled includes the history a planner normally ignores.
func (s *Store) ListSaveIntents(ctx context.Context, tmdbID int64, includeCanceled bool) ([]registry.LocalSaveIntent, error) {
	where := `(? = 0 OR tmdb_id = ?)`
	if !includeCanceled {
		where += ` AND state <> 'canceled'`
	}
	return querySaveIntents(ctx, s.db, where, tmdbID, tmdbID)
}

// An orphaned artifact has no known media type, so keep same-ID protection.
func listTitleSaveIntents(ctx context.Context, db queryer, tmdbID int64) ([]registry.LocalSaveIntent, error) {
	return querySaveIntents(ctx, db, `tmdb_id = ? AND state <> 'canceled'
  AND NOT EXISTS (
    SELECT 1 FROM title t WHERE t.tmdb_id = local_save_intent.tmdb_id
      AND t.media_type IN ('movie', 'tv') AND t.media_type <> local_save_intent.media_type
  )`, tmdbID)
}

func querySaveIntents(ctx context.Context, db queryer, where string, args ...any) ([]registry.LocalSaveIntent, error) {
	current, err := hasFavoriteSchema(ctx, db)
	if err != nil {
		return nil, err
	}
	columns := "NULL, '[]', '', ''"
	if current {
		columns = "favorite_generation, allowed_seasons, min_quality, end_reason"
	}
	rows, err := db.QueryContext(ctx, `
SELECT id, tmdb_id, media_type, scope, season, episode, mode, target_quality,
       state, revision, created_at, updated_at, canceled_at, `+columns+`
FROM local_save_intent
WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list save intents: %w", err)
	}
	defer rows.Close()

	var out []registry.LocalSaveIntent
	for rows.Next() {
		var intent registry.LocalSaveIntent
		var seasons string
		if err := rows.Scan(&intent.ID, &intent.TMDBID, &intent.MediaType, &intent.Scope,
			&intent.Season, &intent.Episode, &intent.Mode, &intent.TargetQuality,
			&intent.State, &intent.Revision, &intent.CreatedAt, &intent.UpdatedAt,
			&intent.CanceledAt, &intent.FavoriteGeneration, &seasons, &intent.MinQuality, &intent.EndReason); err != nil {
			return nil, fmt.Errorf("list save intents: scan row: %w", err)
		}
		if err := json.Unmarshal([]byte(seasons), &intent.AllowedSeasons); err != nil {
			return nil, fmt.Errorf("save intent %d: allowed seasons: %w", intent.ID, err)
		}
		out = append(out, intent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list save intents: %w", err)
	}
	return out, nil
}

// WithUnprotectedSaveCoordinate holds the SQLite writer reservation across the
// final intent check and a bounded file operation. The callback must not use
// the Store: another connection cannot write until this transaction ends.
func (s *Store) WithUnprotectedSaveCoordinate(ctx context.Context, tmdbID int64, season, episode int, apply func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// database/sql rolls back automatically when the transaction context is
	// canceled. Keep the reservation until the filesystem operation returns.
	return s.withUnprotectedSaveCoordinate(context.WithoutCancel(ctx), tmdbID, season, episode, func(_ *sql.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return apply()
	})
}

func (s *Store) withUnprotectedSaveCoordinate(ctx context.Context, tmdbID int64, season, episode int, apply func(*sql.Tx) error) error {
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		protected, err := saveProtected(ctx, tx, tmdbID, season, episode)
		if err != nil {
			return err
		}
		if protected {
			return ErrSaveIntentProtected
		}
		return apply(tx)
	})
}

// PauseSaveIntent moves an active intent to paused with a revision CAS. Pausing
// stops new work; it never touches local files.
func (s *Store) PauseSaveIntent(ctx context.Context, id, expectedRevision int64) (registry.LocalSaveIntent, error) {
	var out registry.LocalSaveIntent
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := getSaveIntent(ctx, tx, id)
		if err != nil {
			return err
		}
		if !registry.ValidSaveIntentTransition(current.State, registry.SaveIntentPaused) {
			return fmt.Errorf("pause save intent %d from %s: %w", id, current.State, ErrInvalidTransition)
		}
		if current.Revision != expectedRevision {
			return fmt.Errorf("pause save intent %d revision %d (want %d): %w",
				id, current.Revision, expectedRevision, ErrVersionConflict)
		}
		result, err := tx.ExecContext(ctx, `
UPDATE local_save_intent
SET state = ?, revision = revision + 1, updated_at = ?
WHERE id = ? AND revision = ? AND state = ?`,
			registry.SaveIntentPaused, time.Now().Unix(), id, expectedRevision, registry.SaveIntentActive)
		if err != nil {
			return fmt.Errorf("pause save intent %d: %w", id, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("pause save intent %d: rows affected: %w", id, err)
		}
		if affected == 0 {
			return fmt.Errorf("pause save intent %d: %w", id, ErrVersionConflict)
		}
		out, err = getSaveIntent(ctx, tx, id)
		return err
	})
	return out, err
}

// CancelSaveIntent cancels an active or paused intent with a revision CAS.
// Canceling stops new work; it never deletes local files.
func (s *Store) CancelSaveIntent(ctx context.Context, id, expectedRevision int64) (registry.LocalSaveIntent, error) {
	var out registry.LocalSaveIntent
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := getSaveIntent(ctx, tx, id)
		if err != nil {
			return err
		}
		if !registry.ValidSaveIntentTransition(current.State, registry.SaveIntentCanceled) {
			return fmt.Errorf("cancel save intent %d from %s: %w", id, current.State, ErrInvalidTransition)
		}
		if current.Revision != expectedRevision {
			return fmt.Errorf("cancel save intent %d revision %d (want %d): %w",
				id, current.Revision, expectedRevision, ErrVersionConflict)
		}
		now := time.Now().Unix()
		result, err := tx.ExecContext(ctx, `
UPDATE local_save_intent
SET state = ?, revision = revision + 1, updated_at = ?, canceled_at = ?
WHERE id = ? AND revision = ? AND state IN (?, ?)`,
			registry.SaveIntentCanceled, now, now, id, expectedRevision,
			registry.SaveIntentActive, registry.SaveIntentPaused)
		if err != nil {
			return fmt.Errorf("cancel save intent %d: %w", id, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("cancel save intent %d: rows affected: %w", id, err)
		}
		if affected == 0 {
			return fmt.Errorf("cancel save intent %d: %w", id, ErrVersionConflict)
		}
		if current.Mode == registry.SaveModeFollowFavorite && current.FavoriteGeneration != nil {
			if err := markManual(ctx, tx, current.TMDBID, current.MediaType, current.FavoriteGeneration); err != nil {
				return err
			}
		}
		out, err = getSaveIntent(ctx, tx, id)
		return err
	})
	return out, err
}

// AddExclusion persists one active "do not auto-save" marker. Re-adding the
// same active coordinate is idempotent; a restored coordinate gets a new active
// row so the history stays intact.
func (s *Store) AddExclusion(ctx context.Context, exclusion registry.LocalSaveExclusion) (id int64, created bool, err error) {
	if err := registry.ValidSaveExclusion(&exclusion); err != nil {
		return 0, false, err
	}
	if exclusion.CreatedAt == 0 {
		exclusion.CreatedAt = time.Now().Unix()
	}
	err = s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
INSERT INTO local_save_exclusion (tmdb_id, media_type, season, episode, reason, created_at, restored_at)
VALUES (?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT DO NOTHING`,
			exclusion.TMDBID, exclusion.MediaType, exclusion.Season, exclusion.Episode,
			exclusion.Reason, exclusion.CreatedAt)
		if err != nil {
			return fmt.Errorf("add exclusion tmdb=%d: %w", exclusion.TMDBID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("add exclusion tmdb=%d: rows affected: %w", exclusion.TMDBID, err)
		}
		active, err := findActiveExclusion(ctx, tx, exclusion)
		if err != nil {
			return err
		}
		if active == nil {
			return fmt.Errorf("add exclusion tmdb=%d: active row not found after insert", exclusion.TMDBID)
		}
		id, created = active.ID, affected > 0
		return nil
	})
	return id, created, err
}

// RestoreExclusion soft-restores exactly one active marker. It returns false
// when the row was already restored or does not exist.
func (s *Store) RestoreExclusion(ctx context.Context, id, at int64) (bool, error) {
	if id <= 0 {
		return false, errors.New("restore exclusion: id is zero")
	}
	if at == 0 {
		at = time.Now().Unix()
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE local_save_exclusion
SET restored_at = ?
WHERE id = ? AND restored_at IS NULL`, at, id)
	if err != nil {
		return false, fmt.Errorf("restore exclusion %d: %w", id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("restore exclusion %d: rows affected: %w", id, err)
	}
	return affected > 0, nil
}

// ListExclusions returns active markers by default; includeRestored adds the
// history. tmdbID 0 means every work.
func (s *Store) ListExclusions(ctx context.Context, tmdbID int64, includeRestored bool) ([]registry.LocalSaveExclusion, error) {
	query := `
SELECT id, tmdb_id, media_type, season, episode, reason, created_at, restored_at
FROM local_save_exclusion
WHERE (? = 0 OR tmdb_id = ?)`
	args := []any{tmdbID, tmdbID}
	if !includeRestored {
		query += `
  AND restored_at IS NULL`
	}
	query += `
ORDER BY id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list exclusions (tmdb=%d): %w", tmdbID, err)
	}
	defer rows.Close()

	var out []registry.LocalSaveExclusion
	for rows.Next() {
		var exclusion registry.LocalSaveExclusion
		if err := rows.Scan(&exclusion.ID, &exclusion.TMDBID, &exclusion.MediaType,
			&exclusion.Season, &exclusion.Episode, &exclusion.Reason,
			&exclusion.CreatedAt, &exclusion.RestoredAt); err != nil {
			return nil, fmt.Errorf("list exclusions (tmdb=%d): scan row: %w", tmdbID, err)
		}
		out = append(out, exclusion)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list exclusions (tmdb=%d): %w", tmdbID, err)
	}
	return out, nil
}

func findActiveExclusion(ctx context.Context, q queryer, exclusion registry.LocalSaveExclusion) (*registry.LocalSaveExclusion, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, tmdb_id, media_type, season, episode, reason, created_at, restored_at
FROM local_save_exclusion
WHERE tmdb_id = ? AND season IS ? AND episode IS ? AND restored_at IS NULL`,
		exclusion.TMDBID, exclusion.Season, exclusion.Episode)
	var out registry.LocalSaveExclusion
	err := row.Scan(&out.ID, &out.TMDBID, &out.MediaType, &out.Season, &out.Episode,
		&out.Reason, &out.CreatedAt, &out.RestoredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read active exclusion tmdb=%d: %w", exclusion.TMDBID, err)
	}
	return &out, nil
}
