package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// transferUpgradeArtifact runs inside transaction B. The existing artifact keeps
// its ID, so only one ledger can own it when the transaction becomes visible.
func transferUpgradeArtifact(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, attempt registry.DownloadAttempt, ingest registry.LibraryIngest, ledger registry.DownloadAttemptEpisode, artifact *registry.Artifact) (int64, error) {
	conflict := fmt.Errorf("upgrade ingest %d: source or authorization changed: %w", ingest.ID, ErrArtifactConflict)
	if job.State != registry.JobIngesting || attempt.Generation != job.AttemptNo ||
		job.MediaType != "tv" || ingest.MediaType != job.MediaType || ingest.TMDBID != job.TMDBID ||
		job.Season == nil || *job.Season != ledger.Season || job.Episode == nil || *job.Episode != ledger.Episode ||
		ingest.RollbackArchivePath == nil || *ingest.RollbackArchivePath == "" || ledger.State != registry.AttemptEpisodePublished {
		return 0, conflict
	}
	var artifactID, oldAttempt int64
	var previous string
	err := tx.QueryRowContext(ctx, `
SELECT a.id, i.attempt_id, e.measured_quality
FROM library_ingest i
JOIN download_attempt d ON d.id = i.attempt_id
JOIN download_job j ON j.id = d.job_id AND j.attempt_no = d.generation AND j.state = 'completed'
JOIN download_attempt_episode e ON e.attempt_id = d.id AND e.season = i.season AND e.episode = i.episode
JOIN artifact a ON a.id = e.artifact_id AND a.task_id = j.id
WHERE i.id = ? AND i.state = 'committed' AND i.committed_version IS NOT NULL
  AND i.media_type = 'tv' AND i.tmdb_id = ? AND i.season = ? AND i.episode = ?
  AND i.media_root_id = ? AND i.final_path <> ? AND (i.staged_dev <> ? OR i.staged_ino <> ?)
  AND j.tmdb_id = i.tmdb_id AND j.season = i.season AND j.episode = i.episode
  AND e.state = 'registered' AND e.library_path = i.final_path AND e.bytes = i.staged_bytes AND e.sha256 = i.staged_sha256
  AND a.tmdb_id = i.tmdb_id AND a.season = i.season AND a.episode = i.episode AND a.kind = 'mp4'
  AND a.path = i.final_path AND a.bytes = i.staged_bytes AND a.format = i.format
  AND NOT EXISTS (SELECT 1 FROM artifact other WHERE other.tmdb_id = i.tmdb_id AND other.season = i.season
                  AND other.episode = i.episode AND other.id <> a.id AND other.kind IS NOT 'strm')
  AND NOT EXISTS (SELECT 1 FROM withdrawal w WHERE w.tmdb_id = i.tmdb_id AND w.restored_at IS NULL
                  AND (w.scope = 'title' OR (w.season = i.season AND w.episode = i.episode)))
  AND NOT EXISTS (SELECT 1 FROM local_save_exclusion x WHERE x.tmdb_id = i.tmdb_id AND x.restored_at IS NULL
                  AND (x.season IS NULL OR (x.season = i.season AND x.episode = i.episode)))
  AND (? = 'manual' OR EXISTS (SELECT 1 FROM local_save_intent s WHERE s.id = ? AND s.revision = ?
       AND s.tmdb_id = i.tmdb_id AND s.state = 'active' AND s.mode = 'on' AND s.canceled_at IS NULL
       AND (s.season IS NULL OR s.season = i.season) AND (s.episode IS NULL OR s.episode = i.episode)))`,
		job.UpgradeFrom, job.TMDBID, job.Season, job.Episode, ingest.MediaRootID, ingest.FinalPath, ingest.StagedDev, ingest.StagedIno,
		job.Authorization, job.IntentID, job.IntentRevision).Scan(&artifactID, &oldAttempt, &previous)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, conflict
	}
	if err != nil {
		return 0, err
	}
	old, oldKnown := rules.QualityRank(previous)
	target, targetKnown := rules.QualityRank(job.TargetQuality)
	measured, known := rules.QualityRank(ledger.MeasuredQuality)
	if !oldKnown || !targetKnown || !known || old >= target || measured < target {
		return 0, conflict
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE artifact SET path = ?, written_at = ?, scanned = ?, verified_at = ?, task_id = ?, format = ?, bytes = ?
WHERE id = ?`, artifact.Path, artifact.WrittenAt, artifact.Scanned, artifact.VerifiedAt,
		artifact.TaskID, artifact.Format, artifact.Bytes, artifactID); err != nil {
		if isConstraintViolation(err) {
			return 0, conflict
		}
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `
UPDATE download_attempt_episode SET state = ?, artifact_id = NULL, updated_at = ?
WHERE attempt_id = ? AND season = ? AND episode = ?`,
		registry.AttemptEpisodeRetired, artifact.WrittenAt, oldAttempt, job.Season, job.Episode)
	return artifactID, err
}
