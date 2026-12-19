package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type InventoryTitle struct {
	TMDBID    int64          `json:"tmdb_id"`
	MediaType string         `json:"media_type"`
	NameZH    *string        `json:"name_zh"`
	NameEN    *string        `json:"name_en"`
	Year      *int           `json:"year"`
	Origin    *string        `json:"origin"`
	State     registry.State `json:"state"`
	UpdatedAt *int64         `json:"updated_at"`
	Favorited *bool          `json:"favorited"`
	WatchedTo *int64         `json:"watched_to"`
}

type InventoryItem struct {
	InventoryTitle
	Episodes  []registry.Episode
	Artifacts []ArtifactGroup
	Markers   []registry.Withdrawal
}

type ArtifactGroup struct {
	Season, Episode  *int
	Total, STRM, MP4 int
}

type TitleSelectorError struct{ error }

func (e *TitleSelectorError) Unwrap() error { return e.error }

func (s *Store) ResolveTitle(ctx context.Context, selector string) (InventoryTitle, error) {
	return resolveTitle(ctx, s.db, selector)
}

func resolveTitle(ctx context.Context, q queryer, selector string) (InventoryTitle, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return InventoryTitle{}, &TitleSelectorError{fmt.Errorf("--title requires a full Chinese or English title or a positive TMDB ID")}
	}
	matches, err := inventoryTitles(ctx, q, selector)
	if err != nil {
		return InventoryTitle{}, err
	}
	switch len(matches) {
	case 0:
		return InventoryTitle{}, &TitleSelectorError{fmt.Errorf("no title matches %q, check rk library list", selector)}
	case 1:
		if matches[0].TMDBID <= 0 {
			return InventoryTitle{}, fmt.Errorf("title %q lacks a positive TMDB ID", selector)
		}
		return matches[0], nil
	default:
		ids := make([]string, len(matches))
		for i, match := range matches {
			ids[i] = strconv.FormatInt(match.TMDBID, 10)
		}
		return InventoryTitle{}, &TitleSelectorError{fmt.Errorf("%q matches multiple titles (%s), specify the TMDB ID with --title", selector, strings.Join(ids, ", "))}
	}
}

func parseTitleID(selector string) (int64, error) {
	id, err := strconv.ParseInt(selector, 10, 64)
	if err != nil && strings.Trim(selector, "0123456789") != "" {
		return 0, nil
	}
	if err != nil || id <= 0 {
		return 0, &TitleSelectorError{fmt.Errorf("--title requires a positive TMDB ID")}
	}
	return id, nil
}

// ResolveArtifactTitleID accepts IDs even when an artifact has lost its title row.
func (s *Store) ResolveArtifactTitleID(ctx context.Context, selector string) (int64, error) {
	if id, err := parseTitleID(strings.TrimSpace(selector)); err != nil || id > 0 {
		return id, err
	}
	title, err := s.ResolveTitle(ctx, selector)
	return title.TMDBID, err
}

func inventoryTitles(ctx context.Context, q queryer, selector string) ([]InventoryTitle, error) {
	query := `SELECT t.tmdb_id,t.media_type,t.name_zh,t.name_en,t.year,t.origin,t.state,t.updated_at,u.favorited,u.watched_to
FROM title t LEFT JOIN user_state u ON t.tmdb_id=u.tmdb_id`
	var args []any
	if selector != "" {
		id, err := parseTitleID(selector)
		if err != nil {
			return nil, err
		}
		if id > 0 {
			query += " WHERE t.tmdb_id=?"
			args = []any{id}
		} else {
			query += " WHERE trim(t.name_zh)=? COLLATE NOCASE OR trim(t.name_en)=? COLLATE NOCASE"
			args = []any{selector, selector}
		}
	}
	rows, err := q.QueryContext(ctx, query+" ORDER BY t.tmdb_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var titles []InventoryTitle
	for rows.Next() {
		var t InventoryTitle
		if err := rows.Scan(&t.TMDBID, &t.MediaType, &t.NameZH, &t.NameEN, &t.Year, &t.Origin, &t.State, &t.UpdatedAt, &t.Favorited, &t.WatchedTo); err != nil {
			return nil, err
		}
		titles = append(titles, t)
	}
	return titles, rows.Err()
}

func (s *Store) Inventory(ctx context.Context, selector string, history bool) ([]InventoryItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var titles []InventoryTitle
	var id int64
	if selector == "" {
		titles, err = inventoryTitles(ctx, tx, "")
	} else {
		var t InventoryTitle
		t, err = resolveTitle(ctx, tx, selector)
		titles = []InventoryTitle{t}
		id = t.TMDBID
	}
	if err != nil {
		return nil, err
	}
	items := make([]InventoryItem, len(titles))
	byID := make(map[int64]*InventoryItem, len(items))
	for i, t := range titles {
		items[i].InventoryTitle = t
		byID[t.TMDBID] = &items[i]
	}
	where := ""
	var args []any
	if selector != "" {
		where = " WHERE tmdb_id=?"
		args = []any{id}
	}
	episodes, err := tx.QueryContext(ctx, `SELECT tmdb_id,season,episode,name,air_date,runtime_minutes,state FROM episode`+where+" ORDER BY tmdb_id,season,episode", args...)
	if err != nil {
		return nil, err
	}
	defer episodes.Close()
	for episodes.Next() {
		e, err := scanEpisode(episodes)
		if err != nil {
			return nil, err
		}
		if item := byID[e.TMDBID]; item != nil {
			item.Episodes = append(item.Episodes, e)
		}
	}
	if err := episodes.Err(); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT tmdb_id,season,episode,count(*),count(*) FILTER (WHERE kind='strm'),count(*) FILTER (WHERE kind='mp4')
FROM artifact`+where+` GROUP BY tmdb_id,season,episode ORDER BY tmdb_id,season,episode`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key *int64
		var g ArtifactGroup
		if err := rows.Scan(&key, &g.Season, &g.Episode, &g.Total, &g.STRM, &g.MP4); err != nil {
			return nil, err
		}
		if key != nil && byID[*key] != nil {
			item := byID[*key]
			item.Artifacts = append(item.Artifacts, g)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	markers, err := s.listWithdrawals(ctx, tx, id, history)
	if err != nil {
		return nil, err
	}
	for _, m := range markers {
		if item := byID[m.TMDBID]; item != nil {
			item.Markers = append(item.Markers, m)
		}
	}
	return items, nil
}

type EpisodeAssessment struct {
	Future         bool   `json:"-"`
	Availability   string `json:"availability"`
	AirDateUnknown bool   `json:"air_date_unknown"`
	Anomaly        string `json:"anomaly"`
}

func AssessEpisode(e registry.Episode, hasArtifact, withdrawn bool, now time.Time) EpisodeAssessment {
	var a EpisodeAssessment
	if e.AirDate == nil {
		a.AirDateUnknown = true
	} else {
		_, err := time.Parse("20060102", *e.AirDate)
		a.AirDateUnknown = err != nil
	}
	materialized := e.State != nil && *e.State == EpisodeStateMaterialized
	if materialized && !hasArtifact && !withdrawn {
		a.Anomaly = "materialized_without_artifact"
	}
	if !materialized && hasArtifact {
		a.Anomaly = "artifact_without_materialized"
	}
	a.Future = !a.AirDateUnknown && *e.AirDate > now.Format("20060102")
	switch {
	case withdrawn:
		a.Availability = "withdrawn"
	case hasArtifact:
		a.Availability = "registered"
	case a.Future:
		a.Availability = "unaired"
	default:
		a.Availability = "missing"
	}
	return a
}
