package store

import (
	"context"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// A closed job can still reserve an episode under requireFreeEpisode.
func (s *Store) UnsettledEpisodes(ctx context.Context) (map[registry.EpisodeKey]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT j.tmdb_id, j.season, j.episode
FROM download_attempt a JOIN download_job j ON j.id=a.job_id
WHERE j.media_type='tv' AND j.state IN ('completed','failed','canceled') AND (`+unsettledAttempt+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := make(map[registry.EpisodeKey]bool)
	for rows.Next() {
		k := registry.EpisodeKey{MediaType: "tv"}
		if err := rows.Scan(&k.TMDBID, &k.Season, &k.Episode); err != nil {
			return nil, err
		}
		held[k] = true
	}
	return held, rows.Err()
}

// MeanEpisodeBytes uses measured, registered videos in this season. A missing
// sample is zero. A pack size or a configured size limit is not a file size.
func (s *Store) MeanEpisodeBytes(ctx context.Context, id int64, season, minWidth, minHeight int) (int64, error) {
	var size int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(CAST(AVG(a.bytes) AS INTEGER),0)
FROM artifact a JOIN download_attempt_episode e ON e.artifact_id=a.id
JOIN download_attempt d ON d.id=e.attempt_id AND d.job_id=a.task_id
JOIN library_ingest i ON i.attempt_id=d.id AND i.tmdb_id=a.tmdb_id AND i.season=a.season AND i.episode=a.episode
WHERE a.tmdb_id=? AND a.season=? AND a.kind='mp4' AND a.verified_at>0 AND a.bytes>0
AND e.season=a.season AND e.episode=a.episode AND e.state='registered'
AND e.library_path=a.path AND e.bytes=a.bytes AND e.measured_width>=? AND e.measured_height>=?
AND i.state='committed' AND i.final_path=a.path AND i.staged_bytes=a.bytes AND i.staged_sha256=e.sha256`,
		id, season, max(1, minWidth), max(1, minHeight)).Scan(&size)
	return size, err
}
