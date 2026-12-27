package store

import (
	"context"
	"database/sql"
	"math"
)

// AppendDownloadPlan skips an unchanged plan until another decision touches
// one of its episodes. Keep the original observation and the event stream
// append-only. The comparison and insert are one SQLite statement.
func (s *Store) AppendDownloadPlan(ctx context.Context, topic string, plan any) error {
	body, err := marshalPayload(plan)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO event (at, topic, payload)
SELECT unixepoch(), ?1, ?2 WHERE ?2 IS NOT (
    SELECT payload FROM event
    WHERE topic GLOB 'download.decision.*' AND topic = ?1 AND CASE WHEN json_valid(payload) THEN EXISTS (
        SELECT 1 FROM json_each(payload, '$.episodes') AS previous
        JOIN json_each(?2, '$.episodes') AS current USING (key)
    ) ELSE 1 END
    ORDER BY id DESC LIMIT 1
)`, topic, body)
	return err
}

// Full search listings expire independently of the append-only event stream.
// A summary remains addressable by the same round ID after the listing expires.
const retainedSearches = 512

func (s *Store) AppendDownloadSearch(ctx context.Context, topic string, summary, details any) error {
	body, err := marshalPayload(details)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		id, err := appendEventTx(ctx, tx, topic, summary)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO download_search_detail(event_id,payload) VALUES (?,?)`, id, body); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM download_search_detail WHERE event_id <= (
			SELECT event_id FROM download_search_detail ORDER BY event_id DESC LIMIT 1 OFFSET ?
		)`, retainedSearches)
		return err
	})
}

// WalkDownloadDecisions reads only the requested season's structured events.
// A bad or oversized payload is a gap, never a reason to read raw logs.
func (s *Store) WalkDownloadDecisions(ctx context.Context, topic string, before int64, visit func(id, at int64, payload, detail []byte) bool) error {
	if before == 0 {
		before = math.MaxInt64
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT e.id, COALESCE(e.at, 0), CASE WHEN length(CAST(e.payload AS BLOB)) <= 1048576 THEN e.payload END,
       CASE WHEN length(CAST(d.payload AS BLOB)) <= 1048576 THEN d.payload END
FROM event e LEFT JOIN download_search_detail d ON d.event_id=e.id
WHERE e.topic GLOB 'download.decision.*' AND e.topic = ? AND e.id < ? ORDER BY e.id DESC`, topic, before)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, at int64
		var payload, detail []byte
		if err := rows.Scan(&id, &at, &payload, &detail); err != nil {
			return err
		}
		if !visit(id, at, payload, detail) {
			break
		}
	}
	return rows.Err()
}

// DownloadJobStatus is a projection. In particular the snapshot, paths,
// remote identifiers, rollback reason and error details never leave SQLite.
type DownloadJobStatus struct {
	ID              int64                   `json:"id"`
	Version         int64                   `json:"-"`
	AttemptID       int64                   `json:"-"` // A search can advance attempt_no without creating an attempt.
	State           string                  `json:"state"`
	Authorization   string                  `json:"authorization"`
	TargetQuality   string                  `json:"target_quality"`
	MinQuality      string                  `json:"min_quality"`
	QualityUpgrade  string                  `json:"quality_upgrade"`
	MinWidth        int                     `json:"min_width,omitempty"`
	MinHeight       int                     `json:"min_height,omitempty"`
	LegacyQuality   bool                    `json:"legacy_quality,omitempty"`
	WaitReason      string                  `json:"wait_reason,omitempty"`
	NextAttemptAt   *int64                  `json:"next_attempt_at,omitempty"`
	ErrorClass      string                  `json:"error_class,omitempty"`
	Attempts        []DownloadAttemptStatus `json:"attempts"`
	Ingests         []DownloadIngestStatus  `json:"ingests"`
	AttemptsOmitted int                     `json:"attempts_omitted,omitempty"`
	IngestsOmitted  int                     `json:"ingests_omitted,omitempty"`
}

type DownloadAttemptStatus struct {
	SelectionState  string `json:"selection_state,omitempty"`
	FileState       string `json:"file_state,omitempty"`
	FileError       string `json:"file_error,omitempty"`
	FileIndex       *int   `json:"file_index,omitempty"`
	MeasuredQuality string `json:"measured_quality,omitempty"`
	MeasuredWidth   int    `json:"measured_width,omitempty"`
	MeasuredHeight  int    `json:"measured_height,omitempty"`
	ID              int64  `json:"id"`
	SubmissionState string `json:"submission_state"`
	FailureClass    string `json:"failure_class,omitempty"`
}

type DownloadIngestStatus struct {
	ScanNotified bool   `json:"scan_notified,omitempty"`
	ScanState    string `json:"scan_state,omitempty"`
	ID           int64  `json:"id"`
	AttemptID    int64  `json:"attempt_id"`
	State        string `json:"state"`
}

func (s *Store) DownloadDecisionContext(ctx context.Context, tmdbID int64, season, episode int) (favorite *bool, registered bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT (SELECT favorited FROM user_state WHERE tmdb_id=?1),
	 EXISTS(SELECT 1 FROM episode WHERE tmdb_id=?1 AND season=?2 AND episode=?3)`, tmdbID, season, episode).Scan(&favorite, &registered)
	return
}

// DownloadDecisionJobs returns active jobs first, then newest history.
func (s *Store) DownloadDecisionJobs(ctx context.Context, tmdbID int64, season, episode int) ([]DownloadJobStatus, int, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, version, COALESCE((SELECT a.id FROM download_attempt a
       WHERE a.job_id = download_job.id AND a.generation = download_job.attempt_no), 0),
       state, authorization, target_quality, COALESCE(wait_reason, ''),
       next_attempt_at, COALESCE(error_class, ''), `+s.jobQualityColumns()+`, count(*) OVER ()
FROM download_job WHERE media_type = 'tv' AND tmdb_id = ? AND season = ? AND episode = ?
ORDER BY state IN ('completed', 'failed', 'canceled'), id DESC LIMIT 10`, tmdbID, season, episode)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	jobs := []DownloadJobStatus{}
	var count int
	for rows.Next() {
		j := DownloadJobStatus{Attempts: []DownloadAttemptStatus{}, Ingests: []DownloadIngestStatus{}}
		var revision string
		if err := rows.Scan(&j.ID, &j.Version, &j.AttemptID, &j.State, &j.Authorization, &j.TargetQuality, &j.WaitReason,
			&j.NextAttemptAt, &j.ErrorClass, &j.MinQuality, &j.QualityUpgrade, &revision,
			&j.MinWidth, &j.MinHeight, &j.LegacyQuality, &count); err != nil {
			return nil, 0, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	for i := range jobs {
		j := &jobs[i]
		if err := s.downloadDecisionAttempts(ctx, j); err != nil {
			return nil, 0, err
		}
		if err := s.downloadDecisionIngests(ctx, j, tmdbID, season, episode); err != nil {
			return nil, 0, err
		}
	}
	return jobs, count - len(jobs), nil
}

func (s *Store) downloadDecisionAttempts(ctx context.Context, j *DownloadJobStatus) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT a.id, a.submission_state, COALESCE(a.failure_class, ''), COALESCE(t.selection_state,''),
 COALESCE(e.state,''), COALESCE(e.error_class,''), e.source_file_index, COALESCE(e.measured_quality,''), `+s.measuredDimensions()+`, count(*) OVER ()
FROM download_attempt a JOIN download_job j ON j.id=a.job_id
LEFT JOIN download_attempt_episode e ON e.attempt_id=a.id AND e.season=j.season AND e.episode=j.episode
LEFT JOIN download_torrent t ON t.downloader_kind=a.downloader_kind AND t.downloader_instance_id=a.downloader_instance_id AND t.infohash=a.external_id
WHERE a.job_id = ? ORDER BY a.generation DESC LIMIT 10`, j.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var count int
	for rows.Next() {
		var a DownloadAttemptStatus
		if err := rows.Scan(&a.ID, &a.SubmissionState, &a.FailureClass, &a.SelectionState, &a.FileState, &a.FileError, &a.FileIndex, &a.MeasuredQuality, &a.MeasuredWidth, &a.MeasuredHeight, &count); err != nil {
			return err
		}
		j.Attempts = append(j.Attempts, a)
	}
	j.AttemptsOmitted = count - len(j.Attempts)
	return rows.Err()
}

func (s *Store) downloadDecisionIngests(ctx context.Context, j *DownloadJobStatus, tmdbID int64, season, episode int) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT i.id, i.attempt_id, i.state, i.scan_notified_at IS NOT NULL,
 CASE WHEN i.state != 'committed' OR f.id IS NULL THEN ''
      WHEN f.scanned = 1 THEN 'confirmed' ELSE 'awaiting_confirmation' END, count(*) OVER ()
FROM library_ingest i JOIN download_attempt a ON a.id = i.attempt_id
LEFT JOIN artifact f ON f.path = i.final_path AND f.task_id = a.job_id
WHERE a.job_id = ? AND i.media_type = 'tv' AND i.tmdb_id = ? AND i.season = ? AND i.episode = ?
ORDER BY i.id DESC LIMIT 10`, j.ID, tmdbID, season, episode)
	if err != nil {
		return err
	}
	defer rows.Close()
	var count int
	for rows.Next() {
		var i DownloadIngestStatus
		if err := rows.Scan(&i.ID, &i.AttemptID, &i.State, &i.ScanNotified, &i.ScanState, &count); err != nil {
			return err
		}
		j.Ingests = append(j.Ingests, i)
	}
	j.IngestsOmitted = count - len(j.Ingests)
	return rows.Err()
}
