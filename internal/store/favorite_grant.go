package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// NeedsFavoriteSync selects either one retry or active jobs in a download round.
// This is only a hint to refresh the login. Each operation still checks its grant.
func (s *Store) NeedsFavoriteSync(ctx context.Context, retryID int64) (bool, error) {
	var needed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM download_job j
 JOIN local_save_intent i ON i.id=j.intent_id AND i.revision=j.intent_revision
 JOIN favorite_sync f ON f.generation=i.favorite_generation AND f.closed_at IS NULL
 WHERE i.mode='follow_favorite' AND i.state='active'
 AND ((?1=0 AND `+activeJob+` AND COALESCE(j.wait_reason,'') NOT IN (?2,?3,?4))
   OR (j.id=?1 AND (j.state='failed' OR j.wait_reason IN (?3,?4)) AND NOT `+unresolvedJob+`)))`,
		retryID, registry.PausedByAgent, registry.SubmissionReview, registry.VerificationReview).Scan(&needed)
	return needed, err
}

// DecideEpisodeSave selects the most specific manual decision, then an
// enrolled favorite. A denied decision has a stable Reason.
func (s *Store) DecideEpisodeSave(ctx context.Context, key registry.EpisodeKey) (registry.SaveDecision, error) {
	var decision registry.SaveDecision
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		decision, err = s.episodeGrant(ctx, tx, key, false)
		return err
	})
	return decision, err
}

// CheckJobSaveGrant re-reads the bound job and its current authority. Use it
// before submission and publication, never to gate inspection of a receipt.
func (s *Store) CheckJobSaveGrant(ctx context.Context, expected registry.DownloadJob, kind string) (registry.SaveDecision, error) {
	return s.checkExpectedGrant(ctx, expected, func(tx *sql.Tx, job registry.DownloadJob) (registry.SaveDecision, error) {
		return s.jobGrant(ctx, tx, job, kind)
	})
}

func (s *Store) CheckJobRetry(ctx context.Context, expected registry.DownloadJob) (registry.SaveDecision, error) {
	return s.checkExpectedGrant(ctx, expected, func(tx *sql.Tx, job registry.DownloadJob) (registry.SaveDecision, error) {
		if !job.Paused() && job.State != registry.JobFailed {
			return registry.SaveDecision{}, ErrInvalidTransition
		}
		if err := requireFreeEpisode(ctx, tx, job, job.ID); err != nil {
			return registry.SaveDecision{}, err
		}
		return s.retryGrant(ctx, tx, job)
	})
}

func (s *Store) checkExpectedGrant(ctx context.Context, expected registry.DownloadJob, check func(*sql.Tx, registry.DownloadJob) (registry.SaveDecision, error)) (registry.SaveDecision, error) {
	var decision registry.SaveDecision
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		job, err := getJob(ctx, tx, expected.ID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(job, expected) {
			return ErrVersionConflict
		}
		decision, err = check(tx, job)
		return err
	})
	return decision, err
}

func (s *Store) episodeGrant(ctx context.Context, tx *sql.Tx, key registry.EpisodeKey, once bool) (registry.SaveDecision, error) {
	var d registry.SaveDecision
	if key.MediaType != "tv" || key.TMDBID <= 0 || key.Season <= 0 || key.Episode <= 0 {
		d.Reason = "invalid_episode"
		return d, nil
	}
	err := tx.QueryRowContext(ctx, `SELECT CASE
  WHEN EXISTS (SELECT 1 FROM withdrawal WHERE tmdb_id=?1 AND restored_at IS NULL
    AND (scope='title' OR (season=?2 AND episode=?3))) THEN 'withdrawn'
  WHEN EXISTS (SELECT 1 FROM local_save_exclusion WHERE tmdb_id=?1 AND restored_at IS NULL
    AND (season IS NULL OR (season=?2 AND episode=?3))) THEN 'excluded'
  WHEN NOT EXISTS (SELECT 1 FROM title WHERE tmdb_id=?1 AND media_type='tv') THEN 'title_unregistered'
  WHEN NOT EXISTS (SELECT 1 FROM episode WHERE tmdb_id=?1 AND season=?2 AND episode=?3) THEN 'episode_unregistered'
  ELSE '' END`, key.TMDBID, key.Season, key.Episode).Scan(&d.Reason)
	if err != nil || d.Reason != "" {
		return d, err
	}
	if once {
		d.Authorization = registry.JobAuthorizationManual
		return d, nil
	}
	intents, err := listTitleSaveIntents(ctx, tx, key.TMDBID)
	if err != nil {
		return d, err
	}
	intent, ok := registry.ResolveSaveIntent(intents, key.MediaType, key.TMDBID, key.Season, key.Episode)
	if !ok {
		d.Reason = "intent_missing"
		for _, i := range intents {
			if i.Mode == registry.SaveModeFollowFavorite && i.FavoriteGeneration != nil {
				d.Reason = "favorite_season_not_allowed"
				break
			}
		}
		return d, nil
	}
	d.Intent = intent
	switch {
	case intent.State == registry.SaveIntentPaused:
		d.Reason = "intent_paused"
	case !registry.SaveIntentProtecting(&intent):
		d.Reason = "intent_off"
	case intent.Mode == registry.SaveModeFollowFavorite:
		state, err := currentFavorite(ctx, tx)
		if err != nil {
			return d, err
		}
		if *intent.FavoriteGeneration != state.Generation || s.favorites.trustedSince(state) == 0 {
			d.Reason = FavoriteSyncRequired
			if state.Reason != "" {
				d.Reason = state.Reason
			}
			return d, nil
		}
		var member bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM favorite_member
WHERE generation=? AND matched_id=? AND media_type='tv' AND disposition='authorized' AND reason='')`, state.Generation, key.TMDBID).Scan(&member); err != nil {
			return d, err
		}
		if !member {
			d.Reason = "favorite_unmatched"
			return d, nil
		}
		d.Favorite = &state.Policy
	}
	if d.Reason == "" {
		d.Authorization = registry.JobAuthorizationIntent
	}
	return d, nil
}

// CommitDownloadIngest keeps the artifact ID on repair and upgrade. A new
// manual job therefore preserves any existing retention on the old file.
func retainFavoriteArtifact(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, artifactID int64) error {
	if job.Authorization != registry.JobAuthorizationIntent || job.IntentID == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO artifact_retention(artifact_id, intent_id)
SELECT ?, id FROM local_save_intent WHERE id=? AND mode='follow_favorite' AND favorite_generation IS NOT NULL
ON CONFLICT(artifact_id) DO UPDATE SET intent_id=excluded.intent_id`, artifactID, job.IntentID)
	return err
}

func (s *Store) FavoriteRetention(ctx context.Context, artifactID int64) (registry.ArtifactRetention, error) {
	var r registry.ArtifactRetention
	err := s.db.QueryRowContext(ctx, `SELECT artifact_id,intent_id FROM artifact_retention WHERE artifact_id=?`, artifactID).Scan(&r.ArtifactID, &r.IntentID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return r, err
}

// ReleaseFavoriteRetention requires the task ID as well as the artifact ID:
// an upgrade can replace the bytes without changing the artifact ID.
func (s *Store) ReleaseFavoriteRetention(ctx context.Context, artifactID, expectedTaskID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM artifact_retention WHERE artifact_id=?
AND EXISTS(SELECT 1 FROM artifact WHERE id=artifact_id AND task_id=?)`, artifactID, expectedTaskID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrVersionConflict
	}
	return err
}

// SaveProtected checks a single coordinate, or the whole title for (0, 0).
// Destructive operations repeat this check under the writer reservation.
func (s *Store) SaveProtected(ctx context.Context, tmdbID int64, season, episode int) (bool, error) {
	return saveProtected(ctx, s.db, tmdbID, season, episode)
}

func saveProtected(ctx context.Context, q queryer, id int64, season, episode int) (bool, error) {
	intents, err := listTitleSaveIntents(ctx, q, id)
	if err != nil {
		return false, err
	}
	whole := season == 0 && episode == 0
	if whole && registry.SaveIntentsCoverTitle(intents, id) || registry.SaveIntentsCover(intents, id, season, episode) {
		return true, nil
	}
	current, err := hasFavoriteSchema(ctx, q)
	if err != nil || !current {
		return false, err
	}
	var protected bool
	err = q.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM library_ingest
 WHERE tmdb_id=?1 AND (?4 OR season IS NULL OR (season=?2 AND episode=?3))
 AND state IN ('prepared','published','rolling_back'))
OR EXISTS(SELECT 1 FROM download_job j JOIN download_attempt d ON d.job_id=j.id
 WHERE j.tmdb_id=?1 AND (?4 OR j.season IS NULL OR (j.season=?2 AND j.episode=?3))
 AND d.submission_state IN ('submitted','unknown'))
OR EXISTS(SELECT 1 FROM artifact a WHERE a.tmdb_id=?1
 AND (?4 OR a.season IS NULL OR a.episode IS NULL OR (a.season=?2 AND a.episode=?3))
 AND (EXISTS(SELECT 1 FROM artifact_retention r WHERE r.artifact_id=a.id)
 OR (a.task_id IS NOT NULL AND NOT EXISTS(
   SELECT 1 FROM download_job j JOIN download_attempt d ON d.job_id=j.id
   JOIN download_attempt_episode e ON e.attempt_id=d.id AND e.artifact_id=a.id
   WHERE j.id=a.task_id AND j.tmdb_id=a.tmdb_id AND e.state='registered'
     AND e.season=a.season AND e.episode=a.episode AND e.library_path=a.path))))`, id, season, episode, whole).Scan(&protected)
	return protected, err
}

func (s *Store) jobGrant(ctx context.Context, tx *sql.Tx, job registry.DownloadJob, kind string) (registry.SaveDecision, error) {
	if job.State.ClosesCoordinate() {
		return registry.SaveDecision{Reason: "invalid_grant"}, nil
	}
	decision, err := s.boundGrant(ctx, tx, job)
	if err == nil && decision.Reason == "" && !decision.AllowsKind(kind) {
		decision.Reason = "channel_not_allowed"
	}
	return decision, err
}

func (s *Store) retryGrant(ctx context.Context, tx *sql.Tx, job registry.DownloadJob) (registry.SaveDecision, error) {
	decision, err := s.boundGrant(ctx, tx, job)
	if err == nil && decision.Reason != "" {
		err = fmt.Errorf("%w: %s", ErrRetryDenied, decision.Reason)
	}
	return decision, err
}

func (s *Store) boundGrant(ctx context.Context, tx *sql.Tx, job registry.DownloadJob) (registry.SaveDecision, error) {
	if !job.ValidGrant() || job.Season == nil || job.Episode == nil {
		return registry.SaveDecision{Reason: "invalid_grant"}, nil
	}
	key := registry.EpisodeKey{MediaType: job.MediaType, TMDBID: job.TMDBID, Season: *job.Season, Episode: *job.Episode}
	decision, err := s.episodeGrant(ctx, tx, key, job.Authorization == registry.JobAuthorizationManual)
	if err != nil || decision.Reason != "" {
		return decision, err
	}
	if job.Authorization == registry.JobAuthorizationIntent && (*job.IntentID != decision.Intent.ID || *job.IntentRevision != decision.Intent.Revision) {
		decision.Reason = "intent_stale"
	}
	return decision, nil
}
