package store

import (
	"context"
	"database/sql"
)

// RetainedFile exposes only the identifiers needed to confirm a release.
type RetainedFile struct {
	ArtifactID            int64  `json:"artifact_id"`
	TMDBID                int64  `json:"tmdb_id"`
	MediaType             string `json:"media_type"`
	Season                int    `json:"season"`
	Episode               int    `json:"episode"`
	JobID                 int64  `json:"job_id"`
	Verified              bool   `json:"verified"`
	ProtectedAfterRelease bool   `json:"protected_after_release"`
}

const verifiedRetention = `a.task_id > 0 AND a.kind='mp4' AND i.tmdb_id=a.tmdb_id
AND i.mode='follow_favorite' AND i.favorite_generation IS NOT NULL AND ` + registeredArtifact

// PreviewFavoriteRelease evaluates the same episode protections as cleanup
// in one snapshot, ignoring just the file's own retention.
func (s *Store) PreviewFavoriteRelease(ctx context.Context, tmdbID, artifactID int64) ([]RetainedFile, error) {
	files := []RetainedFile{}
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT a.id, a.tmdb_id, i.media_type, a.season, a.episode,
 COALESCE(a.task_id,0), COALESCE((`+verifiedRetention+`),0)
FROM artifact_retention r JOIN artifact a ON a.id=r.artifact_id
JOIN local_save_intent i ON i.id=r.intent_id
WHERE (?1=0 OR a.tmdb_id=?1) AND (?2=0 OR a.id=?2)
ORDER BY a.tmdb_id, a.season, a.episode, a.id`, tmdbID, artifactID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f RetainedFile
			if err := rows.Scan(&f.ArtifactID, &f.TMDBID, &f.MediaType, &f.Season, &f.Episode, &f.JobID, &f.Verified); err != nil {
				return err
			}
			files = append(files, f)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for n := range files {
			f := &files[n]
			if !f.Verified {
				f.ProtectedAfterRelease = true
				continue
			}
			f.ProtectedAfterRelease, err = saveProtectedExcept(ctx, tx, f.TMDBID, f.Season, f.Episode, &f.ArtifactID)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return files, err
}

// An upgrade can replace the bytes without changing the artifact ID.
// Check the current registration and job in the same statement as the release.
func (s *Store) ReleaseFavoriteRetention(ctx context.Context, artifactID, expectedTaskID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM artifact_retention WHERE artifact_id=?
AND EXISTS(SELECT 1 FROM artifact a JOIN local_save_intent i ON i.id=artifact_retention.intent_id
 WHERE a.id=artifact_retention.artifact_id AND a.task_id=? AND `+verifiedRetention+`)`, artifactID, expectedTaskID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrVersionConflict
	}
	return err
}
