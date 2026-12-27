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

// Check after taking the write lock. A recovery barrier can appear while
// this writer waits. Receipts for calls already made still need to be recorded.
func (s *Store) withDispatchTx(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := s.CheckDispatch(); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// DownloadSubmission binds a candidate to one episode before any external
// action. Only BT attempts have a torrent. Drive deliveries have separate
// optional transfer and mandatory fetch receipts.
type DownloadSubmission struct {
	Delivery   *DeliveryBinding
	JobVersion int64
	Attempt    registry.DownloadAttempt
	Torrent    registry.DownloadTorrent
	Episode    registry.DownloadAttemptEpisode
}

type SubmittedEpisode struct {
	Job     registry.DownloadJob
	Attempt registry.DownloadAttempt
}

// Reserve the whole search result atomically. No sibling can start a torrent
// between registering its first and last selected files.
func (s *Store) CreateDownloadSubmissions(ctx context.Context, submissions []DownloadSubmission) ([]SubmittedEpisode, error) {
	out := make([]SubmittedEpisode, len(submissions))
	err := s.withDispatchTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for i, submission := range submissions {
			if err := submission.reserve(ctx, tx, &out[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (submission DownloadSubmission) reserve(ctx context.Context, tx *sql.Tx, out *SubmittedEpisode) error {
	expectedJobVersion := submission.JobVersion
	job, err := getJob(ctx, tx, submission.Attempt.JobID)
	if err != nil {
		return err
	}
	if job.Version != expectedJobVersion {
		return fmt.Errorf("create download submission job=%d version %d (want %d): %w", job.ID, job.Version, expectedJobVersion, ErrVersionConflict)
	}
	if job.State != registry.JobSearching {
		return fmt.Errorf("create download submission job=%d state=%s: %w", job.ID, job.State, ErrInvalidTransition)
	}
	if job.Season == nil || job.Episode == nil || *job.Season != submission.Episode.Season || *job.Episode != submission.Episode.Episode {
		return fmt.Errorf("download episode binding differs from job %d: %w", job.ID, ErrInvalidTransition)
	}
	if err := requireFreeEpisode(ctx, tx, job, job.ID); err != nil {
		return err
	}
	selection := submission.Torrent.SelectionState
	if selection != "" && (selection != "staged" || submission.Episode.SourceRelPath == nil || *submission.Episode.SourceRelPath == "" || submission.Episode.Bytes == nil || *submission.Episode.Bytes <= 0) {
		return fmt.Errorf("unproven file binding for job %d: %w", job.ID, ErrInvalidTransition)
	}
	attempt := submission.Attempt
	if attempt.Generation <= 0 {
		attempt.Generation = job.AttemptNo + 1
	}
	if attempt.Generation != job.AttemptNo+1 {
		return fmt.Errorf("create download submission job=%d generation=%d: %w", job.ID, attempt.Generation, ErrInvalidTransition)
	}
	if attempt.CandidateSnapshot == nil || strings.TrimSpace(*attempt.CandidateSnapshot) == "" ||
		attempt.PayloadRef == nil || strings.TrimSpace(*attempt.PayloadRef) == "" ||
		attempt.PayloadSHA256 == nil || strings.TrimSpace(*attempt.PayloadSHA256) == "" ||
		attempt.ExternalID == nil || strings.TrimSpace(*attempt.ExternalID) == "" {
		return errors.New("create download submission: candidate, payload and external id are required")
	}
	if attempt.SubmissionState == "" {
		attempt.SubmissionState = registry.SubmissionPending
	}
	if attempt.SubmissionState != registry.SubmissionPending {
		return fmt.Errorf("create download submission: new attempt must be pending: %w", ErrInvalidTransition)
	}
	if submission.Delivery != nil {
		if err := submission.validateDelivery(attempt); err != nil {
			return err
		}
	} else {
		if attempt.DownloaderKind != submission.Torrent.DownloaderKind ||
			attempt.DownloaderInstanceID != submission.Torrent.DownloaderInstanceID ||
			attempt.ExternalID == nil || *attempt.ExternalID != submission.Torrent.Infohash {
			return errors.New("create download submission: attempt and torrent identities differ")
		}
		if submission.Torrent.Ownership != registry.TorrentOwnershipUnresolved {
			return fmt.Errorf("create download submission: new torrent must be unresolved: %w", ErrInvalidTransition)
		}
	}
	now := time.Now().Unix()
	if attempt.CreatedAt == 0 {
		attempt.CreatedAt = now
	}
	if attempt.UpdatedAt == 0 {
		attempt.UpdatedAt = now
	}
	if err := registry.ValidDownloadAttempt(&attempt); err != nil {
		return err
	}
	if submission.Delivery == nil {
		if err := requireTorrentInstance(ctx, tx, attempt); err != nil {
			return err
		}
		if err := registry.ValidDownloadTorrent(&submission.Torrent); err != nil {
			return err
		}
		if submission.Torrent.CreatedAt == 0 {
			submission.Torrent.CreatedAt = now
		}
	}
	result, err := tx.ExecContext(ctx, `
INSERT INTO download_attempt (
  job_id, generation, candidate_snapshot, prowlarr_guid, payload_ref,
  payload_sha256, downloader_kind, downloader_instance_id, external_id,
  external_state, save_path, tags, category, submission_state, submitted_at,
  submit_count, last_seen_at, stall_since, last_downloaded, failure_class, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		attempt.JobID, attempt.Generation, attempt.CandidateSnapshot, attempt.ProwlarrGUID,
		attempt.PayloadRef, attempt.PayloadSHA256, attempt.DownloaderKind,
		attempt.DownloaderInstanceID, attempt.ExternalID, attempt.ExternalState,
		attempt.SavePath, attempt.Tags, attempt.Category, attempt.SubmissionState,
		attempt.SubmittedAt, attempt.SubmitCount, attempt.LastSeenAt, attempt.StallSince, attempt.LastDownloaded,
		attempt.FailureClass, attempt.CreatedAt, attempt.UpdatedAt)
	if err != nil {
		if isConstraintViolation(err) {
			return fmt.Errorf("create download submission attempt: %w", ErrExists)
		}
		return fmt.Errorf("create download submission attempt: %w", err)
	}
	attempt.ID, err = result.LastInsertId()
	if err != nil {
		return fmt.Errorf("create download submission attempt id: %w", err)
	}

	if submission.Delivery != nil {
		if err = submission.Delivery.insert(ctx, tx, attempt, now); err != nil {
			return err
		}
	} else if err = submission.bindTorrent(ctx, tx, attempt.ID); err != nil {
		return err
	}

	episode := submission.Episode
	if selection != "" || submission.Delivery != nil {
		if err := requireFreeBinding(ctx, tx, job, attempt, episode); err != nil {
			return err
		}
	}
	episode.AttemptID = attempt.ID
	if episode.State == "" {
		episode.State = registry.AttemptEpisodePlanned
	}
	if episode.UpdatedAt == 0 {
		episode.UpdatedAt = now
	}
	if err := registry.ValidDownloadAttemptEpisode(&episode); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO download_attempt_episode (
  attempt_id, season, episode, state, source_file_index, source_rel_path,
  library_path, bytes, sha256, artifact_id, error_class, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		episode.AttemptID, episode.Season, episode.Episode, episode.State,
		episode.SourceFileIndex, episode.SourceRelPath, episode.LibraryPath,
		episode.Bytes, episode.SHA256, episode.ArtifactID, episode.ErrorClass, episode.UpdatedAt); err != nil {
		return fmt.Errorf("create download submission ledger: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE download_job SET attempt_no = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`,
		attempt.Generation, now, job.ID, expectedJobVersion); err != nil {
		return fmt.Errorf("create download submission job update: %w", err)
	}
	out.Job, err = getJob(ctx, tx, job.ID)
	if err != nil {
		return err
	}
	out.Attempt = attempt
	_, err = appendEventTx(ctx, tx, "download.attempt.created", map[string]any{
		"job_id": job.ID, "attempt_id": attempt.ID, "generation": attempt.Generation,
		"external_id": attempt.ExternalID, "payload_sha256": attempt.PayloadSHA256,
	})
	return err
}

func (submission DownloadSubmission) bindTorrent(ctx context.Context, tx *sql.Tx, attemptID int64) error {
	t, err := getDownloadTorrent(ctx, tx, `SELECT id, downloader_kind, downloader_instance_id, infohash, ownership,
 expected_save_path, expected_category, created_at, last_observed_at, selection_state, selection_hash
 FROM download_torrent WHERE downloader_kind=? AND downloader_instance_id=? AND infohash=?`,
		submission.Torrent.DownloaderKind, submission.Torrent.DownloaderInstanceID, submission.Torrent.Infohash)
	if errors.Is(err, ErrNotFound) {
		_, err = tx.ExecContext(ctx, `
INSERT INTO download_torrent (
  downloader_kind, downloader_instance_id, infohash, ownership,
  expected_save_path, expected_category, created_at, last_observed_at,selection_state
) VALUES (?, ?, ?, ?, ?, ?, ?, ?,?)`,
			submission.Torrent.DownloaderKind, submission.Torrent.DownloaderInstanceID,
			submission.Torrent.Infohash, submission.Torrent.Ownership,
			submission.Torrent.ExpectedSavePath, submission.Torrent.ExpectedCategory,
			submission.Torrent.CreatedAt, submission.Torrent.LastObservedAt, submission.Torrent.SelectionState)
		if err != nil {
			if isConstraintViolation(err) {
				return fmt.Errorf("create download submission torrent: %w", ErrExists)
			}
			return fmt.Errorf("create download submission torrent: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("create download submission torrent lookup: %w", err)
	}
	if (t.SelectionState != "") != (submission.Torrent.SelectionState != "") || t.Ownership == registry.TorrentOwnershipExternal ||
		!sameNullableString(t.ExpectedSavePath, submission.Torrent.ExpectedSavePath) ||
		!sameNullableString(t.ExpectedCategory, submission.Torrent.ExpectedCategory) {
		return fmt.Errorf("create download submission torrent %s: external or conflicting association: %w", submission.Torrent.Infohash, ErrExists)
	}
	if t.SelectionState == "" || t.SelectionState == "staged" && t.Ownership == registry.TorrentOwnershipUnresolved {
		return nil
	}
	return reopenEndedSelection(ctx, tx, t, attemptID)
}

// Only the last add can release this pack. Keep the old bindings and send
// evidence intact when a fresh reservation takes over the selection state.
func reopenEndedSelection(ctx context.Context, tx *sql.Tx, t registry.DownloadTorrent, attemptID int64) error {
	var ended, held bool
	err := tx.QueryRowContext(ctx, `WITH prior AS (
 SELECT a.id,a.submitted_at,a.failure_class,`+holdsTorrent+` AS held
 FROM download_attempt a JOIN download_job j ON j.id=a.job_id
 WHERE a.downloader_kind=? AND a.downloader_instance_id=? AND a.external_id=? AND a.id!=?
)
SELECT (SELECT failure_class FROM prior
 WHERE submitted_at IS NOT NULL AND failure_class IS NOT 'operator_not_sent'
 ORDER BY id DESC LIMIT 1) IS 'operator_ended',
 EXISTS (SELECT 1 FROM prior WHERE held)`,
		t.DownloaderKind, t.DownloaderInstanceID, t.Infohash, attemptID).Scan(&ended, &held)
	if err != nil || !ended {
		return err
	}
	if held {
		return fmt.Errorf("previous selection still held: %w", ErrExists)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE download_torrent SET ownership='unresolved', selection_state='staged',
 selection_hash='',last_observed_at=NULL WHERE id=?`, t.ID); err != nil {
		return err
	}
	_, err = appendEventTx(ctx, tx, "download.torrent.reopened", map[string]any{
		"torrent_id": t.ID, "attempt_id": attemptID, "previous_ownership": t.Ownership,
		"previous_selection": t.SelectionState, "previous_hash": t.SelectionHash, "last_observed_at": t.LastObservedAt,
	})
	return err
}

// A persisted send marker survives a crash even if no receipt arrives.
func (s *Store) MarkAttemptSubmitted(ctx context.Context, attemptID int64, tag string) (registry.DownloadAttempt, error) {
	var out registry.DownloadAttempt
	err := s.withDispatchTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := getAttempt(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if current.DownloaderKind != "bt" || current.SubmissionState != registry.SubmissionPending || current.SubmitCount != 0 || current.SubmittedAt != nil {
			return fmt.Errorf("mark attempt %d submitted from %s: %w", attemptID, current.SubmissionState, ErrInvalidTransition)
		}
		job, err := getJob(ctx, tx, current.JobID)
		if err != nil {
			return err
		}
		if job.State != registry.JobQueued || job.AttemptNo != current.Generation {
			return ErrVersionConflict
		}
		if err := requireFreeEpisode(ctx, tx, job, job.ID); err != nil {
			return err
		}
		if err := requireTorrentInstance(ctx, tx, current); err != nil {
			return err
		}
		var blocked bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM download_attempt
 WHERE downloader_kind=?1 AND downloader_instance_id=?2 AND external_id=?3 AND id!=?4
 AND submission_state IN ('submitted','unknown'))
 OR EXISTS(SELECT 1 FROM download_torrent
 WHERE downloader_kind=?1 AND downloader_instance_id=?2 AND infohash=?3 AND selection_state!=''
 AND (ownership!='unresolved' OR selection_state!='staged'))`,
			current.DownloaderKind, current.DownloaderInstanceID, current.ExternalID, current.ID).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return fmt.Errorf("torrent is not available for submission: %w", ErrExists)
		}
		if current.Tags == nil {
			if tag == "" {
				return errors.New("mark attempt submitted: ownership tag is required")
			}
			current.Tags = &tag
		}
		now := time.Now().Unix()
		current.SubmissionState = registry.SubmissionSubmitted
		current.SubmitCount++
		current.SubmittedAt = &now
		current.LastSeenAt = &now
		current.FailureClass = nil
		current.UpdatedAt = now
		if _, err := tx.ExecContext(ctx, `UPDATE download_attempt SET submission_state = ?, submitted_at = ?, submit_count = ?, last_seen_at = ?, failure_class = NULL, updated_at = ?, tags = ? WHERE id = ?`,
			current.SubmissionState, current.SubmittedAt, current.SubmitCount, current.LastSeenAt, current.UpdatedAt, current.Tags, current.ID); err != nil {
			return err
		}
		out, err = getAttempt(ctx, tx, current.ID)
		return err
	})
	return out, err
}

// RevertUnsentDownloadSubmission restores the evidence from before the submit
// record was written. It requires proof that no add request was sent.
// The reserved ownership tag remains available for retry.
func (s *Store) RevertUnsentDownloadSubmission(ctx context.Context, before registry.DownloadAttempt) error {
	if before.SubmissionState != registry.SubmissionPending || before.SubmitCount != 0 || before.SubmittedAt != nil {
		return ErrInvalidTransition
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE download_attempt
SET submission_state = ?, submitted_at = ?, submit_count = ?, last_seen_at = ?, failure_class = ?, updated_at = ?
WHERE id = ? AND submission_state = ? AND submit_count = ?`,
		before.SubmissionState, before.SubmittedAt, before.SubmitCount, before.LastSeenAt, before.FailureClass, time.Now().Unix(),
		before.ID, registry.SubmissionSubmitted, before.SubmitCount+1)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("restore unsent attempt %d: %w", before.ID, ErrVersionConflict)
	}
	return nil
}

// ListAttempts returns one job's attempt history newest generation first.
func (s *Store) ListAttempts(ctx context.Context, jobID int64) ([]registry.DownloadAttempt, error) {
	rows, err := s.db.QueryContext(ctx, selectAttempt+s.recheckColumn()+` FROM download_attempt WHERE job_id = ? ORDER BY generation DESC`, jobID)
	if err != nil {
		return nil, fmt.Errorf("list attempts job=%d: %w", jobID, err)
	}
	defer rows.Close()
	var out []registry.DownloadAttempt
	for rows.Next() {
		var attempt registry.DownloadAttempt
		if err := rows.Scan(&attempt.ID, &attempt.JobID, &attempt.Generation,
			&attempt.CandidateSnapshot, &attempt.ProwlarrGUID, &attempt.PayloadRef,
			&attempt.PayloadSHA256, &attempt.DownloaderKind, &attempt.DownloaderInstanceID,
			&attempt.ExternalID, &attempt.ExternalState, &attempt.SavePath, &attempt.Tags,
			&attempt.Category, &attempt.SubmissionState, &attempt.SubmittedAt,
			&attempt.SubmitCount, &attempt.LastSeenAt, &attempt.StallSince, &attempt.LastDownloaded,
			&attempt.FailureClass, &attempt.CreatedAt, &attempt.UpdatedAt, &attempt.Rechecks); err != nil {
			return nil, err
		}
		out = append(out, attempt)
	}
	return out, rows.Err()
}

type TorrentSubmission struct {
	JobID int64
	Tag   *string
}

// ListManagedTorrentSubmissions returns ownership evidence from earlier
// confirmed adds of this torrent. Attempts that only reused it have no add.
func (s *Store) ListManagedTorrentSubmissions(ctx context.Context, kind, instanceID, infohash string) ([]TorrentSubmission, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT a.job_id, a.tags
FROM download_attempt AS a
JOIN download_torrent AS t
  ON t.downloader_kind = a.downloader_kind
 AND t.downloader_instance_id = a.downloader_instance_id
 AND t.infohash = a.external_id
WHERE t.downloader_kind = ? AND t.downloader_instance_id = ? AND t.infohash = ?
  AND t.ownership = ? AND a.submission_state = ? AND a.submitted_at IS NOT NULL`,
		kind, instanceID, infohash, registry.TorrentOwnershipManaged, registry.SubmissionConfirmed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var evidence []TorrentSubmission
	for rows.Next() {
		var row TorrentSubmission
		if err := rows.Scan(&row.JobID, &row.Tag); err != nil {
			return nil, err
		}
		evidence = append(evidence, row)
	}
	return evidence, rows.Err()
}

// ConfirmDownloadSubmission adopts only the already-created unresolved/managed
// association. External ownership is never changed by this method.
func (s *Store) ConfirmDownloadSubmission(ctx context.Context, attemptID int64, ownership string, externalState, savePath, category *string, observedAt int64) (registry.DownloadAttempt, error) {
	var out registry.DownloadAttempt
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		attempt, err := getAttempt(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if attempt.SubmissionState == registry.SubmissionFailed {
			return ErrInvalidTransition
		}
		if attempt.ExternalID == nil {
			return errors.New("confirm download submission: external id is missing")
		}
		var torrent registry.DownloadTorrent
		err = tx.QueryRowContext(ctx, `SELECT id, downloader_kind, downloader_instance_id, infohash, ownership, expected_save_path, expected_category, created_at, last_observed_at FROM download_torrent WHERE downloader_kind = ? AND downloader_instance_id = ? AND infohash = ?`,
			attempt.DownloaderKind, attempt.DownloaderInstanceID, *attempt.ExternalID).
			Scan(&torrent.ID, &torrent.DownloaderKind, &torrent.DownloaderInstanceID, &torrent.Infohash,
				&torrent.Ownership, &torrent.ExpectedSavePath, &torrent.ExpectedCategory, &torrent.CreatedAt, &torrent.LastObservedAt)
		if err != nil {
			return err
		}
		if torrent.Ownership == registry.TorrentOwnershipExternal {
			return fmt.Errorf("confirm download submission: external torrent is not adoptable: %w", ErrInvalidTransition)
		}
		if !sameNullableString(torrent.ExpectedSavePath, savePath) || !sameNullableString(torrent.ExpectedCategory, category) {
			return fmt.Errorf("confirm download submission: observed path/category mismatch: %w", ErrInvalidTransition)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE download_torrent SET ownership = ?, last_observed_at = ? WHERE id = ?`, ownership, observedAt, torrent.ID); err != nil {
			return err
		}
		attempt.ExternalState, attempt.SavePath, attempt.Category = externalState, savePath, category
		attempt.SubmissionState = registry.SubmissionConfirmed
		attempt.LastSeenAt = &observedAt
		attempt.FailureClass = nil
		attempt.UpdatedAt = observedAt
		if _, err := tx.ExecContext(ctx, `UPDATE download_attempt SET external_state = ?, save_path = ?, category = ?, submission_state = ?, last_seen_at = ?, failure_class = NULL, updated_at = ? WHERE id = ?`,
			attempt.ExternalState, attempt.SavePath, attempt.Category, attempt.SubmissionState, attempt.LastSeenAt, attempt.UpdatedAt, attempt.ID); err != nil {
			return err
		}
		out, err = getAttempt(ctx, tx, attempt.ID)
		return err
	})
	return out, err
}

// MarkDownloadUnknown counts read-only probes separately from sends.
func (s *Store) MarkDownloadUnknown(ctx context.Context, attemptID int64, observedAt int64, class string) (registry.DownloadAttempt, error) {
	var out registry.DownloadAttempt
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		attempt, err := getAttempt(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if attempt.SubmissionState != registry.SubmissionSubmitted && attempt.SubmissionState != registry.SubmissionUnknown {
			return ErrInvalidTransition
		}
		if attempt.FailureClass != nil && *attempt.FailureClass == "selection_pending" {
			class = "selection_pending"
		}
		attempt.SubmissionState = registry.SubmissionUnknown
		attempt.Rechecks++
		attempt.LastSeenAt = &observedAt
		attempt.FailureClass = &class
		attempt.UpdatedAt = observedAt
		if _, err := tx.ExecContext(ctx, `UPDATE download_attempt SET submission_state = ?, last_seen_at = ?, failure_class = ?, updated_at = ?, rechecks=rechecks+1 WHERE id = ?`,
			attempt.SubmissionState, attempt.LastSeenAt, attempt.FailureClass, attempt.UpdatedAt, attempt.ID); err != nil {
			return err
		}
		out, err = getAttempt(ctx, tx, attempt.ID)
		return err
	})
	return out, err
}

// UpdateDownloadObservation stores only neutral downloader facts and the stall
// clock. Candidate and payload columns are immutable.
func (s *Store) UpdateDownloadObservation(ctx context.Context, attemptID int64, externalState, savePath, category *string, observedAt int64, stallSince *int64, lastDownloaded int64) (registry.DownloadAttempt, error) {
	var out registry.DownloadAttempt
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		attempt, err := getAttempt(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if attempt.SubmissionState == registry.SubmissionFailed {
			return ErrInvalidTransition
		}
		attempt.ExternalState, attempt.SavePath, attempt.Category = externalState, savePath, category
		attempt.LastSeenAt, attempt.StallSince, attempt.LastDownloaded, attempt.UpdatedAt = &observedAt, stallSince, lastDownloaded, observedAt
		if _, err := tx.ExecContext(ctx, `UPDATE download_attempt SET external_state = ?, save_path = ?, category = ?, last_seen_at = ?, stall_since = ?, last_downloaded = ?, updated_at = ? WHERE id = ?`,
			attempt.ExternalState, attempt.SavePath, attempt.Category, attempt.LastSeenAt, attempt.StallSince, attempt.LastDownloaded, attempt.UpdatedAt, attempt.ID); err != nil {
			return err
		}
		out, err = getAttempt(ctx, tx, attempt.ID)
		return err
	})
	return out, err
}

// CommitDownloadIngest is transaction B. It verifies the published ingest CAS,
// writes the local artifact and exact provenance, advances the episode, closes
// the attempt ledger, appends one event and marks the ingest committed. No file
// or network operation happens inside this transaction.
func (s *Store) CommitDownloadIngest(ctx context.Context, ingestID, expectedVersion int64) (registry.LibraryIngest, error) {
	var out registry.LibraryIngest
	err := s.withDispatchTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		ingest, err := getIngest(ctx, tx, ingestID)
		if err != nil {
			return err
		}
		if ingest.Version != expectedVersion {
			return fmt.Errorf("commit download ingest %d version %d (want %d): %w", ingestID, ingest.Version, expectedVersion, ErrVersionConflict)
		}
		if ingest.State != registry.IngestPublished {
			return fmt.Errorf("commit download ingest %d from %s: %w", ingestID, ingest.State, ErrInvalidTransition)
		}
		if ingest.StagedBytes <= 0 || strings.TrimSpace(ingest.Format) == "" || strings.TrimSpace(ingest.StagedSHA256) == "" {
			return fmt.Errorf("commit download ingest %d: exact bytes/format/hash evidence is required: %w", ingestID, ErrInvalidTransition)
		}
		attempt, err := getAttempt(ctx, tx, ingest.AttemptID)
		if err != nil {
			return err
		}
		job, err := getJob(ctx, tx, attempt.JobID)
		if err != nil {
			return err
		}
		if job.State != registry.JobIngesting || attempt.Generation != job.AttemptNo ||
			job.MediaType != ingest.MediaType || job.TMDBID != ingest.TMDBID ||
			job.Season == nil || ingest.Season == nil || *job.Season != *ingest.Season ||
			job.Episode == nil || ingest.Episode == nil || *job.Episode != *ingest.Episode {
			return ErrRegistrationDenied
		}
		grant, err := s.jobGrant(ctx, tx, job, attempt.Channel())
		if err != nil {
			return err
		}
		if grant.Reason != "" {
			return fmt.Errorf("%w: %s", ErrRegistrationDenied, grant.Reason)
		}
		var ledger registry.DownloadAttemptEpisode
		err = tx.QueryRowContext(ctx, `SELECT attempt_id, season, episode, state, source_file_index, source_rel_path, library_path, bytes, sha256, artifact_id, error_class, updated_at, measured_quality FROM download_attempt_episode WHERE attempt_id = ? AND season IS ? AND episode IS ?`,
			ingest.AttemptID, ingest.Season, ingest.Episode).
			Scan(&ledger.AttemptID, &ledger.Season, &ledger.Episode, &ledger.State,
				&ledger.SourceFileIndex, &ledger.SourceRelPath, &ledger.LibraryPath,
				&ledger.Bytes, &ledger.SHA256, &ledger.ArtifactID, &ledger.ErrorClass, &ledger.UpdatedAt, &ledger.MeasuredQuality)
		if err != nil {
			return fmt.Errorf("commit download ingest ledger: %w", err)
		}
		if (ledger.State != registry.AttemptEpisodeVerified && ledger.State != registry.AttemptEpisodePublished) ||
			ledger.Bytes == nil || *ledger.Bytes != ingest.StagedBytes ||
			ledger.SHA256 == nil || !strings.EqualFold(*ledger.SHA256, ingest.StagedSHA256) ||
			ledger.LibraryPath == nil || *ledger.LibraryPath != ingest.FinalPath {
			return fmt.Errorf("commit download ingest %d: ledger does not match prepared evidence: %w", ingestID, ErrInvalidTransition)
		}
		now := time.Now().Unix()
		kind, format, bytes := "mp4", ingest.Format, ingest.StagedBytes
		scanned, verifiedAt := false, now
		artifact := &registry.Artifact{
			TMDBID: &ingest.TMDBID, Season: ingest.Season, Episode: ingest.Episode,
			Path: &ingest.FinalPath, Kind: &kind, WrittenAt: &now, Scanned: &scanned,
			VerifiedAt: &verifiedAt, TaskID: &job.ID, Format: &format, Bytes: &bytes,
		}
		var artifactID int64
		if job.UpgradeFrom != nil {
			artifactID, err = transferUpgradeArtifact(ctx, tx, job, attempt, ingest, ledger, artifact)
		} else {
			artifactID, err = writeArtifactRow(ctx, tx, artifact)
		}
		if job.UpgradeFrom == nil && errors.Is(err, ErrExists) {
			err = tx.QueryRowContext(ctx, `
UPDATE artifact
SET written_at = ?, scanned = ?, verified_at = ?, task_id = ?, format = ?, bytes = ?
WHERE path = ? AND tmdb_id IS ? AND season IS ? AND episode IS ?
  AND lower(trim(kind)) = ?
RETURNING id`, artifact.WrittenAt, artifact.Scanned, artifact.VerifiedAt, artifact.TaskID, artifact.Format, artifact.Bytes,
				artifact.Path, artifact.TMDBID, artifact.Season, artifact.Episode, kind).Scan(&artifactID)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("repair artifact %q: %w", ingest.FinalPath, ErrArtifactConflict)
			}
		}
		if err != nil {
			return err
		}

		if err := retainFavoriteArtifact(ctx, tx, job, artifactID); err != nil {
			return err
		}
		if ingest.Season != nil && ingest.Episode != nil {
			if err := advanceEpisodeState(ctx, tx, ingest.TMDBID, *ingest.Season, *ingest.Episode, EpisodeStateMaterialized); err != nil {
				return fmt.Errorf("commit download ingest episode: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE download_attempt_episode SET state = ?, library_path = ?, bytes = ?, sha256 = ?, artifact_id = ?, error_class = NULL, updated_at = ? WHERE attempt_id = ? AND season IS ? AND episode IS ?`,
			registry.AttemptEpisodeRegistered, ingest.FinalPath, ingest.StagedBytes, ingest.StagedSHA256,
			artifactID, now, ingest.AttemptID, ingest.Season, ingest.Episode); err != nil {
			return err
		}
		committedVersion := ingest.Version + 1
		if _, err := tx.ExecContext(ctx, `UPDATE library_ingest SET state = ?, version = ?, committed_version = ?, updated_at = ?, finished_at = ? WHERE id = ? AND version = ?`,
			registry.IngestCommitted, committedVersion, committedVersion, now, now, ingest.ID, expectedVersion); err != nil {
			return err
		}
		_, err = appendEventTx(ctx, tx, "download.ingest.committed", map[string]any{
			"ingest_id": ingest.ID, "job_id": job.ID, "attempt_id": attempt.ID,
			"artifact_id": artifactID, "path": ingest.FinalPath, "bytes": ingest.StagedBytes,
			"format": ingest.Format, "sha256": ingest.StagedSHA256,
		})
		if err != nil {
			return err
		}
		out, err = getIngest(ctx, tx, ingest.ID)
		return err
	})
	return out, err
}

// MarkIngestCleaned records successful private-staging cleanup. It is separate
// from scan notification so recovery can retry only the unfinished side effect.
func (s *Store) MarkIngestCleaned(ctx context.Context, ingestID, expectedVersion int64, at int64) (registry.LibraryIngest, error) {
	return s.markIngestRecoveryFlag(ctx, ingestID, expectedVersion, "cleaned_at", at)
}

// MarkIngestScanNotified records a completed post-commit scan request.
func (s *Store) MarkIngestScanNotified(ctx context.Context, ingestID, expectedVersion int64, at int64) (registry.LibraryIngest, error) {
	return s.markIngestRecoveryFlag(ctx, ingestID, expectedVersion, "scan_notified_at", at)
}

func (s *Store) markIngestRecoveryFlag(ctx context.Context, ingestID, expectedVersion int64, column string, at int64) (registry.LibraryIngest, error) {
	if column != "cleaned_at" && column != "scan_notified_at" {
		return registry.LibraryIngest{}, errors.New("invalid ingest recovery flag")
	}
	var out registry.LibraryIngest
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := getIngest(ctx, tx, ingestID)
		if err != nil {
			return err
		}
		if current.Version != expectedVersion {
			return fmt.Errorf("mark ingest %d version %d (want %d): %w", ingestID, current.Version, expectedVersion, ErrVersionConflict)
		}
		if current.State != registry.IngestCommitted {
			return fmt.Errorf("mark ingest %d from %s: %w", ingestID, current.State, ErrInvalidTransition)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE library_ingest SET `+column+` = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`, at, at, ingestID, expectedVersion); err != nil {
			return err
		}
		out, err = getIngest(ctx, tx, ingestID)
		return err
	})
	return out, err
}

func sameNullableString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
