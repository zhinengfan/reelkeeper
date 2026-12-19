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

// IngestFilter narrows ListIngests. The zero value means every row.
type IngestFilter struct {
	AttemptID  int64
	States     []registry.IngestState
	ActiveOnly bool
	Limit      int
}

// PrepareIngest persists one publish's evidence as a prepared row. The
// invariant is that every publish credential — staging dev/ino/sha, final path,
// old strm identity, rollback path — is written before the file becomes visible
// in the library, so a crash can always decide what to do with an observed file
// instead of guessing from the filesystem.
//
// At most one open (prepared/published/rolling_back) ingest may exist per
// attempt: two concurrent publishes of one attempt is a caller bug and returns
// ErrExists. A rolled_back row is terminal history, so a later retry prepares a
// new row.
func (s *Store) PrepareIngest(ctx context.Context, ingest registry.LibraryIngest) (registry.LibraryIngest, error) {
	if ingest.State == "" {
		ingest.State = registry.IngestPrepared
	}
	if ingest.State != registry.IngestPrepared {
		return registry.LibraryIngest{}, fmt.Errorf("prepare ingest attempt=%d: state must be prepared, got %s",
			ingest.AttemptID, ingest.State)
	}
	if ingest.Version <= 0 {
		ingest.Version = 1
	}
	if ingest.Version != 1 {
		return registry.LibraryIngest{}, fmt.Errorf("prepare ingest attempt=%d: new ingest version must be 1", ingest.AttemptID)
	}
	// prepared_version pins the version the evidence was written at; a recovery
	// reader compares it against committed_version to detect intermediate moves.
	ingest.PreparedVersion = ingest.Version
	now := time.Now().Unix()
	if ingest.CreatedAt == 0 {
		ingest.CreatedAt = now
	}
	if ingest.UpdatedAt == 0 {
		ingest.UpdatedAt = now
	}
	if err := registry.ValidLibraryIngest(&ingest); err != nil {
		return registry.LibraryIngest{}, err
	}

	var id int64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
INSERT INTO library_ingest (
  attempt_id, media_type, tmdb_id, season, episode, state, media_root_id,
  staging_path, staged_dev, staged_ino, staged_sha256, staged_bytes, format, final_path,
  old_strm_artifact_id, old_strm_path, old_strm_sha256, rollback_archive_path,
  version, prepared_version, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ingest.AttemptID, ingest.MediaType, ingest.TMDBID, ingest.Season,
			ingest.Episode, string(ingest.State), ingest.MediaRootID,
			ingest.StagingPath, ingest.StagedDev, ingest.StagedIno, ingest.StagedSHA256,
			ingest.StagedBytes, ingest.Format, ingest.FinalPath, ingest.OldStrmArtifactID, ingest.OldStrmPath,
			ingest.OldStrmSHA256, ingest.RollbackArchivePath,
			ingest.Version, ingest.PreparedVersion, ingest.CreatedAt, ingest.UpdatedAt)
		if err != nil {
			if isConstraintViolation(err) {
				return fmt.Errorf("prepare ingest attempt=%d: %w", ingest.AttemptID, ErrExists)
			}
			return fmt.Errorf("prepare ingest attempt=%d: %w", ingest.AttemptID, err)
		}
		id, err = result.LastInsertId()
		if err != nil {
			return fmt.Errorf("prepare ingest attempt=%d: last insert id: %w", ingest.AttemptID, err)
		}
		return nil
	})
	if err != nil {
		return registry.LibraryIngest{}, err
	}
	return s.GetIngest(ctx, id)
}

// GetIngest returns one ingest by id.
func (s *Store) GetIngest(ctx context.Context, id int64) (registry.LibraryIngest, error) {
	return getIngest(ctx, s.db, id)
}

func getIngest(ctx context.Context, q queryer, id int64) (registry.LibraryIngest, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, attempt_id, media_type, tmdb_id, season, episode, state, media_root_id,
       staging_path, staged_dev, staged_ino, staged_sha256, staged_bytes, format, final_path,
       old_strm_artifact_id, old_strm_path, old_strm_sha256, rollback_archive_path,
       version, prepared_version, committed_version, rollback_reason,
       cleaned_at, scan_notified_at, created_at, updated_at, finished_at
FROM library_ingest
WHERE id = ?`, id)
	var ingest registry.LibraryIngest
	var state string
	err := row.Scan(&ingest.ID, &ingest.AttemptID, &ingest.MediaType, &ingest.TMDBID,
		&ingest.Season, &ingest.Episode, &state, &ingest.MediaRootID,
		&ingest.StagingPath, &ingest.StagedDev, &ingest.StagedIno, &ingest.StagedSHA256,
		&ingest.StagedBytes, &ingest.Format, &ingest.FinalPath, &ingest.OldStrmArtifactID, &ingest.OldStrmPath,
		&ingest.OldStrmSHA256, &ingest.RollbackArchivePath,
		&ingest.Version, &ingest.PreparedVersion, &ingest.CommittedVersion,
		&ingest.RollbackReason, &ingest.CleanedAt, &ingest.ScanNotifiedAt, &ingest.CreatedAt, &ingest.UpdatedAt, &ingest.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.LibraryIngest{}, fmt.Errorf("library ingest %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return registry.LibraryIngest{}, fmt.Errorf("get library ingest %d: %w", id, err)
	}
	ingest.State = registry.IngestState(state)
	return ingest, nil
}

// TransitionIngest moves an ingest with an optimistic version CAS. The current
// state, the legal edge and the version are checked in the same transaction as
// the update. A rollback transition (rolling_back/rolled_back) requires a
// non-empty reason: a rollback without a recorded why is not auditable.
func (s *Store) TransitionIngest(ctx context.Context, id, expectedVersion int64, next registry.IngestState, reason string) (registry.LibraryIngest, error) {
	var out registry.LibraryIngest
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := getIngest(ctx, tx, id)
		if err != nil {
			return err
		}
		if current.Version != expectedVersion {
			return fmt.Errorf("transition ingest %d version %d (want %d): %w",
				id, current.Version, expectedVersion, ErrVersionConflict)
		}
		if !registry.ValidIngestTransition(current.State, next) {
			return fmt.Errorf("transition ingest %d from %s to %s: %w",
				id, current.State, next, ErrInvalidTransition)
		}
		trimmedReason := strings.TrimSpace(reason)
		if (next == registry.IngestRollingBack || next == registry.IngestRolledBack) && trimmedReason == "" {
			return fmt.Errorf("transition ingest %d to %s: rollback reason is required: %w",
				id, next, ErrInvalidTransition)
		}

		now := time.Now().Unix()
		var committedVersion, rollbackReason, finishedAt any
		if current.CommittedVersion != nil {
			committedVersion = *current.CommittedVersion
		}
		if next == registry.IngestCommitted {
			// The version of the row that now records the commit; a recovery
			// reader compares it with prepared_version.
			committedVersion = current.Version + 1
		}
		if next == registry.IngestRollingBack || next == registry.IngestRolledBack {
			rollbackReason = trimmedReason
		}
		if next == registry.IngestCommitted || next == registry.IngestRolledBack {
			finishedAt = now
		}
		result, err := tx.ExecContext(ctx, `
UPDATE library_ingest
SET state = ?, version = version + 1, updated_at = ?,
    committed_version = ?, rollback_reason = ?, finished_at = ?
WHERE id = ? AND version = ?`,
			string(next), now, committedVersion, rollbackReason, finishedAt,
			id, expectedVersion)
		if err != nil {
			return fmt.Errorf("transition ingest %d: %w", id, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("transition ingest %d: rows affected: %w", id, err)
		}
		if affected == 0 {
			return fmt.Errorf("transition ingest %d: %w", id, ErrVersionConflict)
		}
		if next == registry.IngestPublished {
			if _, err := tx.ExecContext(ctx, `
UPDATE download_attempt_episode
SET state = ?, library_path = ?, updated_at = ?
WHERE attempt_id = ? AND season IS ? AND episode IS ?`,
				registry.AttemptEpisodePublished, current.FinalPath, now,
				current.AttemptID, current.Season, current.Episode); err != nil {
				return fmt.Errorf("transition ingest %d ledger: %w", id, err)
			}
		}
		out, err = getIngest(ctx, tx, id)
		return err
	})
	return out, err
}

// CommitIngest records the successful publish (published → committed) and
// stamps committed_version with the new row version. ValidIngestTransition
// rejects a direct prepared → committed move; publish must be recorded first.
func (s *Store) CommitIngest(ctx context.Context, id, expectedVersion int64) (registry.LibraryIngest, error) {
	return s.TransitionIngest(ctx, id, expectedVersion, registry.IngestCommitted, "")
}

// RollbackIngest persists the rollback intent (→ rolling_back) before any file
// is touched. The caller finishes the compensation with TransitionIngest to
// rolled_back once the library is restored.
func (s *Store) RollbackIngest(ctx context.Context, id, expectedVersion int64, reason string) (registry.LibraryIngest, error) {
	return s.TransitionIngest(ctx, id, expectedVersion, registry.IngestRollingBack, reason)
}

// ListIngests returns ingests oldest first, optionally filtered. Recovery reads
// the open rows (ActiveOnly) to resume unfinished publishes after a restart.
func (s *Store) ListIngests(ctx context.Context, filter IngestFilter) ([]registry.LibraryIngest, error) {
	query := `
SELECT id, attempt_id, media_type, tmdb_id, season, episode, state, media_root_id,
       staging_path, staged_dev, staged_ino, staged_sha256, staged_bytes, format, final_path,
       old_strm_artifact_id, old_strm_path, old_strm_sha256, rollback_archive_path,
       version, prepared_version, committed_version, rollback_reason,
       cleaned_at, scan_notified_at, created_at, updated_at, finished_at
FROM library_ingest
WHERE 1 = 1`
	args := []any{}
	if filter.AttemptID != 0 {
		query += ` AND attempt_id = ?`
		args = append(args, filter.AttemptID)
	}
	if len(filter.States) > 0 {
		placeholders := make([]string, len(filter.States))
		for i, state := range filter.States {
			placeholders[i] = "?"
			args = append(args, string(state))
		}
		query += ` AND state IN (` + strings.Join(placeholders, ",") + `)`
	}
	if filter.ActiveOnly {
		query += ` AND state IN ('prepared', 'published', 'rolling_back')`
	}
	query += `
ORDER BY id
LIMIT ?`
	args = append(args, normalizeLimit(filter.Limit))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list library ingests: %w", err)
	}
	defer rows.Close()

	var out []registry.LibraryIngest
	for rows.Next() {
		var ingest registry.LibraryIngest
		var state string
		if err := rows.Scan(&ingest.ID, &ingest.AttemptID, &ingest.MediaType, &ingest.TMDBID,
			&ingest.Season, &ingest.Episode, &state, &ingest.MediaRootID,
			&ingest.StagingPath, &ingest.StagedDev, &ingest.StagedIno, &ingest.StagedSHA256,
			&ingest.StagedBytes, &ingest.Format, &ingest.FinalPath, &ingest.OldStrmArtifactID, &ingest.OldStrmPath,
			&ingest.OldStrmSHA256, &ingest.RollbackArchivePath,
			&ingest.Version, &ingest.PreparedVersion, &ingest.CommittedVersion,
			&ingest.RollbackReason, &ingest.CleanedAt, &ingest.ScanNotifiedAt, &ingest.CreatedAt, &ingest.UpdatedAt, &ingest.FinishedAt); err != nil {
			return nil, fmt.Errorf("list library ingests: scan row: %w", err)
		}
		ingest.State = registry.IngestState(state)
		out = append(out, ingest)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list library ingests: %w", err)
	}
	return out, nil
}
