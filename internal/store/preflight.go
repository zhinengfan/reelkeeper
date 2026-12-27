package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

type Preflight struct {
	Version           int               `json:"schema"`
	Target            int               `json:"target_schema"`
	Jobs              int               `json:"jobs"`
	Titles            int               `json:"titles"`
	Artifacts         int               `json:"artifacts"`
	Attempts          int               `json:"attempts"`
	Bindings          int               `json:"file_bindings"`
	Unbound           int               `json:"unbound_jobs"`
	Unidentified      int               `json:"missing_instance_ids"`
	PendingSelections int               `json:"pending_selections"`
	PendingDeliveries int               `json:"pending_deliveries"`
	OpenIngests       int               `json:"open_ingests"`
	Unknown           int               `json:"unconfirmed_submissions"`
	OutsideRoot       int               `json:"artifacts_outside_root"`
	SharedHashes      int               `json:"cross_instance_hashes"`
	Conflicts         []EpisodeConflict `json:"conflicting_episodes"`
	Instances         []InstanceUse     `json:"instances"`
	ExternalWork      []ExternalWork    `json:"external_work,omitempty"`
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

type ExternalWork struct {
	JobID       int64  `json:"job_id"`
	AttemptID   int64  `json:"attempt_id"`
	TMDBID      int64  `json:"tmdb_id"`
	Season      int    `json:"season,omitempty"`
	Episode     int    `json:"episode,omitempty"`
	Kind        string `json:"kind"`
	Instance    string `json:"instance"`
	SubmittedAt int64  `json:"submitted_at,omitempty"`
	State       string `json:"submission_state"`
}

func safeInstance(id string) string {
	if !config.ValidServiceID(id) {
		return ""
	}
	return id
}

func InspectUpgrade(ctx context.Context, path, mediaRoot string) (Preflight, error) {
	path, err := registryFile(path)
	if err != nil {
		return Preflight{Target: registrySchemaVersion}, err
	}
	db := sql.OpenDB(readOnlyRegistry{path: path})
	defer db.Close()
	return inspectUpgrade(ctx, db, mediaRoot)
}

func inspectUpgrade(ctx context.Context, db *sql.DB, mediaRoot string) (Preflight, error) {
	out := Preflight{Target: registrySchemaVersion}
	if mediaRoot != "" && !filepath.IsAbs(mediaRoot) {
		return out, fmt.Errorf("media root must be absolute")
	}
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
	openAction := unsettledAttempt
	if out.Version >= 4 {
		unbound += " AND j.route=''"
		openAction += " OR EXISTS(SELECT 1 FROM download_delivery d WHERE d.attempt_id=a.id AND d.state IN ('submitted','unknown'))"
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM download_delivery WHERE state IN ('submitted','unknown')").Scan(&out.PendingDeliveries); err != nil {
			return out, err
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM title), (SELECT count(*) FROM download_job),
 (SELECT count(*) FROM artifact), (SELECT count(*) FROM download_attempt),
 (SELECT count(*) FROM download_attempt_episode),
 (SELECT count(*) FROM download_job j WHERE state NOT IN ('completed','failed','canceled') AND `+unbound+`),
 (SELECT count(*) FROM download_attempt WHERE failure_class='selection_pending'),
 (SELECT count(*) FROM library_ingest WHERE state IN ('prepared','published','rolling_back')),
 (SELECT count(*) FROM download_attempt WHERE submission_state IN ('submitted','unknown') OR failure_class='action_open'),
 (SELECT count(*) FROM (SELECT lower(infohash) FROM (
 SELECT t.infohash,t.downloader_instance_id FROM download_torrent t WHERE t.downloader_kind='bt'
 AND (t.ownership='external' OR NOT EXISTS (SELECT 1 FROM download_attempt a
 WHERE a.downloader_kind='bt' AND a.downloader_instance_id=t.downloader_instance_id AND a.external_id=t.infohash
 AND a.failure_class IN ('operator_ended','operator_not_sent')))
 UNION ALL SELECT a.external_id,a.downloader_instance_id FROM download_attempt a LEFT JOIN download_job j ON j.id=a.job_id
 WHERE a.downloader_kind='bt' AND a.external_id!='' AND (j.id IS NULL OR `+holdsTorrent+`))
 GROUP BY lower(infohash) HAVING count(DISTINCT downloader_instance_id)>1))`).Scan(
		&out.Titles, &out.Jobs, &out.Artifacts, &out.Attempts, &out.Bindings,
		&out.Unbound, &out.PendingSelections, &out.OpenIngests, &out.Unknown, &out.SharedHashes); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT tmdb_id,season,episode,count(*) FROM download_job j
 WHERE media_type='tv' AND (state NOT IN ('completed','failed','canceled') OR EXISTS (
 SELECT 1 FROM download_attempt a WHERE a.job_id=j.id AND (`+openAction+`)))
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
		item.Kind, item.Instance = safeInstance(item.Kind), safeInstance(item.Instance)
		if item.Instance == "" || item.Kind == "" {
			out.Unidentified += item.Attempts
		}
		out.Instances = append(out.Instances, item)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT j.id,a.id,j.tmdb_id,coalesce(j.season,0),coalesce(j.episode,0),
 a.downloader_kind,a.downloader_instance_id,coalesce(a.submitted_at,0),a.submission_state
 FROM download_attempt a JOIN download_job j ON j.id=a.job_id
 WHERE (j.state NOT IN ('completed','failed','canceled') AND a.generation=j.attempt_no) OR `+openAction+` ORDER BY a.id`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var item ExternalWork
		if err := rows.Scan(&item.JobID, &item.AttemptID, &item.TMDBID, &item.Season, &item.Episode, &item.Kind, &item.Instance, &item.SubmittedAt, &item.State); err != nil {
			return out, err
		}
		item.Kind, item.Instance = safeInstance(item.Kind), safeInstance(item.Instance)
		out.ExternalWork = append(out.ExternalWork, item)
	}
	if err := rows.Err(); err != nil || mediaRoot == "" {
		return out, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT path FROM artifact WHERE path IS NOT NULL AND kind IN ('strm','mp4')
 UNION ALL SELECT final_path FROM library_ingest WHERE state IN ('prepared','published','rolling_back')`)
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
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			out.OutsideRoot++
		}
	}
	return out, rows.Err()
}
