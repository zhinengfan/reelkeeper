package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

const deliverySchema = `
CREATE TABLE download_delivery (
  attempt_id INTEGER NOT NULL REFERENCES download_attempt(id),
  phase TEXT NOT NULL CHECK (phase IN ('transfer','fetch')),
  state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','submitted','confirmed','unknown','failed')),
  version INTEGER NOT NULL DEFAULT 1,
  checks INTEGER NOT NULL DEFAULT 0,
  receipt_ref TEXT NOT NULL DEFAULT '',
  receipt_sha256 TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL,
  PRIMARY KEY(attempt_id,phase)
);`

type DeliveryBinding struct {
	Transfer bool
}

// DeliveryNotSent is a provider result. A local reservation rollback also
// restores pending, but does not consume the provider retry budget.
const DeliveryNotSent = "not_sent"

const (
	HandoffDigestMismatch = "handoff_digest"
	HandoffReplaced       = "handoff_replaced"
	HandoffChanged        = "handoff_changed"
)

// Close only a local copy. A remote send or an explicit file selection must
// never be released as a side effect of rejecting an automatic handoff.
func rejectHandoff(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, attempt int64, reason string) error {
	if job.State != registry.JobDownloading {
		return ErrInvalidTransition
	}
	res, err := tx.ExecContext(ctx, `UPDATE download_delivery SET state='failed',version=version+1,updated_at=unixepoch()
 WHERE attempt_id=?1 AND phase='fetch' AND state='submitted'
 AND NOT EXISTS (SELECT 1 FROM download_delivery WHERE attempt_id=?1 AND phase='transfer')
 AND EXISTS (SELECT 1 FROM download_attempt a JOIN download_job j ON j.id=a.job_id
   WHERE a.id=?1 AND a.job_id=?2 AND a.generation=?3 AND a.downloader_kind='pan' AND a.submission_state='submitted'
   AND (j.authorization='intent' OR (j.route!='' AND json_extract(j.route,'$.handoff') IS NULL)))`,
		attempt, job.ID, job.AttemptNo)
	if err != nil {
		return err
	}
	if count, err := res.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return ErrInvalidTransition
	}
	_, err = tx.ExecContext(ctx, `UPDATE download_attempt SET submission_state='failed',external_state=?,updated_at=unixepoch() WHERE id=?`,
		reason, attempt)
	return err
}

func deliveryDigest(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil
}

func (s DownloadSubmission) validateDelivery(a registry.DownloadAttempt) error {
	e := s.Episode
	if !a.IsDelivery() || a.DownloaderKind == registry.DeliveryBTFile && s.Delivery.Transfer || a.DownloaderInstanceID == "" || a.SavePath == nil || !filepath.IsAbs(*a.SavePath) ||
		a.ExternalID == nil || !deliveryDigest(*a.ExternalID) || a.PayloadSHA256 == nil || !deliveryDigest(*a.PayloadSHA256) ||
		a.PayloadRef == nil || *a.PayloadRef != *a.PayloadSHA256+".payload" ||
		e.Bytes == nil || *e.Bytes <= 0 || e.SourceRelPath == nil || !filepath.IsLocal(*e.SourceRelPath) ||
		e.SourceFileIndex != nil || s.Torrent != (registry.DownloadTorrent{}) {
		return ErrInvalidTransition
	}
	return nil
}

const priorTransfers = ` FROM download_attempt a
 JOIN download_attempt p ON p.id<a.id AND p.downloader_kind=a.downloader_kind
 AND p.downloader_instance_id=a.downloader_instance_id AND p.category=a.category AND p.external_id=a.external_id
 JOIN download_delivery d ON d.attempt_id=p.id
 WHERE a.id=? AND d.phase='transfer' AND d.state='confirmed'`

// Several retries may have checked the same receipt. Only its first confirmed
// attempt holds the selection that was actually sent to the provider.
func (s *Store) DeliveryOrigin(ctx context.Context, step registry.DeliveryStep) (ref, sha string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT p.payload_ref,p.payload_sha256`+priorTransfers+`
 AND d.receipt_ref=? AND d.receipt_sha256=? ORDER BY p.id LIMIT 1`,
		step.AttemptID, step.ReceiptRef, step.ReceiptSHA256).Scan(&ref, &sha)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

func (b DeliveryBinding) insert(ctx context.Context, tx *sql.Tx, a registry.DownloadAttempt, at int64) error {
	if b.Transfer {
		state := registry.SubmissionPending
		var ref, sha string
		// A retry gets its own fetch. Recheck the original target before
		// fetching a file version already transferred to the same account.
		err := tx.QueryRowContext(ctx, `SELECT d.receipt_ref,d.receipt_sha256`+priorTransfers+`
 ORDER BY p.id DESC LIMIT 1`, a.ID).Scan(&ref, &sha)
		if err == nil {
			if !deliveryDigest(sha) || ref != sha+".payload" {
				return ErrInvalidTransition
			}
			state = registry.SubmissionUnknown
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO download_delivery(attempt_id,phase,state,receipt_ref,receipt_sha256,updated_at)
 VALUES(?,'transfer',?,?,?,?)`, a.ID, state, ref, sha, at); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO download_delivery(attempt_id,phase,updated_at) VALUES(?,'fetch',?)", a.ID, at)
	return err
}

func readDelivery(ctx context.Context, q queryer, attempt int64, phase string) (registry.DeliveryStep, error) {
	var d registry.DeliveryStep
	err := q.QueryRowContext(ctx, `SELECT attempt_id,phase,state,version,checks,receipt_ref,receipt_sha256,updated_at
FROM download_delivery WHERE attempt_id=? AND phase=?`, attempt, phase).Scan(&d.AttemptID, &d.Phase, &d.State, &d.Version, &d.Checks, &d.ReceiptRef, &d.ReceiptSHA256, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

func (s *Store) DeliveryStep(ctx context.Context, attempt int64, phase string) (registry.DeliveryStep, error) {
	return readDelivery(ctx, s.db, attempt, phase)
}

// A lower floor can admit a previously undersized file. Changing preferences
// cannot revive corrupt media or reset an exhausted phase of the same grant.
func (s *Store) DeliveryExclusions(ctx context.Context, job registry.DownloadJob, minWidth, minHeight int) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT CASE WHEN e.error_class='handoff_digest' THEN a.payload_sha256 ELSE a.external_id END,
 CASE WHEN e.error_class GLOB 'duration_ns_*' AND e.measured_width>=? AND e.measured_height>=? THEN e.error_class
      WHEN e.state='rejected' THEN 'delivery_policy' ELSE j.error_class END
 FROM download_job j JOIN download_attempt a ON a.job_id=j.id
 JOIN download_attempt_episode e ON e.attempt_id=a.id
 WHERE j.tmdb_id=? AND e.season=? AND e.episode=? AND a.downloader_kind='pan'
 AND ((e.state='rejected' AND e.error_class IS NOT 'handoff_replaced' AND NOT (
   e.error_class='verification' AND e.measured_width>0 AND e.measured_height>0
   AND (e.measured_width<j.min_width OR e.measured_height<j.min_height)
   AND e.measured_width>=? AND e.measured_height>=?))
 OR (j.state='failed' AND j.intent_id=? AND j.intent_revision=? AND a.generation=j.attempt_no
   AND a.submission_state='pending' AND j.error_class IN ('transfer_not_sent','fetch_not_sent')))`,
		minWidth, minHeight, job.TMDBID, job.Season, job.Episode, minWidth, minHeight, job.IntentID, job.IntentRevision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rejected := make(map[string]string)
	for rows.Next() {
		var id, reason string
		if err := rows.Scan(&id, &reason); err != nil {
			return nil, err
		}
		rejected[id] = reason
	}
	return rejected, rows.Err()
}

// A send marker commits before calling the provider. Receipt updates can finish
// after revocation, but an ambiguous outcome cannot become pending again.
func (s *Store) AdvanceDelivery(ctx context.Context, before registry.DeliveryStep, jobVersion int64, to, ref, sha string, now int64) (registry.DeliveryStep, error) {
	var out registry.DeliveryStep
	outcome := to
	retry := outcome == DeliveryNotSent || outcome == HandoffChanged
	check := retry || outcome == registry.SubmissionUnknown && ref == ""
	if retry {
		to = registry.SubmissionPending
	}
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := readDelivery(ctx, tx, before.AttemptID, before.Phase)
		if err != nil {
			return err
		}
		if current != before {
			return ErrVersionConflict
		}
		a, err := getAttempt(ctx, tx, current.AttemptID)
		if err != nil {
			return err
		}
		if !a.IsDelivery() {
			return ErrInvalidTransition
		}
		if outcome == HandoffChanged {
			if current.Phase != registry.DeliveryFetch {
				return ErrInvalidTransition
			}
			if _, err := readDelivery(ctx, tx, a.ID, registry.DeliveryTransfer); !errors.Is(err, ErrNotFound) {
				return errors.Join(ErrInvalidTransition, err)
			}
		}
		send := to == registry.SubmissionSubmitted
		switch {
		case send:
			if err := s.CheckDispatch(); err != nil {
				return err
			}
			if current.State != registry.SubmissionPending || ref != "" || sha != "" {
				return ErrInvalidTransition
			}
			j, err := getJob(ctx, tx, a.JobID)
			if err != nil {
				return err
			}
			if j.Version != jobVersion || j.AttemptNo != a.Generation {
				return ErrVersionConflict
			}
			if current.Phase == registry.DeliveryTransfer && j.State != registry.JobQueued ||
				current.Phase == registry.DeliveryFetch && j.State != registry.JobDownloading {
				return ErrInvalidTransition
			}
			if current.Phase == registry.DeliveryFetch {
				transfer, err := readDelivery(ctx, tx, a.ID, registry.DeliveryTransfer)
				if err != nil && !errors.Is(err, ErrNotFound) {
					return err
				}
				if err == nil && transfer.State != registry.SubmissionConfirmed {
					return ErrInvalidTransition
				}
			}
			grant, err := s.jobGrant(ctx, tx, j, a.Channel())
			if err != nil {
				return err
			}
			if grant.Reason != "" {
				return ErrInvalidTransition
			}
			if err = requireFreeEpisode(ctx, tx, j, j.ID); err != nil {
				return err
			}
		case current.State != registry.SubmissionSubmitted && current.State != registry.SubmissionUnknown:
			return ErrInvalidTransition
		case to == registry.SubmissionPending || to == registry.SubmissionFailed:
			if current.State != registry.SubmissionSubmitted || ref != "" || sha != "" {
				return ErrInvalidTransition
			}
		case to == registry.SubmissionConfirmed || to == registry.SubmissionUnknown:
			if ref == "" && sha == "" && to == registry.SubmissionUnknown {
				ref, sha = current.ReceiptRef, current.ReceiptSHA256
			} else if !deliveryDigest(sha) || ref != sha+".payload" {
				return ErrInvalidTransition
			}
		default:
			return ErrInvalidTransition
		}
		if _, err = tx.ExecContext(ctx, `UPDATE download_delivery SET state=?, version=version+1,
		checks=checks+?,receipt_ref=?,receipt_sha256=?,updated_at=? WHERE attempt_id=? AND phase=?`,
			to, check, ref, sha, now, a.ID, current.Phase); err != nil {
			return err
		}
		if send {
			a.SubmitCount++
			if a.SubmittedAt == nil {
				a.SubmittedAt = &now
			}
		} else if to == registry.SubmissionPending {
			a.SubmitCount--
			if a.SubmitCount == 0 {
				a.SubmittedAt = nil
			}
		}
		out, err = readDelivery(ctx, tx, a.ID, current.Phase)
		if err != nil {
			return err
		}
		// Closed jobs use the current phase's budget and clock. A fetch
		// starts its own budget even if the transfer needed several checks.
		if _, err = tx.ExecContext(ctx, `UPDATE download_attempt SET submission_state=?,submit_count=?,
			submitted_at=?,last_seen_at=?,updated_at=?,external_state=?,rechecks=?
			WHERE id=?`, to, a.SubmitCount, a.SubmittedAt, now, now, current.Phase+"_"+outcome, out.Checks, a.ID); err != nil {
			return err
		}
		_, err = appendEventTx(ctx, tx, "download.delivery."+outcome, map[string]any{"job_id": a.JobID, "attempt_id": a.ID, "phase": current.Phase, "instance": a.DownloaderInstanceID})
		return err
	})
	return out, err
}
