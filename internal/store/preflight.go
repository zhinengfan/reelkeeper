package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
)

type Preflight struct {
	Version           int               `json:"schema"`
	Target            int               `json:"target_schema"`
	Jobs              int               `json:"jobs"`
	Titles            int               `json:"titles"`
	Unbound           int               `json:"unbound_jobs"`
	PendingSelections int               `json:"pending_selections"`
	OpenIngests       int               `json:"open_ingests"`
	Unknown           int               `json:"unconfirmed_submissions"`
	OutsideRoot       int               `json:"artifacts_outside_root"`
	SharedHashes      int               `json:"cross_instance_hashes"`
	Conflicts         []EpisodeConflict `json:"conflicting_episodes"`
	Instances         []InstanceUse     `json:"instances"`
}

type EpisodeConflict struct {
	TMDBID  int64 `json:"tmdb_id"`
	Season  int   `json:"season"`
	Episode int   `json:"episode"`
	Jobs    int   `json:"jobs"`
}

type InstanceUse struct {
	Kind     string `json:"kind"`
	Instance string `json:"id"`
	Attempts int    `json:"attempts"`
}

func InspectUpgrade(ctx context.Context, path, mediaRoot string) (Preflight, error) {
	out := Preflight{Target: registrySchemaVersion}
	path, err := registryFile(path)
	if err != nil {
		return out, err
	}
	if mediaRoot != "" && !filepath.IsAbs(mediaRoot) {
		return out, fmt.Errorf("media root must be absolute")
	}
	db := sql.OpenDB(readOnlyRegistry{path: path})
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&out.Version); err != nil {
		return out, err
	}
	if out.Version < 1 || out.Version > registrySchemaVersion {
		return out, ErrSchemaIncompatible
	}
	unbound := "NOT EXISTS(SELECT 1 FROM download_attempt a WHERE a.job_id=j.id)"
	if out.Version >= 4 {
		unbound += " AND j.route=''"
	}
	if err := tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM title), (SELECT count(*) FROM download_job),
 (SELECT count(*) FROM download_job j WHERE state NOT IN ('completed','failed','canceled') AND `+unbound+`),
 (SELECT count(*) FROM download_attempt WHERE failure_class='selection_pending'),
 (SELECT count(*) FROM library_ingest WHERE state IN ('prepared','published','rolling_back')),
 (SELECT count(*) FROM download_attempt WHERE submission_state IN ('submitted','unknown')),
 (SELECT count(*) FROM (SELECT infohash FROM download_torrent WHERE downloader_kind='bt'
 GROUP BY infohash HAVING count(DISTINCT downloader_instance_id)>1))`).Scan(
		&out.Titles, &out.Jobs, &out.Unbound, &out.PendingSelections, &out.OpenIngests, &out.Unknown, &out.SharedHashes); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT tmdb_id,season,episode,count(*) FROM download_job j
 WHERE media_type='tv' AND (state NOT IN ('completed','failed','canceled') OR EXISTS (
 SELECT 1 FROM download_attempt a WHERE a.job_id=j.id AND (`+unsettledAttempt+`)))
 GROUP BY tmdb_id,season,episode HAVING count(*)>1 ORDER BY tmdb_id,season,episode`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var conflict EpisodeConflict
		if err := rows.Scan(&conflict.TMDBID, &conflict.Season, &conflict.Episode, &conflict.Jobs); err != nil {
			return out, err
		}
		out.Conflicts = append(out.Conflicts, conflict)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT downloader_kind,downloader_instance_id,count(*) FROM download_attempt
 GROUP BY downloader_kind,downloader_instance_id ORDER BY downloader_kind,downloader_instance_id`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var item InstanceUse
		if err := rows.Scan(&item.Kind, &item.Instance, &item.Attempts); err != nil {
			return out, err
		}
		out.Instances = append(out.Instances, item)
	}
	if err := rows.Err(); err != nil || mediaRoot == "" {
		return out, err
	}
	rows, err = tx.QueryContext(ctx, "SELECT path FROM artifact WHERE path IS NOT NULL AND kind IN ('strm','mp4')")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return out, err
		}
		rel, err := filepath.Rel(mediaRoot, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			out.OutsideRoot++
		}
	}
	return out, rows.Err()
}
