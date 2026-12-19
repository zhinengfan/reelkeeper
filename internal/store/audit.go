package store

import (
	"context"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// ArtifactAudit is one artifact row whose registry neighbours disagree.
type ArtifactAudit struct {
	TitleName string
	Artifact  registry.Artifact
	// TitleState is the lifecycle state of the artifact's title ("" = no row).
	TitleState string
	// MediaType is title.media_type ("" = no title row). A movie artifact has no
	// (season, episode) by design, so the audit needs it to avoid reporting every
	// movie in the library as inconsistent.
	MediaType string
	// EpisodeState is episode.state for the same coordinate (nil = absent or unknown state).
	EpisodeState *string
	// Reason is the short machine-readable classification:
	//   title_missing      artifact.tmdb_id has no title row
	//   episode_missing    no episode row for (tmdb_id, season, episode)
	//   episode_not_materialized  episode.state is not "materialized"
	//   no_coordinates     a tv artifact has no (season, episode) to compare with
	Reason string
}

// EpisodeAudit is one episode row that claims progress without an artifact.
//
// Withdrawn coordinates are deliberately absent: the marker explains
// the missing file, and reporting it as "materialized but no artifact" would
// make an intentional withdrawal look like the 2026-10-28 inconsistency. The
// caller that wants to show them reads store.ListWithdrawals instead.
type EpisodeAudit struct {
	TitleName string
	TMDBID    int64
	Season    int
	Episode   int
	State     string
	// Reason: "artifact_missing" (state claims a file, no artifact row) or
	// "title_missing" (episode exists for an unknown title).
	Reason string
}

// AuditArtifacts returns every artifact row that disagrees with episode/title.
//
// Movies may omit episode coordinates. A positive limit caps findings.
func (s *Store) AuditArtifacts(ctx context.Context, limit int) ([]ArtifactAudit, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT a.id, a.tmdb_id, a.season, a.episode, a.path, a.kind, a.written_at, a.scanned, a.verified_at,
       COALESCE(t.state, ''), COALESCE(t.media_type, ''), e.state, COALESCE(NULLIF(trim(t.name_zh), ''), trim(t.name_en), ''),
       CASE
         WHEN t.tmdb_id IS NULL THEN 'title_missing'
         WHEN t.media_type = 'movie' AND (a.season IS NULL OR a.episode IS NULL) THEN NULL
         WHEN a.season IS NULL OR a.episode IS NULL THEN 'no_coordinates'
         WHEN e.tmdb_id IS NULL THEN 'episode_missing'
         WHEN e.state IS NOT ? THEN 'episode_not_materialized'
       END AS reason
FROM artifact a
LEFT JOIN title t ON t.tmdb_id = a.tmdb_id
LEFT JOIN episode e ON e.tmdb_id = a.tmdb_id AND e.season = a.season AND e.episode = a.episode
WHERE reason IS NOT NULL
ORDER BY a.id
LIMIT ?`, EpisodeStateMaterialized, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("audit artifacts: %w", err)
	}
	defer rows.Close()

	var out []ArtifactAudit
	for rows.Next() {
		var audit ArtifactAudit
		a := &audit.Artifact
		if err := rows.Scan(&a.ID, &a.TMDBID, &a.Season, &a.Episode, &a.Path, &a.Kind,
			&a.WrittenAt, &a.Scanned, &a.VerifiedAt, &audit.TitleState, &audit.MediaType,
			&audit.EpisodeState, &audit.TitleName, &audit.Reason); err != nil {
			return nil, fmt.Errorf("audit artifacts: scan row: %w", err)
		}
		out = append(out, audit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit artifacts: %w", err)
	}
	return out, nil
}

// AuditEpisodes returns every episode row that claims a file but has no artifact
// row, plus episodes whose title does not exist.
//
// Only `materialized` claims that a file exists. `sourced` (source chosen, not
// materialized), `missing` (a probe result, see internal/store/episode.go) and
// `unverified` (refused before writing) legitimately have no artifact, so
// the audit excludes them.
func (s *Store) AuditEpisodes(ctx context.Context, limit int) ([]EpisodeAudit, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT e.tmdb_id, e.season, e.episode, e.state, t.tmdb_id, COALESCE(NULLIF(trim(t.name_zh), ''), trim(t.name_en), '')
FROM episode e
LEFT JOIN artifact a ON a.tmdb_id = e.tmdb_id AND a.season = e.season AND a.episode = e.episode
LEFT JOIN title t ON t.tmdb_id = e.tmdb_id
WHERE ((e.state = ? AND a.id IS NULL) OR t.tmdb_id IS NULL)
  AND NOT EXISTS (
    SELECT 1 FROM withdrawal w
    WHERE w.tmdb_id = e.tmdb_id
      AND w.restored_at IS NULL
      AND (w.scope = 'title'
        OR (w.scope = 'episode' AND w.season = e.season AND w.episode = e.episode)))
ORDER BY e.tmdb_id, e.season, e.episode
LIMIT ?`,
		EpisodeStateMaterialized,
		normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("audit episodes: %w", err)
	}
	defer rows.Close()

	var out []EpisodeAudit
	for rows.Next() {
		var (
			audit   EpisodeAudit
			state   *string
			titleID *int64
		)
		if err := rows.Scan(&audit.TMDBID, &audit.Season, &audit.Episode, &state, &titleID, &audit.TitleName); err != nil {
			return nil, fmt.Errorf("audit episodes: scan row: %w", err)
		}
		if state != nil {
			audit.State = *state
		}
		if titleID == nil {
			audit.Reason = "title_missing"
		} else {
			audit.Reason = "artifact_missing"
		}
		out = append(out, audit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit episodes: %w", err)
	}
	return out, nil
}
