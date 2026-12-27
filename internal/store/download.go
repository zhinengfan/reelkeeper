package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// JobFilter narrows ListJobs. The zero value means every row.
type JobFilter struct {
	TMDBID        int64
	States        []registry.JobState
	ActiveOnly    bool
	ReservingOnly bool
	Limit         int
}

const activeJob = `j.state NOT IN ('completed', 'failed', 'canceled')`
const unresolvedJob = `EXISTS (SELECT 1 FROM download_attempt a WHERE a.job_id=j.id AND (` + unsettledAttempt + `))`

// Both create and retry hold the immediate write transaction. A v1 database
// can contain two active qualities, so do not replace its index by force.
func requireFreeEpisode(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, exceptID int64) error {
	if job.MediaType != "tv" {
		return nil
	}
	var other int64
	err := tx.QueryRowContext(ctx, `SELECT j.id FROM download_job j
WHERE j.tmdb_id=? AND j.season=? AND j.episode=? AND j.media_type='tv'
AND ((j.id != ? AND `+activeJob+`) OR `+unresolvedJob+`) LIMIT 1`,
		job.TMDBID, job.Season, job.Episode, exceptID).Scan(&other)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("episode already has active job %d: %w", other, ErrExists)
}

// CreateJob preserves terminal jobs as history.
func (s *Store) CreateJob(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, error) {
	return s.createJob(ctx, job, false)
}

func (s *Store) CreateAgentJob(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, error) {
	if job.MediaType != "tv" || job.Authorization != registry.JobAuthorizationManual || job.Season == nil || job.Episode == nil {
		return registry.DownloadJob{}, ErrInvalidTransition
	}
	return s.createJob(ctx, job, true)
}

func (s *Store) createJob(ctx context.Context, job registry.DownloadJob, restricted bool) (registry.DownloadJob, error) {
	if job.State == "" {
		job.State = registry.JobRequested
	}
	if job.State != registry.JobRequested {
		return registry.DownloadJob{}, fmt.Errorf("create download job tmdb=%d: new job must be requested: %w",
			job.TMDBID, ErrInvalidTransition)
	}
	if job.FinishedAt != nil {
		return registry.DownloadJob{}, fmt.Errorf("create download job tmdb=%d: requested job cannot be finished", job.TMDBID)
	}
	if job.Version == 0 {
		job.Version = 1
	}
	if job.Version != 1 {
		return registry.DownloadJob{}, fmt.Errorf("create download job tmdb=%d: new job version must be 1", job.TMDBID)
	}
	job.TargetQuality = strings.TrimSpace(job.TargetQuality)
	job.MinQuality = strings.TrimSpace(job.MinQuality)
	if job.MinQuality == "" {
		job.MinQuality, job.LegacyQuality = job.TargetQuality, true
	} else if err := rules.ValidateQuality(job.TargetQuality, job.MinQuality); err != nil {
		return registry.DownloadJob{}, err
	}
	if job.QualityUpgrade == "" {
		job.QualityUpgrade = string(rules.UpgradeManual)
	}
	if job.QualityUpgrade != string(rules.UpgradeManual) && job.QualityUpgrade != string(rules.UpgradeAuto) || job.MinWidth < 0 || job.MinHeight < 0 {
		return registry.DownloadJob{}, errors.New("download job: invalid quality policy")
	}
	if strings.TrimSpace(job.IdemKey) == "" {
		job.IdemKey = jobIdemKey(job)
	}
	if err := registry.ValidDownloadJob(&job); err != nil {
		return registry.DownloadJob{}, err
	}
	now := time.Now().Unix()
	if job.CreatedAt == 0 {
		job.CreatedAt = now
	}
	if job.UpdatedAt == 0 {
		job.UpdatedAt = now
	}

	var id int64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if job.Authorization == registry.JobAuthorizationIntent && job.Route != "" && job.Season != nil && job.Episode != nil {
			d, err := s.episodeGrant(ctx, tx, registry.EpisodeKey{MediaType: job.MediaType, TMDBID: job.TMDBID, Season: *job.Season, Episode: *job.Episode}, false)
			if err != nil {
				return err
			}
			if d.Reason != "" || job.IntentID == nil || job.IntentRevision == nil || *job.IntentID != d.Intent.ID || *job.IntentRevision != d.Intent.Revision {
				return ErrVersionConflict
			}
		}
		if restricted {
			intents, err := listTitleSaveIntents(ctx, tx, job.TMDBID)
			if err != nil {
				return err
			}
			if registry.BlocksAgentRequest(intents, job.TMDBID, *job.Season, *job.Episode) {
				return ErrVersionConflict
			}
		}
		if err := requireFreeEpisode(ctx, tx, job, 0); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
INSERT INTO download_job (
  idem_key, media_type, tmdb_id, season, episode, target_quality, state, version,
  intent_id, intent_revision, attempt_no, next_attempt_at, resume_state,
  wait_reason, error_class, error_detail, created_at, updated_at, finished_at,
  authorization, upgrade_from, route, `+jobQualityColumns+`
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			job.IdemKey, job.MediaType, job.TMDBID, job.Season, job.Episode,
			job.TargetQuality, string(job.State), job.Version, job.IntentID,
			job.IntentRevision, job.AttemptNo, job.NextAttemptAt, job.ResumeState,
			job.WaitReason, job.ErrorClass, job.ErrorDetail, job.CreatedAt,
			job.UpdatedAt, job.FinishedAt, string(job.Authorization), job.UpgradeFrom, job.Route,
			job.MinQuality, job.QualityUpgrade, job.QualityRevision, job.MinWidth, job.MinHeight, job.LegacyQuality)
		if err != nil {
			if isConstraintViolation(err) {
				return fmt.Errorf("create download job tmdb=%d: %w", job.TMDBID, ErrExists)
			}
			return fmt.Errorf("create download job tmdb=%d: %w", job.TMDBID, err)
		}
		id, err = result.LastInsertId()
		if err != nil {
			return fmt.Errorf("create download job tmdb=%d: last insert id: %w", job.TMDBID, err)
		}
		_, err = appendEventTx(ctx, tx, "download.job.requested", map[string]any{
			"job_id": id, "tmdb_id": job.TMDBID, "season": job.Season,
			"episode": job.Episode, "target_quality": job.TargetQuality, "min_quality": job.MinQuality,
			"quality_upgrade": job.QualityUpgrade, "quality_revision": job.QualityRevision,
			"intent_id": job.IntentID, "intent_revision": job.IntentRevision,
			"authorization": job.Authorization, "upgrade_from": job.UpgradeFrom,
		})
		return err
	})
	if err != nil {
		return registry.DownloadJob{}, err
	}
	return s.GetJob(ctx, id)
}

const jobSelect = `SELECT id, idem_key, media_type, tmdb_id, season, episode, target_quality, state,
       version, intent_id, intent_revision, attempt_no, next_attempt_at,
       resume_state, wait_reason, error_class, error_detail, created_at,
       updated_at, finished_at, authorization, upgrade_from, `

// GetJob returns one job by id.
func (s *Store) GetJob(ctx context.Context, id int64) (registry.DownloadJob, error) {
	return readJob(ctx, s.db, id, s.jobColumns())
}

func getJob(ctx context.Context, q queryer, id int64) (registry.DownloadJob, error) {
	return readJob(ctx, q, id, currentJobColumns)
}

func readJob(ctx context.Context, q queryer, id int64, quality string) (registry.DownloadJob, error) {
	row := q.QueryRowContext(ctx, jobSelect+quality+" FROM download_job WHERE id = ?", id)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.DownloadJob{}, fmt.Errorf("download job %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return registry.DownloadJob{}, fmt.Errorf("get download job %d: %w", id, err)
	}
	return job, nil
}

func scanJob(row interface{ Scan(...any) error }) (registry.DownloadJob, error) {
	var job registry.DownloadJob
	err := row.Scan(&job.ID, &job.IdemKey, &job.MediaType, &job.TMDBID, &job.Season,
		&job.Episode, &job.TargetQuality, &job.State, &job.Version, &job.IntentID,
		&job.IntentRevision, &job.AttemptNo, &job.NextAttemptAt, &job.ResumeState,
		&job.WaitReason, &job.ErrorClass, &job.ErrorDetail, &job.CreatedAt,
		&job.UpdatedAt, &job.FinishedAt, &job.Authorization, &job.UpgradeFrom, &job.Route, &job.PanCursor, &job.StepFailures,
		&job.MinQuality, &job.QualityUpgrade, &job.QualityRevision, &job.MinWidth, &job.MinHeight, &job.LegacyQuality)
	return job, err
}

// ListJobs returns jobs oldest first, optionally filtered.
func (s *Store) ListJobs(ctx context.Context, filter JobFilter) ([]registry.DownloadJob, error) {
	query := jobSelect + s.jobColumns() + " FROM download_job j WHERE 1 = 1"
	args := []any{}
	if filter.TMDBID != 0 {
		query += ` AND tmdb_id = ?`
		args = append(args, filter.TMDBID)
	}
	if len(filter.States) > 0 {
		placeholders := make([]string, len(filter.States))
		for i, state := range filter.States {
			placeholders[i] = "?"
			args = append(args, string(state))
		}
		query += ` AND state IN (` + strings.Join(placeholders, ",") + `)`
	}
	if filter.ReservingOnly {
		query += ` AND (` + activeJob + ` OR ` + unresolvedJob + `)`
	} else if filter.ActiveOnly {
		query += " AND " + activeJob
	}
	query += `
ORDER BY id
LIMIT ?`
	args = append(args, normalizeLimit(filter.Limit))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list download jobs: %w", err)
	}
	defer rows.Close()

	var out []registry.DownloadJob
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("list download jobs: scan row: %w", err)
		}
		out = append(out, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list download jobs: %w", err)
	}
	return out, nil
}

// TransitionJob moves a job with an optimistic version CAS. The current state
// is read and the legal edge is checked in the same transaction as the update,
// so a stale caller cannot skip a state or overwrite a newer decision.
func (s *Store) TransitionJob(ctx context.Context, id, expectedVersion int64, next registry.JobState, opts registry.JobTransition) (registry.DownloadJob, error) {
	var out registry.DownloadJob
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := getJob(ctx, tx, id)
		if err != nil {
			return err
		}
		if current.Version != expectedVersion {
			return fmt.Errorf("transition download job %d version %d (want %d): %w",
				id, current.Version, expectedVersion, ErrVersionConflict)
		}
		renew := current.State == registry.JobWaiting && next == registry.JobWaiting &&
			current.ResumeState != nil && *current.ResumeState == string(opts.ResumeState) && opts.RejectedAttempt == 0 && opts.AttemptNo == nil &&
			(opts.WaitReason == "external_conflict" || opts.ResumeState == registry.JobQueued && opts.WaitReason == "add_unknown" ||
				opts.WaitReason == "quality_policy_changed" || opts.WaitReason == "quality_unknown" ||
				opts.WaitReason == FavoriteSyncRequired || opts.WaitReason == "episode_date_pending" ||
				opts.ResumeState == registry.JobIngesting && (opts.WaitReason == "registration_review" || opts.WaitReason == "registration_retry"))
		if !renew && !registry.ValidJobTransition(current.State, next) {
			return fmt.Errorf("transition download job %d from %s to %s: %w",
				id, current.State, next, ErrInvalidTransition)
		}
		retry := current.State == registry.JobFailed && next == registry.JobRequested ||
			current.Paused() && string(next) == *current.ResumeState
		if next == registry.JobRequested || retry {
			if err := requireFreeEpisode(ctx, tx, current, current.ID); err != nil {
				return err
			}
			if err := registry.ValidDownloadJob(&current); err != nil {
				return fmt.Errorf("retry download job %d: %w", id, err)
			}
		}
		if retry {
			if _, err := s.retryGrant(ctx, tx, current); err != nil {
				return err
			}
		}
		if !renew && current.State == registry.JobWaiting && next != registry.JobFailed && next != registry.JobCanceled &&
			(current.ResumeState == nil || *current.ResumeState != string(next)) {
			return fmt.Errorf("transition download job %d from waiting to %s: %w",
				id, next, ErrInvalidTransition)
		}
		if opts.RejectedAttempt != 0 {
			if err := rejectDownloadFile(ctx, tx, current, next, opts); err != nil {
				return err
			}
		}
		if next == registry.JobWaiting {
			if !registry.ValidJobResumeState(opts.ResumeState) || (!renew && opts.ResumeState != current.State && opts.RejectedAttempt == 0) ||
				strings.TrimSpace(opts.WaitReason) == "" || opts.NextAttemptAt == nil {
				return fmt.Errorf("transition download job %d to waiting: resume_state must equal %s and wait_reason/next_attempt_at are required: %w",
					id, current.State, ErrInvalidTransition)
			}
		}
		if opts.AttemptNo != nil && *opts.AttemptNo < current.AttemptNo {
			return fmt.Errorf("transition download job %d: attempt_no cannot move backwards: %w", id, ErrInvalidTransition)
		}

		now := time.Now().Unix()
		var resumeState, waitReason, nextAttemptAt, errorClass, errorDetail, finishedAt any
		if next == registry.JobWaiting {
			resumeState = string(opts.ResumeState)
			waitReason = strings.TrimSpace(opts.WaitReason)
			nextAttemptAt = *opts.NextAttemptAt
		}
		if next == registry.JobFailed {
			if strings.TrimSpace(opts.ErrorClass) != "" {
				errorClass = strings.TrimSpace(opts.ErrorClass)
			}
			if strings.TrimSpace(opts.ErrorDetail) != "" {
				errorDetail = strings.TrimSpace(opts.ErrorDetail)
			}
		}
		if next.ClosesCoordinate() {
			if opts.FinishedAt != nil {
				finishedAt = *opts.FinishedAt
			} else {
				finishedAt = now
			}
		}

		attemptNo := current.AttemptNo
		if opts.AttemptNo != nil {
			attemptNo = *opts.AttemptNo
		}
		failures := 0
		if !retry && (next == registry.JobWaiting && opts.RejectedAttempt == 0 ||
			current.State == registry.JobWaiting && !next.ClosesCoordinate()) {
			failures = current.StepFailures
		}
		if opts.StepFailed {
			if next != registry.JobWaiting || opts.RejectedAttempt != 0 || (current.State != registry.JobQueued && current.State != registry.JobVerifying) {
				return ErrInvalidTransition
			}
			failures++
		}
		var cursor string
		switch {
		case next == registry.JobWaiting && opts.ResumeState == registry.JobSearching:
			cursor = opts.PanCursor
		case next == registry.JobSearching && current.State == registry.JobWaiting:
			cursor = current.PanCursor
		}
		result, err := tx.ExecContext(ctx, `
UPDATE download_job
SET state = ?, version = version + 1, updated_at = ?, pan_cursor = ?, step_failures = ?,
    resume_state = ?, wait_reason = ?, next_attempt_at = ?,
    error_class = ?, error_detail = ?, attempt_no = ?, finished_at = ?
WHERE id = ? AND version = ?`,
			string(next), now, cursor, failures, resumeState, waitReason, nextAttemptAt,
			errorClass, errorDetail, attemptNo, finishedAt, id, expectedVersion)
		if err != nil {
			if isConstraintViolation(err) {
				return fmt.Errorf("transition download job %d: %w", id, ErrExists)
			}
			return fmt.Errorf("transition download job %d: %w", id, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("transition download job %d: rows affected: %w", id, err)
		}
		if affected == 0 {
			return fmt.Errorf("transition download job %d: %w", id, ErrVersionConflict)
		}
		if (next == registry.JobCanceled || next == registry.JobFailed) && (current.State == registry.JobDownloading || current.State == registry.JobQueued || current.State == registry.JobWaiting && current.ResumeState != nil && (*current.ResumeState == "downloading" || *current.ResumeState == "queued")) {
			if _, err := tx.ExecContext(ctx, `UPDATE download_attempt SET failure_class='action_open'
 WHERE job_id=? AND generation=? AND submission_state='confirmed'
 AND NOT EXISTS (SELECT 1 FROM download_delivery d WHERE d.attempt_id=download_attempt.id
   AND d.phase='fetch' AND d.state IN ('pending','confirmed')
   AND NOT EXISTS (SELECT 1 FROM download_delivery t WHERE t.attempt_id=d.attempt_id
     AND t.phase='transfer' AND t.state!='confirmed'))`, current.ID, current.AttemptNo); err != nil {
				return err
			}
		}
		if next == registry.JobCanceled || next == registry.JobFailed || opts.RejectedAttempt != 0 {
			if err := markSelectionPending(ctx, tx, current, opts.RejectedAttempt); err != nil {
				return err
			}
		}
		out, err = getJob(ctx, tx, id)
		if err != nil {
			return err
		}
		_, err = appendEventTx(ctx, tx, "download.job.state", map[string]any{
			"job_id": id, "from": current.State, "to": next, "version": out.Version,
			"resume_state": opts.ResumeState, "wait_reason": strings.TrimSpace(opts.WaitReason),
			"next_attempt_at": opts.NextAttemptAt, "error_class": errorClass,
			"error_detail": errorDetail,
		})
		return err
	})
	return out, err
}

// CreateAttempt inserts one candidate/submission generation. Generation 0 means
// "next for this job"; the unique (job_id, generation) index rejects a duplicate.
func (s *Store) CreateAttempt(ctx context.Context, attempt registry.DownloadAttempt) (registry.DownloadAttempt, error) {
	if attempt.SubmissionState == "" {
		attempt.SubmissionState = registry.SubmissionPending
	}
	now := time.Now().Unix()
	if attempt.CreatedAt == 0 {
		attempt.CreatedAt = now
	}
	if attempt.UpdatedAt == 0 {
		attempt.UpdatedAt = now
	}

	var id int64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if attempt.Generation <= 0 {
			err := tx.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(generation), 0) + 1 FROM download_attempt WHERE job_id = ?`,
				attempt.JobID).Scan(&attempt.Generation)
			if err != nil {
				return fmt.Errorf("create download attempt: next generation: %w", err)
			}
		}
		if err := registry.ValidDownloadAttempt(&attempt); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
INSERT INTO download_attempt (
  job_id, generation, candidate_snapshot, prowlarr_guid, payload_ref,
  payload_sha256, downloader_kind, downloader_instance_id, external_id,
  external_state, save_path, tags, category, submission_state, submitted_at,
  submit_count, last_seen_at, stall_since, last_downloaded, failure_class, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			attempt.JobID, attempt.Generation, attempt.CandidateSnapshot,
			attempt.ProwlarrGUID, attempt.PayloadRef, attempt.PayloadSHA256,
			attempt.DownloaderKind, attempt.DownloaderInstanceID, attempt.ExternalID,
			attempt.ExternalState, attempt.SavePath, attempt.Tags, attempt.Category,
			attempt.SubmissionState, attempt.SubmittedAt, attempt.SubmitCount,
			attempt.LastSeenAt, attempt.StallSince, attempt.LastDownloaded, attempt.FailureClass,
			attempt.CreatedAt, attempt.UpdatedAt)
		if err != nil {
			if isConstraintViolation(err) {
				return fmt.Errorf("create download attempt job=%d: %w", attempt.JobID, ErrExists)
			}
			return fmt.Errorf("create download attempt job=%d: %w", attempt.JobID, err)
		}
		id, err = result.LastInsertId()
		if err != nil {
			return fmt.Errorf("create download attempt job=%d: last insert id: %w", attempt.JobID, err)
		}
		return nil
	})
	if err != nil {
		return registry.DownloadAttempt{}, err
	}
	return s.GetAttempt(ctx, id)
}

const selectAttempt = `
SELECT id, job_id, generation, candidate_snapshot, prowlarr_guid, payload_ref,
       payload_sha256, downloader_kind, downloader_instance_id, external_id,
       external_state, save_path, tags, category, submission_state, submitted_at,
       submit_count, last_seen_at, stall_since, last_downloaded, failure_class, created_at, updated_at, `

func (s *Store) recheckColumn() string {
	if s.legacyDownload {
		return "0"
	}
	return "rechecks"
}

func (s *Store) GetAttempt(ctx context.Context, id int64) (registry.DownloadAttempt, error) {
	return readAttempt(ctx, s.db, id, s.recheckColumn())
}

func getAttempt(ctx context.Context, q queryer, id int64) (registry.DownloadAttempt, error) {
	return readAttempt(ctx, q, id, "rechecks")
}

func readAttempt(ctx context.Context, q queryer, id int64, rechecks string) (registry.DownloadAttempt, error) {
	row := q.QueryRowContext(ctx, selectAttempt+rechecks+` FROM download_attempt
WHERE id = ?`, id)
	var attempt registry.DownloadAttempt
	err := row.Scan(&attempt.ID, &attempt.JobID, &attempt.Generation,
		&attempt.CandidateSnapshot, &attempt.ProwlarrGUID, &attempt.PayloadRef,
		&attempt.PayloadSHA256, &attempt.DownloaderKind, &attempt.DownloaderInstanceID,
		&attempt.ExternalID, &attempt.ExternalState, &attempt.SavePath, &attempt.Tags,
		&attempt.Category, &attempt.SubmissionState, &attempt.SubmittedAt,
		&attempt.SubmitCount, &attempt.LastSeenAt, &attempt.StallSince, &attempt.LastDownloaded,
		&attempt.FailureClass, &attempt.CreatedAt, &attempt.UpdatedAt, &attempt.Rechecks)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.DownloadAttempt{}, fmt.Errorf("download attempt %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return registry.DownloadAttempt{}, fmt.Errorf("get download attempt %d: %w", id, err)
	}
	return attempt, nil
}

// UpdateAttempt replaces the mutable downloader facts by id. Candidate and
// payload evidence is immutable once recorded, but a nil field may be filled
// once; a new candidate needs a new attempt generation rather than an overwrite.
func (s *Store) UpdateAttempt(ctx context.Context, attempt registry.DownloadAttempt) (registry.DownloadAttempt, error) {
	if attempt.ID <= 0 {
		return registry.DownloadAttempt{}, errors.New("update download attempt: id is zero")
	}
	if attempt.SubmissionState == "" {
		attempt.SubmissionState = registry.SubmissionPending
	}
	if err := registry.ValidDownloadAttempt(&attempt); err != nil {
		return registry.DownloadAttempt{}, err
	}
	if attempt.UpdatedAt == 0 {
		attempt.UpdatedAt = time.Now().Unix()
	}
	var out registry.DownloadAttempt
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := getAttempt(ctx, tx, attempt.ID)
		if err != nil {
			return err
		}
		if current.JobID != attempt.JobID || current.Generation != attempt.Generation {
			return fmt.Errorf("update download attempt %d: job/generation are immutable", attempt.ID)
		}
		_, err = tx.ExecContext(ctx, `
UPDATE download_attempt
SET candidate_snapshot = COALESCE(candidate_snapshot, ?),
    prowlarr_guid = COALESCE(prowlarr_guid, ?),
    payload_ref = COALESCE(payload_ref, ?),
    payload_sha256 = COALESCE(payload_sha256, ?),
    downloader_kind = ?, downloader_instance_id = ?, external_id = ?,
    external_state = ?, save_path = ?, tags = ?, category = ?,
    submission_state = ?, submitted_at = ?, submit_count = ?, last_seen_at = ?, stall_since = ?, last_downloaded = ?, failure_class = ?,
    updated_at = ?
WHERE id = ?`,
			attempt.CandidateSnapshot, attempt.ProwlarrGUID, attempt.PayloadRef,
			attempt.PayloadSHA256, attempt.DownloaderKind, attempt.DownloaderInstanceID,
			attempt.ExternalID, attempt.ExternalState, attempt.SavePath, attempt.Tags,
			attempt.Category, attempt.SubmissionState, attempt.SubmittedAt,
			attempt.SubmitCount, attempt.LastSeenAt, attempt.StallSince, attempt.LastDownloaded, attempt.FailureClass, attempt.UpdatedAt, attempt.ID)
		if err != nil {
			return fmt.Errorf("update download attempt %d: %w", attempt.ID, err)
		}
		out, err = getAttempt(ctx, tx, attempt.ID)
		return err
	})
	return out, err
}

// CreateDownloadTorrent records one (downloader instance, infohash) identity.
// Ownership is recorded exactly as given; nothing is adopted automatically.
func (s *Store) CreateDownloadTorrent(ctx context.Context, torrent registry.DownloadTorrent) (registry.DownloadTorrent, error) {
	if torrent.Ownership == "" {
		torrent.Ownership = registry.TorrentOwnershipUnresolved
	}
	if err := registry.ValidDownloadTorrent(&torrent); err != nil {
		return registry.DownloadTorrent{}, err
	}
	if torrent.CreatedAt == 0 {
		torrent.CreatedAt = time.Now().Unix()
	}
	result, err := s.db.ExecContext(ctx, `
INSERT INTO download_torrent (
  downloader_kind, downloader_instance_id, infohash, ownership,
  expected_save_path, expected_category, created_at, last_observed_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		torrent.DownloaderKind, torrent.DownloaderInstanceID, torrent.Infohash,
		torrent.Ownership, torrent.ExpectedSavePath, torrent.ExpectedCategory,
		torrent.CreatedAt, torrent.LastObservedAt)
	if err != nil {
		if isConstraintViolation(err) {
			return registry.DownloadTorrent{}, fmt.Errorf("create download torrent %s: %w", torrent.Infohash, ErrExists)
		}
		return registry.DownloadTorrent{}, fmt.Errorf("create download torrent %s: %w", torrent.Infohash, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return registry.DownloadTorrent{}, fmt.Errorf("create download torrent %s: last insert id: %w", torrent.Infohash, err)
	}
	return s.GetDownloadTorrent(ctx, id)
}

// GetDownloadTorrent returns one torrent row by id.
func (s *Store) GetDownloadTorrent(ctx context.Context, id int64) (registry.DownloadTorrent, error) {
	return getDownloadTorrent(ctx, s.db, `
SELECT id, downloader_kind, downloader_instance_id, infohash, ownership,
       expected_save_path, expected_category, created_at, last_observed_at, selection_state, selection_hash
FROM download_torrent
WHERE id = ?`, id)
}

// GetDownloadTorrentByIdentity returns the row for a downloader instance and
// infohash. The unique index makes this at most one row.
func (s *Store) GetDownloadTorrentByIdentity(ctx context.Context, kind, instanceID, infohash string) (registry.DownloadTorrent, error) {
	return getDownloadTorrent(ctx, s.db, `
SELECT id, downloader_kind, downloader_instance_id, infohash, ownership,
       expected_save_path, expected_category, created_at, last_observed_at, selection_state, selection_hash
FROM download_torrent
WHERE downloader_kind = ? AND downloader_instance_id = ? AND infohash = ?`,
		kind, instanceID, infohash)
}

func getDownloadTorrent(ctx context.Context, q queryer, query string, args ...any) (registry.DownloadTorrent, error) {
	row := q.QueryRowContext(ctx, query, args...)
	var torrent registry.DownloadTorrent
	err := row.Scan(&torrent.ID, &torrent.DownloaderKind, &torrent.DownloaderInstanceID,
		&torrent.Infohash, &torrent.Ownership, &torrent.ExpectedSavePath,
		&torrent.ExpectedCategory, &torrent.CreatedAt, &torrent.LastObservedAt, &torrent.SelectionState, &torrent.SelectionHash)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.DownloadTorrent{}, fmt.Errorf("download torrent: %w", ErrNotFound)
	}
	if err != nil {
		return registry.DownloadTorrent{}, fmt.Errorf("get download torrent: %w", err)
	}
	return torrent, nil
}

// UpsertAttemptEpisode writes one ledger row. Re-running the same episode
// updates its progress without creating a second row.
func (s *Store) UpsertAttemptEpisode(ctx context.Context, episode registry.DownloadAttemptEpisode) error {
	if err := registry.ValidDownloadAttemptEpisode(&episode); err != nil {
		return err
	}
	if episode.UpdatedAt == 0 {
		episode.UpdatedAt = time.Now().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO download_attempt_episode (
  attempt_id, season, episode, state, source_file_index, source_rel_path,
  library_path, bytes, sha256, artifact_id, error_class, updated_at, measured_quality, measured_width, measured_height
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(attempt_id, season, episode) DO UPDATE SET
  state = excluded.state,
  source_file_index = excluded.source_file_index,
  source_rel_path = excluded.source_rel_path,
  library_path = excluded.library_path,
  bytes = excluded.bytes,
  sha256 = excluded.sha256,
  measured_quality = excluded.measured_quality,
  measured_width = excluded.measured_width,
  measured_height = excluded.measured_height,
  artifact_id = excluded.artifact_id,
  error_class = excluded.error_class,
  updated_at = excluded.updated_at`,
		episode.AttemptID, episode.Season, episode.Episode, episode.State,
		episode.SourceFileIndex, episode.SourceRelPath, episode.LibraryPath,
		episode.Bytes, episode.SHA256, episode.ArtifactID, episode.ErrorClass,
		episode.UpdatedAt, episode.MeasuredQuality, episode.MeasuredWidth, episode.MeasuredHeight)
	if err != nil {
		return fmt.Errorf("upsert attempt episode %d S%02dE%02d: %w",
			episode.AttemptID, episode.Season, episode.Episode, err)
	}
	return nil
}

// ListAttemptEpisodes returns one attempt's ledger ordered by coordinates.
func (s *Store) ListAttemptEpisodes(ctx context.Context, attemptID int64) ([]registry.DownloadAttemptEpisode, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT attempt_id, season, episode, state, source_file_index, source_rel_path,
       library_path, bytes, sha256, artifact_id, error_class, updated_at, measured_quality, `+s.measuredDimensions()+`
FROM download_attempt_episode
WHERE attempt_id = ?
ORDER BY season, episode`, attemptID)
	if err != nil {
		return nil, fmt.Errorf("list attempt episodes %d: %w", attemptID, err)
	}
	defer rows.Close()

	var out []registry.DownloadAttemptEpisode
	for rows.Next() {
		var episode registry.DownloadAttemptEpisode
		if err := rows.Scan(&episode.AttemptID, &episode.Season, &episode.Episode,
			&episode.State, &episode.SourceFileIndex, &episode.SourceRelPath,
			&episode.LibraryPath, &episode.Bytes, &episode.SHA256,
			&episode.ArtifactID, &episode.ErrorClass, &episode.UpdatedAt, &episode.MeasuredQuality, &episode.MeasuredWidth, &episode.MeasuredHeight); err != nil {
			return nil, fmt.Errorf("list attempt episodes %d: scan row: %w", attemptID, err)
		}
		out = append(out, episode)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list attempt episodes %d: %w", attemptID, err)
	}
	return out, nil
}

func jobIdemKey(job registry.DownloadJob) string {
	if job.Season != nil && job.Episode != nil {
		return fmt.Sprintf("%s:%d:S%02dE%02d:%s", job.MediaType, job.TMDBID,
			*job.Season, *job.Episode, job.TargetQuality)
	}
	return fmt.Sprintf("%s:%d:%s", job.MediaType, job.TMDBID, job.TargetQuality)
}
