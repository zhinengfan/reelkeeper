package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

const downloadV4 = `
ALTER TABLE download_job ADD COLUMN route TEXT NOT NULL DEFAULT '';
ALTER TABLE download_job ADD COLUMN pan_cursor TEXT NOT NULL DEFAULT '' CHECK(length(pan_cursor)<=256);
ALTER TABLE download_job ADD COLUMN step_failures INTEGER NOT NULL DEFAULT 0 CHECK(step_failures>=0);
ALTER TABLE download_attempt ADD COLUMN rechecks INTEGER NOT NULL DEFAULT 0;
CREATE INDEX ix_download_hash ON download_attempt(external_id, downloader_instance_id) WHERE downloader_kind='bt';
CREATE TRIGGER download_route_immutable BEFORE UPDATE OF route ON download_job
WHEN OLD.route <> '' AND OLD.route IS NOT NEW.route
BEGIN SELECT RAISE(ABORT, 'immutable download route'); END;` + deliverySchema

const unsettledAttempt = `a.submission_state IN ('submitted','unknown')
 OR a.failure_class IN ('selection_pending','action_open')
 OR EXISTS (SELECT 1 FROM library_ingest i WHERE i.attempt_id=a.id AND i.state IN ('prepared','published','rolling_back'))`

const attachedTorrent = `a.submission_state!='failed' AND a.failure_class IS NOT 'operator_ended'`

const openTorrentWork = `((` + attachedTorrent + ` AND ` + activeJob + ` AND a.generation=j.attempt_no)
 OR ` + unsettledAttempt + `)`

const holdsTorrent = `(` + openTorrentWork + ` OR
 (a.submission_state='confirmed' AND a.failure_class IS NOT 'operator_ended'))`

func closedSubmission(a registry.DownloadAttempt) bool {
	return a.SubmissionState == registry.SubmissionFailed || a.FailureClass != nil && *a.FailureClass == "operator_ended"
}

func (s *Store) CheckTorrentInstance(ctx context.Context, instance, hash string) error {
	return checkTorrentInstance(ctx, s.db, instance, hash)
}

func requireTorrentInstance(ctx context.Context, tx *sql.Tx, a registry.DownloadAttempt) error {
	if a.DownloaderKind != "bt" || a.ExternalID == nil {
		return nil
	}
	return checkTorrentInstance(ctx, tx, a.DownloaderInstanceID, *a.ExternalID)
}

func checkTorrentInstance(ctx context.Context, q queryer, instance, hash string) error {
	var other string
	err := q.QueryRowContext(ctx, `SELECT a.downloader_instance_id FROM download_attempt a
 JOIN download_job j ON j.id=a.job_id
 WHERE a.downloader_kind='bt' AND a.external_id=? AND a.downloader_instance_id!=?
 AND `+holdsTorrent+` LIMIT 1`, hash, instance).Scan(&other)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("torrent remains bound to downloader %q: %w", other, ErrExists)
}

func (s *Store) UnresolvedSubmissions(ctx context.Context, closedOnly bool) ([]int64, error) {
	query := `SELECT a.id FROM download_attempt a JOIN download_job j ON j.id=a.job_id
 WHERE (a.submission_state IN ('submitted','unknown') OR a.failure_class='action_open')`
	if closedOnly {
		query += " AND j.state IN ('failed','canceled')"
	}
	order := " ORDER BY a.rechecks,a.id"
	if s.legacyDownload {
		order = " ORDER BY a.id"
	}
	rows, err := s.db.QueryContext(ctx, query+order)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Only an explicit operator decision about a specific attempt releases an
// ambiguous reservation. It cannot discard pending file publication evidence.
func (s *Store) ResolveSubmission(ctx context.Context, id, jobVersion int64, outcome string) error {
	if outcome != "not_sent" && outcome != "ended" {
		return ErrInvalidTransition
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		a, err := getAttempt(ctx, tx, id)
		if err != nil {
			return err
		}
		j, err := getJob(ctx, tx, a.JobID)
		if err != nil {
			return err
		}
		if j.Version != jobVersion {
			return ErrVersionConflict
		}
		state := registry.SubmissionFailed
		if j.State == registry.JobCompleted {
			if outcome != "ended" {
				return ErrInvalidTransition
			}
			if err := requireCompletedTorrent(ctx, tx, j, a); err != nil {
				return err
			}
			state = registry.SubmissionConfirmed
		} else if j.State != registry.JobCanceled && j.State != registry.JobFailed {
			return ErrInvalidTransition
		}
		var ingestOpen bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_ingest WHERE attempt_id=? AND state NOT IN ('rolled_back','committed'))`, a.ID).Scan(&ingestOpen); err != nil {
			return err
		}
		if ingestOpen {
			return ErrInvalidTransition
		}
		if a.SubmissionState != registry.SubmissionSubmitted &&
			a.SubmissionState != registry.SubmissionUnknown && !(a.SubmissionState == registry.SubmissionConfirmed && outcome == "ended") {
			return ErrInvalidTransition
		}
		if a.IsDelivery() {
			if _, err = tx.ExecContext(ctx, `UPDATE download_delivery SET state='failed',version=version+1,updated_at=unixepoch()
WHERE attempt_id=? AND state IN ('submitted','unknown')`, a.ID); err != nil {
				return err
			}
		} else if outcome == "ended" && a.SubmittedAt != nil {
			// A lost add reply leaves the pack staged. Its queued siblings must
			// not mistake the resolved send marker for permission to add again.
			if _, err = tx.ExecContext(ctx, `UPDATE download_torrent SET selection_state='ended'
 WHERE downloader_kind=? AND downloader_instance_id=? AND infohash=?
 AND ownership='unresolved' AND selection_state='staged'`, a.DownloaderKind, a.DownloaderInstanceID, a.ExternalID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE download_attempt SET submission_state=?,
 failure_class=?, updated_at=unixepoch() WHERE id=?`, state, "operator_"+outcome, id)
		if err != nil {
			return err
		}
		_, err = appendEventTx(ctx, tx, "download.attempt.resolved", map[string]any{
			"job_id": j.ID, "attempt_id": id, "instance": a.DownloaderInstanceID, "outcome": outcome,
		})
		return err
	})
}

func requireCompletedTorrent(ctx context.Context, tx *sql.Tx, j registry.DownloadJob, a registry.DownloadAttempt) error {
	if a.DownloaderKind != "bt" || a.DownloaderInstanceID == "" || a.ExternalID == nil || *a.ExternalID == "" ||
		a.Generation > j.AttemptNo || a.SubmissionState != registry.SubmissionConfirmed || a.FailureClass != nil {
		return ErrInvalidTransition
	}
	var ready bool
	err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM download_torrent WHERE downloader_kind='bt' AND downloader_instance_id=? AND infohash=?
 AND ownership='managed' AND selection_state IN ('','running','stopped'))
 AND EXISTS(SELECT 1 FROM library_ingest i JOIN download_attempt current ON current.id=i.attempt_id
 WHERE current.job_id=? AND current.generation=? AND i.state='committed' AND i.tmdb_id=? AND i.season=? AND i.episode=?
 AND (current.id=? OR EXISTS(SELECT 1 FROM download_attempt_episode e
 WHERE e.attempt_id=? AND e.season=i.season AND e.episode=i.episode AND e.state='rejected')))
 AND NOT EXISTS(SELECT 1 FROM download_attempt a JOIN download_job j ON j.id=a.job_id
 WHERE a.downloader_kind='bt' AND a.external_id=? AND `+openTorrentWork+`)`,
		a.DownloaderInstanceID, a.ExternalID, j.ID, j.AttemptNo, j.TMDBID, j.Season, j.Episode,
		a.ID, a.ID, a.ExternalID).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrInvalidTransition
	}
	return nil
}

func (s *Store) RecordRecoveryProbe(ctx context.Context, a registry.DownloadAttempt, at int64, complete bool) error {
	result, err := s.db.ExecContext(ctx, `UPDATE download_attempt SET last_seen_at=?1,updated_at=?1,
 rechecks=CASE WHEN ?2 AND failure_class='selection_pending' AND submission_state IN ('submitted','unknown') THEN 0 ELSE rechecks+1 END,
 submission_state=CASE WHEN ?2 THEN 'confirmed' ELSE submission_state END,
 failure_class=CASE WHEN ?2 AND failure_class='action_open' THEN NULL ELSE failure_class END
 WHERE id=?3 AND rechecks=?4 AND submission_state=?5 AND submission_state!='failed' AND failure_class IS ?6 AND EXISTS (
 SELECT 1 FROM download_job j WHERE j.id=download_attempt.job_id AND
 (j.state IN ('failed','canceled') OR
  (NOT ?2 AND j.state IN ('waiting','searching') AND failure_class='selection_pending' AND j.attempt_no=download_attempt.generation)))`,
		at, complete, a.ID, a.Rechecks, a.SubmissionState, a.FailureClass)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrVersionConflict
	}
	return nil
}
