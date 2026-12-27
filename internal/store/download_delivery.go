package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"time"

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

func (b DeliveryBinding) insert(ctx context.Context, tx *sql.Tx, a registry.DownloadAttempt, at int64) error {
	if b.Transfer {
		state := registry.SubmissionPending
		var ref, sha string
		// A retry gets its own fetch. Recheck the original target before
		// fetching a file version already transferred to the same account.
		err := tx.QueryRowContext(ctx, `SELECT d.receipt_ref,d.receipt_sha256
 FROM download_attempt p JOIN download_delivery d ON d.attempt_id=p.id
 WHERE p.downloader_kind=? AND p.downloader_instance_id=? AND p.category=? AND p.external_id=?
 AND d.phase='transfer' AND d.state='confirmed'
 ORDER BY p.id DESC LIMIT 1`, a.DownloaderKind, a.DownloaderInstanceID, a.Category, a.ExternalID).Scan(&ref, &sha)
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
	rows, err := s.db.QueryContext(ctx, `SELECT a.external_id,
 CASE WHEN e.state='rejected' THEN 'delivery_policy' ELSE j.error_class END
 FROM download_job j JOIN download_attempt a ON a.job_id=j.id
 JOIN download_attempt_episode e ON e.attempt_id=a.id
 WHERE j.tmdb_id=? AND e.season=? AND e.episode=? AND a.downloader_kind='pan'
 AND ((e.state='rejected' AND NOT (
   e.error_class='verification' AND e.measured_width>0 AND e.measured_height>0
   AND (e.measured_width<j.min_width OR e.measured_height<j.min_height)
   AND e.measured_width>=? AND e.measured_height>=?))
 OR (j.state='failed' AND j.intent_id=? AND j.intent_revision=? AND a.generation=j.attempt_no
   AND a.submission_state='pending' AND j.error_class IN ('transfer_not_sent','fetch_not_sent')))`,
		job.TMDBID, job.Season, job.Episode, minWidth, minHeight, job.IntentID, job.IntentRevision)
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
func (s *Store) AdvanceDelivery(ctx context.Context, before registry.DeliveryStep, jobVersion int64, to, ref, sha string) (registry.DeliveryStep, error) {
	var out registry.DeliveryStep
	outcome := to
	check := outcome == DeliveryNotSent || outcome == registry.SubmissionUnknown && ref == ""
	if outcome == DeliveryNotSent {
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
		now := time.Now().Unix()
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
		if _, err = tx.ExecContext(ctx, `UPDATE download_attempt SET submission_state=?,submit_count=?,
			submitted_at=?,last_seen_at=?,updated_at=?,external_state=?
			WHERE id=?`, to, a.SubmitCount, a.SubmittedAt, now, now, current.Phase+"_"+outcome, a.ID); err != nil {
			return err
		}
		out, err = readDelivery(ctx, tx, a.ID, current.Phase)
		if err != nil {
			return err
		}
		_, err = appendEventTx(ctx, tx, "download.delivery."+outcome, map[string]any{"job_id": a.JobID, "attempt_id": a.ID, "phase": current.Phase, "instance": a.DownloaderInstanceID})
		return err
	})
	return out, err
}
