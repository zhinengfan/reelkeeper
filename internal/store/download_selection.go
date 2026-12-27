package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type RejectedDownload struct {
	Episode                       int
	JobID                         int64
	Hash, Name, Reason            string
	Bytes                         int64
	Index                         *int
	MeasuredWidth, MeasuredHeight int
	RuntimeMinutes                *int
}

// A successful recheck supersedes earlier rejections of that exact file.
// Keep the original rows for download history.
func (s *Store) RejectedDownloads(ctx context.Context, tmdb int64, season int) ([]RejectedDownload, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.episode, j.id, a.external_id, e.source_rel_path, COALESCE(e.error_class,'verification_failed'),
 COALESCE(e.bytes,0), e.source_file_index, `+s.measuredDimensions()+`, ep.runtime_minutes
FROM download_job j JOIN download_attempt a ON a.job_id=j.id
JOIN download_attempt_episode e ON e.attempt_id=a.id AND e.season=j.season AND e.episode=j.episode
LEFT JOIN episode ep ON ep.tmdb_id=j.tmdb_id AND ep.season=e.season AND ep.episode=e.episode
WHERE j.tmdb_id=? AND e.season=? AND a.downloader_kind='bt' AND e.state='rejected'
 AND a.external_id IS NOT NULL AND e.source_rel_path!=''
 AND NOT EXISTS (
   SELECT 1 FROM download_attempt newer JOIN download_job nj ON nj.id=newer.job_id
   JOIN download_attempt_episode f ON f.attempt_id=newer.id
   WHERE newer.downloader_kind='bt' AND newer.external_id=a.external_id AND newer.id>a.id
     AND nj.tmdb_id=j.tmdb_id AND f.season=e.season AND f.episode=e.episode
     AND f.source_rel_path=e.source_rel_path AND f.bytes=e.bytes
     AND f.state IN ('verified','published','registered','retired'))`, tmdb, season)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RejectedDownload
	for rows.Next() {
		var v RejectedDownload
		if err := rows.Scan(&v.Episode, &v.JobID, &v.Hash, &v.Name, &v.Reason, &v.Bytes, &v.Index, &v.MeasuredWidth, &v.MeasuredHeight, &v.RuntimeMinutes); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Keep the original tag for siblings even after completion or cancellation.
// Failed attempts retain their send markers only in the audit history.
type TorrentBinding struct {
	Authorization             registry.JobAuthorization
	Route                     string
	JobID, AttemptID, TMDBID  int64
	Season, Episode           int
	JobState                  registry.JobState
	LedgerState               string
	SubmissionState           string
	Current, Submitted        bool
	SelectionPending          bool
	Tag, Name, Quality        string
	Bytes                     int64
	Index                     *int
	PayloadRef, PayloadSHA256 string
}

func (s *Store) TorrentBindings(ctx context.Context, t registry.DownloadTorrent) ([]TorrentBinding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT j.id,a.id,j.tmdb_id,e.season,e.episode,j.state,e.state,a.submission_state,
 a.generation=j.attempt_no,a.submitted_at IS NOT NULL,a.failure_class IS 'selection_pending',COALESCE(a.tags,''),COALESCE(e.source_rel_path,''),COALESCE(e.bytes,0),e.source_file_index,
 COALESCE(a.payload_ref,''),COALESCE(a.payload_sha256,''),j.route, j.authorization, COALESCE(json_extract(a.candidate_snapshot, '$.quality'),'')
 FROM download_attempt a
 JOIN download_job j ON j.id=a.job_id
 JOIN download_attempt_episode e ON e.attempt_id=a.id AND e.season=j.season AND e.episode=j.episode
 WHERE a.downloader_kind=? AND a.downloader_instance_id=? AND a.external_id=? AND `+attachedTorrent+`
 ORDER BY a.id`, t.DownloaderKind, t.DownloaderInstanceID, t.Infohash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TorrentBinding
	for rows.Next() {
		var b TorrentBinding
		if err := rows.Scan(&b.JobID, &b.AttemptID, &b.TMDBID, &b.Season, &b.Episode, &b.JobState, &b.LedgerState, &b.SubmissionState, &b.Current, &b.Submitted, &b.SelectionPending, &b.Tag, &b.Name, &b.Bytes, &b.Index, &b.PayloadRef, &b.PayloadSHA256, &b.Route, &b.Authorization, &b.Quality); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SetTorrentSelection records the intended effect before the network call.
// Recovery requires an exact readback before it can advance the next phase.
func (s *Store) SetTorrentSelection(ctx context.Context, t registry.DownloadTorrent, phase, fingerprint string) error {
	if err := s.CheckDispatch(); err != nil {
		return err
	}
	switch phase {
	case "staged", "selecting", "starting", "running", "stopping", "adjusting", "stopped":
	default:
		return fmt.Errorf("unknown selection phase %q", phase)
	}
	if t.SelectionState == "" || len(fingerprint) != 64 {
		return errors.New("torrent selection requires a file fingerprint and a selective transfer")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE download_torrent SET selection_state=?,selection_hash=?
 WHERE id=? AND ownership!='external' AND selection_state=? AND selection_hash=?`, phase, fingerprint, t.ID, t.SelectionState, t.SelectionHash)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrVersionConflict
	}
	return nil
}

func markSelectionPending(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, rejected int64) error {
	// A later rejection joins the pack's withdrawal. A settled rejection must
	// not reopen it when the search subsequently ends without a replacement.
	_, err := tx.ExecContext(ctx, `UPDATE download_attempt AS a SET failure_class='selection_pending',
 rechecks=CASE WHEN a.submission_state IN ('pending','confirmed') AND a.failure_class IS NOT 'selection_pending' THEN
  (SELECT COALESCE(MAX(b.rechecks),0) FROM download_attempt b
   WHERE b.downloader_kind=a.downloader_kind AND b.downloader_instance_id=a.downloader_instance_id
    AND b.external_id=a.external_id AND b.failure_class='selection_pending' AND b.submission_state IN ('pending','confirmed'))
  ELSE a.rechecks END
 WHERE a.job_id=? AND a.generation=? AND a.submission_state!='failed'
 AND (a.id=? OR NOT EXISTS (SELECT 1 FROM download_attempt_episode e WHERE e.attempt_id=a.id AND e.state='rejected'))
 AND EXISTS (SELECT 1 FROM download_torrent t WHERE t.downloader_kind=a.downloader_kind AND t.downloader_instance_id=a.downloader_instance_id
 AND t.infohash=a.external_id AND t.selection_state!='')`, job.ID, job.AttemptNo, rejected)
	return err
}

// The downloader applies one selection to the whole pack. Keep the budget on
// every affected episode so resolving one receipt cannot grant another retry.
func (s *Store) RecordWithdrawalProbe(ctx context.Context, a registry.DownloadAttempt, at int64) error {
	if a.FailureClass == nil || *a.FailureClass != "selection_pending" ||
		(a.SubmissionState != registry.SubmissionPending && a.SubmissionState != registry.SubmissionConfirmed) {
		return ErrVersionConflict
	}
	return checkProbeUpdate(s.db.ExecContext(ctx, `UPDATE download_attempt SET last_seen_at=?1,updated_at=?1,rechecks=?2+1
 WHERE failure_class='selection_pending' AND rechecks<=?2 AND submission_state IN ('pending','confirmed')
 AND (downloader_kind,downloader_instance_id,external_id)=(
  SELECT a.downloader_kind,a.downloader_instance_id,a.external_id FROM download_attempt a JOIN download_job j ON j.id=a.job_id
  WHERE a.id=?3 AND a.rechecks=?2 AND a.submission_state=?4 AND a.failure_class='selection_pending'
   AND a.generation=j.attempt_no AND j.state IN ('waiting','searching','canceled','failed')
 )`, at, a.Rechecks, a.ID, a.SubmissionState))
}

func (s *Store) PendingSelections(ctx context.Context, kind, instance string, maxChecks int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.external_id FROM download_attempt a
 WHERE a.downloader_kind=? AND a.downloader_instance_id=? AND a.failure_class='selection_pending' AND a.external_id IS NOT NULL
 AND NOT EXISTS (
  SELECT 1 FROM download_attempt pending JOIN download_attempt_episode e ON e.attempt_id=pending.id
  WHERE pending.downloader_kind=a.downloader_kind AND pending.downloader_instance_id=a.downloader_instance_id
   AND pending.external_id=a.external_id AND pending.submission_state IN ('submitted','unknown') AND e.state!='rejected')
 GROUP BY a.external_id HAVING MAX(a.rechecks) < ? ORDER BY a.external_id`, kind, instance, maxChecks)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		hashes = append(hashes, hash)
	}
	return hashes, rows.Err()
}

func (s *Store) FinishSelection(ctx context.Context, t registry.DownloadTorrent) error {
	_, err := s.db.ExecContext(ctx, `UPDATE download_attempt AS a SET failure_class=NULL,
 submission_state=CASE WHEN a.submission_state IN ('submitted','unknown') AND EXISTS (
 SELECT 1 FROM download_attempt_episode e WHERE e.attempt_id=a.id AND e.state='rejected'
 ) THEN 'failed' ELSE a.submission_state END
 WHERE downloader_kind=? AND downloader_instance_id=? AND external_id=? AND failure_class='selection_pending'`, t.DownloaderKind, t.DownloaderInstanceID, t.Infohash)
	return err
}

func requireFreeBinding(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, a registry.DownloadAttempt, e registry.DownloadAttemptEpisode) error {
	var conflict int
	err := tx.QueryRowContext(ctx, `SELECT j.id FROM download_attempt a JOIN download_job j ON j.id=a.job_id
 JOIN download_attempt_episode e ON e.attempt_id=a.id
 WHERE a.downloader_kind=? AND a.downloader_instance_id=? AND a.external_id=?
 AND `+attachedTorrent+`
 AND (j.tmdb_id!=? OR e.season!=? OR (e.source_rel_path=? AND
 (e.episode!=? OR (j.state NOT IN ('canceled','failed','completed') AND j.attempt_no=a.generation AND e.state!='rejected'
 AND NOT EXISTS (SELECT 1 FROM library_ingest i WHERE j.id=? AND e.state IN ('verified','published')
 AND i.attempt_id=a.id AND i.tmdb_id=j.tmdb_id AND i.season=e.season AND i.episode=e.episode AND i.state='rolled_back'))))) LIMIT 1`,
		a.DownloaderKind, a.DownloaderInstanceID, a.ExternalID, job.TMDBID, e.Season, e.SourceRelPath, e.Episode, job.ID).Scan(&conflict)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("file already bound by job %d: %w", conflict, ErrExists)
}

// Reject the current binding and release it in the same transaction as the
// transition back to search. A restart must never resume the rejected file.
func rejectDownloadFile(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, next registry.JobState, opts registry.JobTransition) error {
	if (next != registry.JobFailed && (next != registry.JobWaiting || opts.ResumeState != registry.JobSearching)) ||
		opts.ErrorClass == "" || opts.AttemptNo != nil {
		return fmt.Errorf("invalid rejection for job %d: %w", job.ID, ErrInvalidTransition)
	}
	if opts.ErrorClass == HandoffDigestMismatch || opts.ErrorClass == HandoffReplaced {
		if err := rejectHandoff(ctx, tx, job, opts.RejectedAttempt, opts.ErrorClass); err != nil {
			return err
		}
	} else if job.State != registry.JobVerifying && job.State != registry.JobQueued {
		return fmt.Errorf("invalid rejection for job %d: %w", job.ID, ErrInvalidTransition)
	}
	res, err := tx.ExecContext(ctx, `UPDATE download_attempt_episode SET state='rejected',error_class=?,measured_quality=?,measured_width=?,measured_height=?,updated_at=unixepoch()
 WHERE attempt_id=? AND season=? AND episode=? AND state='planned' AND EXISTS (
 SELECT 1 FROM download_attempt WHERE id=? AND generation=? AND job_id=?)`,
		opts.ErrorClass, opts.MeasuredQuality, opts.MeasuredWidth, opts.MeasuredHeight, opts.RejectedAttempt, job.Season, job.Episode, opts.RejectedAttempt, job.AttemptNo, job.ID)
	if err != nil {
		return err
	}
	if count, err := res.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return ErrInvalidTransition
	}
	return nil
}

// Every instance shares private staging. Count the source preallocation once
// per torrent on the requested downloader and each unverified copy once.
func (s *Store) DownloadReservations(ctx context.Context, kind, instance, hash string) (download, staging int64, err error) {
	err = s.db.QueryRowContext(ctx, `WITH active AS (
 SELECT a.downloader_kind AS kind,a.downloader_instance_id AS instance,
        a.external_id AS hash, CAST(json_extract(a.candidate_snapshot, '$.size') AS INTEGER) AS total,
        e.bytes, a.last_downloaded, j.state, a.submitted_at IS NOT NULL OR a.submission_state='confirmed' AS started
 FROM download_attempt a JOIN download_job j ON j.id=a.job_id AND j.attempt_no=a.generation
 JOIN download_attempt_episode e ON e.attempt_id=a.id
 WHERE e.state='planned' AND e.sha256 IS NULL AND j.state NOT IN ('completed','failed','canceled')
 AND a.submission_state!='failed'
), reservations AS (
 SELECT CASE WHEN kind='bt' AND kind=?1 AND instance=?2 AND max(state!='verifying')
    THEN max(0,max(total)-sum(min(COALESCE(bytes,total),last_downloaded))) ELSE 0 END AS remaining,
        sum(COALESCE(bytes,total)) AS copies
 FROM active GROUP BY kind,instance,hash HAVING (kind=?1 AND instance=?2 AND hash=?3) OR max(started)
)
SELECT COALESCE(sum(remaining),0),COALESCE(sum(copies),0) FROM reservations`, kind, instance, hash).Scan(&download, &staging)
	return
}
