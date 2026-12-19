package store

// Episode rows — the "what should this show have?" list the per-episode source and artifact rows are
// checked against; the source step fills it from TMDB before looking for a single locator. The table
// existed since the first migration and was never written (39 titles, 39 strm files with episode = 1,
// zero rows). The state vocabulary is deliberately separate from registry.State: one column must not
// mix two state machines. Graph: discovered → sourced → (unverified) → materialized; `missing` = no
// site carried it this round, `unverified` = source row failed write-time verification (L0/L1, no file
// written); strings are lower-case so a glance shows which machine a value belongs to. Forward-only
// except one explicit correction: ResetEpisodeMaterialized moves materialized → missing when
// reconciliation proved the file gone and no artifact row remains — a fact correction, not progress;
// no other path may walk the graph backwards.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Episode-level states. EpisodeStateMissing is a probe result, not a failure:
// the show keeps going, that one episode is simply not playable yet.
const (
	EpisodeStateDiscovered = "discovered"
	EpisodeStateSourced    = "sourced"
	// EpisodeStateUnverified is a source that was proven bad at
	// write time: the site is gone, the serve_url was not player-reachable, or
	// the episode playlist did not parse as HLS. No file was written, so this
	// sits between sourced and materialized in the forward-only order.
	EpisodeStateUnverified   = "unverified"
	EpisodeStateMaterialized = "materialized"
	EpisodeStateMissing      = "missing"
)

// UpsertEpisode inserts one episode row, or refreshes the name of the row with
// the same (tmdb_id, season, episode). state is written on insert only: a later
// round that re-reads the TMDB list must not overwrite "materialized" with
// "discovered".
func (s *Store) UpsertEpisode(ctx context.Context, episode *registry.Episode) error {
	if episode == nil {
		return errors.New("upsert episode: nil episode")
	}
	if episode.TMDBID == 0 {
		return errors.New("upsert episode: tmdb_id is zero")
	}
	if episode.Season <= 0 || episode.Episode <= 0 {
		return fmt.Errorf("upsert episode %d S%02dE%02d: season and episode must be >= 1",
			episode.TMDBID, episode.Season, episode.Episode)
	}
	var name any
	if episode.Name != nil {
		// An empty TMDB name is NULL, not an empty string: the column's
		// NULLability is what tells "this episode has no title" apart from
		// "nobody wrote it yet".
		if trimmed := strings.TrimSpace(*episode.Name); trimmed != "" {
			name = trimmed
		}
	}
	var state any
	if episode.State != nil {
		state = strings.TrimSpace(string(*episode.State))
	}
	airDate, err := normalizedAirDate(episode.AirDate)
	if err != nil {
		return fmt.Errorf("upsert episode %d S%02dE%02d: %w",
			episode.TMDBID, episode.Season, episode.Episode, err)
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO episode (tmdb_id, season, episode, name, air_date, runtime_minutes, state)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(tmdb_id, season, episode) DO UPDATE SET
  name = COALESCE(NULLIF(excluded.name, ''), episode.name),
  air_date = COALESCE(excluded.air_date, episode.air_date),
  runtime_minutes = COALESCE(excluded.runtime_minutes, episode.runtime_minutes)`,
		episode.TMDBID,
		episode.Season,
		episode.Episode,
		name,
		airDate,
		episode.RuntimeMinutes,
		state,
	)
	if err != nil {
		return fmt.Errorf("upsert episode %d S%02dE%02d: %w",
			episode.TMDBID, episode.Season, episode.Episode, err)
	}
	return nil
}

// AdvanceEpisodeState moves one existing episode row forward. A move that would
// go backwards is a no-op: `missing` (this round found nothing) may be replaced
// by any real progress and may replace `discovered`, but a re-run of the source
// step can never erase that an episode was already sourced or that its file was
// written. The single exception is ResetEpisodeMaterialized, which corrects a
// wrong completion mark after the disk reconciliation proved the file gone.
//
// It returns ErrNotFound when the episode row does not exist, which means the
// caller tried to update an episode it never registered.
func (s *Store) AdvanceEpisodeState(ctx context.Context, tmdbID int64, season, episode int, state string) error {
	state = strings.TrimSpace(state)
	if episodeStateRank(state) < 0 {
		return fmt.Errorf("advance episode %d S%02dE%02d: unknown state %q",
			tmdbID, season, episode, state)
	}

	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return advanceEpisodeState(ctx, tx, tmdbID, season, episode, state)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("advance episode %d S%02dE%02d to %q: %w",
			tmdbID, season, episode, state, ErrNotFound)
	}
	return err
}

func advanceEpisodeState(ctx context.Context, tx *sql.Tx, tmdbID int64, season, episode int, state string) error {
	var current *string
	err := tx.QueryRowContext(ctx, `
SELECT state
FROM episode
WHERE tmdb_id = ? AND season = ? AND episode = ?`,
		tmdbID, season, episode).Scan(&current)
	if err != nil {
		return fmt.Errorf("advance episode %d S%02dE%02d: read state: %w",
			tmdbID, season, episode, err)
	}

	from := ""
	if current != nil {
		from = strings.TrimSpace(*current)
	}
	if !canAdvanceEpisodeState(from, state) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE episode
SET state = ?
WHERE tmdb_id = ? AND season = ? AND episode = ?`,
		state, tmdbID, season, episode); err != nil {
		return fmt.Errorf("advance episode %d S%02dE%02d to %q: %w",
			tmdbID, season, episode, state, err)
	}
	return nil
}

// ListEpisodes returns one season's episode rows in episode order. A limit <= 0
// means "no limit". The rows are the "what this show should have" list: `rk
// status` / tests compare them with TMDB and with the artifact table.
func (s *Store) ListEpisodes(ctx context.Context, tmdbID int64, season, limit int) ([]registry.Episode, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT tmdb_id, season, episode, name, air_date, runtime_minutes, state
FROM episode
WHERE tmdb_id = ? AND season = ?
ORDER BY episode
LIMIT ?`, tmdbID, season, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list episodes of %d S%02d: %w", tmdbID, season, err)
	}
	defer rows.Close()

	var episodes []registry.Episode
	for rows.Next() {
		var (
			episode        registry.Episode
			name           *string
			airDate        *string
			runtimeMinutes *int
			state          *string
		)
		if err := rows.Scan(&episode.TMDBID, &episode.Season, &episode.Episode, &name, &airDate, &runtimeMinutes, &state); err != nil {
			return nil, fmt.Errorf("list episodes of %d S%02d: scan row: %w", tmdbID, season, err)
		}
		episode.Name = name
		episode.AirDate = airDate
		episode.RuntimeMinutes = runtimeMinutes
		if state != nil {
			value := registry.State(*state)
			episode.State = &value
		}
		episodes = append(episodes, episode)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list episodes of %d S%02d: %w", tmdbID, season, err)
	}
	return episodes, nil
}

// GetEpisode returns one exact coordinate, including optional TMDB runtime.
func (s *Store) GetEpisode(ctx context.Context, tmdbID int64, season, episode int) (registry.Episode, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT tmdb_id, season, episode, name, air_date, runtime_minutes, state
FROM episode
WHERE tmdb_id = ? AND season = ? AND episode = ?`, tmdbID, season, episode)
	return scanEpisode(row)
}

// ListAllEpisodes returns every persisted episode of one title in coordinate
// order. Title-scope save intents use it without guessing a season count.
func (s *Store) ListAllEpisodes(ctx context.Context, tmdbID int64, limit int) ([]registry.Episode, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT tmdb_id, season, episode, name, air_date, runtime_minutes, state
FROM episode
WHERE tmdb_id = ?
ORDER BY season, episode
LIMIT ?`, tmdbID, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list all episodes of %d: %w", tmdbID, err)
	}
	defer rows.Close()
	var out []registry.Episode
	for rows.Next() {
		episode, err := scanEpisode(rows)
		if err != nil {
			return nil, fmt.Errorf("list all episodes of %d: %w", tmdbID, err)
		}
		out = append(out, episode)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list all episodes of %d: %w", tmdbID, err)
	}
	return out, nil
}

func scanEpisode(row scanner) (registry.Episode, error) {
	var episode registry.Episode
	var name, airDate *string
	var runtimeMinutes *int
	var state *string
	err := row.Scan(&episode.TMDBID, &episode.Season, &episode.Episode, &name, &airDate, &runtimeMinutes, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.Episode{}, fmt.Errorf("episode %d S%02dE%02d: %w", episode.TMDBID, episode.Season, episode.Episode, ErrNotFound)
	}
	if err != nil {
		return registry.Episode{}, err
	}
	episode.Name, episode.AirDate, episode.RuntimeMinutes = name, airDate, runtimeMinutes
	if state != nil {
		value := registry.State(*state)
		episode.State = &value
	}
	return episode, nil
}

// ListTitlesMissingAirDate returns the TMDB ids of tv titles that still have
// episode rows without a broadcast date, ordered by id
// (`rk episode dates`).
//
// The whole (bounded, local-SQLite) list is returned on purpose: the caller picks
// a rotating window over it. A `ORDER BY tmdb_id LIMIT n` query was the early
// bug — a title whose TMDB has no dates stays in the set forever, so it would
// occupy the head of every call and the titles behind it would never be
// refreshed. Windowing belongs to the caller (see cmd/rk's airDateWindow, which
// mirrors lifecycle's selectAdvanceWindow rotation).
func (s *Store) ListTitlesMissingAirDate(ctx context.Context, season int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT episode.tmdb_id
FROM episode
JOIN title ON title.tmdb_id = episode.tmdb_id
WHERE episode.air_date IS NULL
  AND episode.tmdb_id > 0
  AND episode.season = ?
  AND LOWER(title.media_type) = 'tv'
ORDER BY episode.tmdb_id`, season)
	if err != nil {
		return nil, fmt.Errorf("titles missing air_date (S%02d): %w", season, err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("titles missing air_date (S%02d): scan: %w", season, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("titles missing air_date (S%02d): %w", season, err)
	}
	return ids, nil
}

// EpisodeAirDate returns the persisted broadcast date ("YYYYMMDD") of one
// episode row.
//
// It is the playback-side read: the locator needs the target episode's date to
// map a CMS line named 20250105 / 第20250105期 / E449.151010 onto (season,
// episode). Empty and no error means "unknown" — a missing row, a NULL column,
// or a title the refresh has not reached yet — and the locator then reports an
// explicit conclusion (date_unmapped) instead of guessing. Playback must never
// fetch metadata: the coordinate is whatever the registry persisted.
func (s *Store) EpisodeAirDate(ctx context.Context, tmdbID int64, season, episode int) (string, error) {
	var airDate *string
	err := s.db.QueryRowContext(ctx, `
SELECT air_date
FROM episode
WHERE tmdb_id = ? AND season = ? AND episode = ?`,
		tmdbID, season, episode).Scan(&airDate)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("episode air date %d S%02dE%02d: %w", tmdbID, season, episode, err)
	}
	if airDate == nil {
		return "", nil
	}
	return strings.TrimSpace(*airDate), nil
}

// normalizedAirDate accepts the persisted shape only: "" (unknown, stored as
// NULL) or eight ASCII digits. Callers normalize TMDB's "2024-04-07" with
// cms.NormalizeAirDate before they get here; anything else is a writer bug and
// must not reach the column, where the locator would compare it as a string.
func normalizedAirDate(raw *string) (any, error) {
	if raw == nil {
		return nil, nil
	}
	value := strings.TrimSpace(*raw)
	if value == "" {
		return nil, nil
	}
	if len(value) != 8 {
		return nil, fmt.Errorf("air_date %q is not YYYYMMDD", value)
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return nil, fmt.Errorf("air_date %q is not YYYYMMDD", value)
		}
	}
	return value, nil
}

// ResetEpisodeMaterialized corrects a wrong completion mark: it moves
// materialized → missing for one episode, and only when no artifact row exists
// for that coordinate any more.
//
// It is the single deliberate backward correction of the otherwise forward-only
// episode graph. It exists for one fact, not for convenience: a
// materialized row claims a file is on disk, and the disk reconciliation has
// confirmed it is not. Without it `rk episode backfill` keeps answering "本次补=0"
// for that episode (the 2026-10-28 incident), so the registry would stay wrong
// forever. The NOT EXISTS predicate makes the correction idempotent and safe
// against a concurrent re-registration: if a file was re-registered between the
// plan and the apply, the episode keeps its mark.
//
// It never writes title.state; the title state machine is
// untouched. The return value reports whether a row changed.
func (s *Store) ResetEpisodeMaterialized(ctx context.Context, tmdbID int64, season, episode int) (bool, error) {
	return resetEpisodeMaterialized(ctx, s.db, tmdbID, season, episode)
}

func (s *Store) ResetUnprotectedEpisodeMaterialized(ctx context.Context, tmdbID int64, season, episode int) (bool, error) {
	var changed bool
	err := s.withUnprotectedSaveCoordinate(ctx, tmdbID, season, episode, func(tx *sql.Tx) error {
		var err error
		changed, err = resetEpisodeMaterialized(ctx, tx, tmdbID, season, episode)
		return err
	})
	return changed, err
}

func resetEpisodeMaterialized(ctx context.Context, db queryer, tmdbID int64, season, episode int) (bool, error) {
	result, err := db.ExecContext(ctx, `
UPDATE episode
SET state = ?
WHERE tmdb_id = ? AND season = ? AND episode = ?
  AND state = ?
  AND NOT EXISTS (
    SELECT 1 FROM artifact
    WHERE artifact.tmdb_id = episode.tmdb_id
      AND artifact.season = episode.season
      AND artifact.episode = episode.episode
  )`,
		EpisodeStateMissing, tmdbID, season, episode, EpisodeStateMaterialized)
	if err != nil {
		return false, fmt.Errorf("reset episode %d S%02dE%02d: %w", tmdbID, season, episode, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reset episode %d S%02dE%02d: %w", tmdbID, season, episode, err)
	}
	return affected > 0, nil
}

// episodeStateRank orders the episode states. -1 means "unknown value", which
// can never be written by AdvanceEpisodeState but is tolerated when reading a
// row an older build wrote.
func episodeStateRank(state string) int {
	switch state {
	case EpisodeStateMissing:
		return 0
	case EpisodeStateDiscovered:
		return 1
	case EpisodeStateSourced:
		return 2
	case EpisodeStateUnverified:
		return 3
	case EpisodeStateMaterialized:
		return 4
	default:
		return -1
	}
}

// canAdvanceEpisodeState reports whether from → to is a forward move.
func canAdvanceEpisodeState(from, to string) bool {
	fromRank := episodeStateRank(from)
	if fromRank < 0 {
		// NULL / unknown: anything real may be recorded over it.
		return true
	}
	toRank := episodeStateRank(to)
	if to == EpisodeStateMissing {
		// A per-round probe result: it may mark a discovered episode as not
		// available, and it may replace itself, but it never erases progress.
		return fromRank <= episodeStateRank(EpisodeStateDiscovered)
	}
	return toRank > fromRank
}
