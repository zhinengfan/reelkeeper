package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func favoriteMembers(ctx context.Context, q queryer, generation int64) ([]registry.FavoriteMember, error) {
	rows, err := q.QueryContext(ctx, `SELECT generation,entry_id,media_type,tmdb_id,name,matched_id,disposition,initial_seasons,reason
FROM favorite_member WHERE generation=? ORDER BY entry_id`, generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []registry.FavoriteMember
	for rows.Next() {
		var m registry.FavoriteMember
		var seasons string
		if err := rows.Scan(&m.Generation, &m.EntryID, &m.MediaType, &m.TMDBID, &m.Name, &m.MatchedID, &m.Disposition, &seasons, &m.Reason); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(seasons), &m.InitialSeasons); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

func reviewableFavorites(ctx context.Context, tx *sql.Tx) (registry.FavoriteSync, []registry.FavoriteMember, error) {
	state, err := currentFavorite(ctx, tx)
	if err != nil {
		return state, nil, err
	}
	if state.Completed == 0 || state.Completed != state.Revision || state.Reason != "" {
		return state, nil, ErrFavoriteUnavailable
	}
	members, err := favoriteMembers(ctx, tx, state.Generation)
	return state, members, err
}

// PreviewFavoriteTakeover separates new plans from changes to existing
// scopes. Members also exposes ignored and unmatched entries.
func (s *Store) PreviewFavoriteTakeover(ctx context.Context) (FavoritePreview, error) {
	var preview FavoritePreview
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		state, members, err := reviewableFavorites(ctx, tx)
		if err != nil {
			return err
		}
		set, err := resolveFavorites(ctx, tx, state, members)
		if err != nil {
			return err
		}
		preview = set.preview(state.Version(), state)
		return nil
	})
	return preview, err
}

type favoriteSet struct {
	members []registry.FavoriteMember
	live    map[int64]registry.LocalSaveIntent
	allowed map[string][]int
}

// Two entries for one show can have different enrollment dates. In
// particular, an ignored entry must never grant seasons to a newer one.
func (set favoriteSet) targets(takeover bool) map[int64][]int {
	targets := make(map[int64][]int)
	for _, m := range set.members {
		eligible := m.Disposition == registry.FavoriteAuthorized || takeover && m.CanTakeover()
		if !eligible || m.MediaType != "tv" || m.MatchedID <= 0 {
			continue
		}
		id := m.MatchedID
		targets[id] = append(targets[id], set.allowed[m.EntryID]...)
	}
	for id, seasons := range targets {
		slices.Sort(seasons)
		targets[id] = slices.Compact(seasons)
	}
	return targets
}

func (set favoriteSet) preview(version registry.FavoriteVersion, state registry.FavoriteSync) FavoritePreview {
	p := FavoritePreview{
		Version: version, Policy: state.Policy, Members: set.members,
		Account: registry.FavoriteAccount{ServerID: state.ServerID, SubjectID: state.SubjectID},
	}
	targets := set.targets(true)
	for _, m := range set.members {
		id := m.MatchedID
		plan := FavoritePlan{TMDBID: id, Seasons: targets[id]}
		switch plan.action(state, set.live[id]) {
		case "create":
			p.Plans = append(p.Plans, plan)
		case "update":
			p.UpdatedPlans = append(p.UpdatedPlans, plan)
		}
		delete(targets, id)
	}
	return p
}

func resolveFavorites(ctx context.Context, q queryer, state registry.FavoriteSync, members []registry.FavoriteMember) (favoriteSet, error) {
	set := favoriteSet{members: members, live: make(map[int64]registry.LocalSaveIntent), allowed: make(map[string][]int)}
	intents, err := querySaveIntents(ctx, q, `scope='title' AND media_type='tv' AND state IN ('active','paused')`)
	if err != nil {
		return set, err
	}
	for _, i := range intents {
		set.live[i.TMDBID] = i
	}
	titles, err := registeredFavorites(ctx, q, members)
	if err != nil {
		return set, err
	}
	for i := range members {
		m := &members[i]
		m.Reason = ""
		id := favoriteTitleID(*m)
		if id == 0 {
			m.Reason = "favorite_unmatched"
			continue
		}
		if m.MediaType != "tv" && m.MediaType != "movie" {
			m.Reason = "favorite_special"
			continue
		}
		title := titles[id]
		if title.mediaType != m.MediaType {
			m.Reason = "favorite_unregistered"
			continue
		}
		m.MatchedID = id
		if m.MediaType == "movie" {
			m.Reason = "favorite_movie"
			continue
		}
		live := set.live[id]
		if m.Disposition == registry.FavoriteManual || live.ID != 0 && (live.Mode != registry.SaveModeFollowFavorite || live.State == registry.SaveIntentPaused) {
			m.Disposition = registry.FavoriteManual
			m.Reason = "manual_decision"
			continue
		}
		seasons := title.seasons
		if len(seasons) == 0 {
			m.Reason = "favorite_season_unknown"
			continue
		}
		if len(m.InitialSeasons) == 0 {
			m.InitialSeasons = seasons
		}
		for _, n := range seasons {
			initial := slices.Contains(m.InitialSeasons, n)
			if (initial && slices.Contains(state.Policy.Seasons, n)) || (!initial && state.Policy.FutureSeasons) {
				set.allowed[m.EntryID] = append(set.allowed[m.EntryID], n)
			}
		}
		if len(set.allowed[m.EntryID]) == 0 {
			m.Reason = "favorite_season_not_allowed"
		}
	}
	return set, nil
}

type favoriteTitle struct {
	mediaType string
	seasons   []int
}

func favoriteTitleID(m registry.FavoriteMember) int64 {
	if m.TMDBID != 0 {
		return m.TMDBID
	}
	return m.MatchedID
}

// Resolve the entire list in one query while holding the write reservation.
func registeredFavorites(ctx context.Context, q queryer, members []registry.FavoriteMember) (map[int64]favoriteTitle, error) {
	ids := make([]int64, 0, len(members))
	for _, m := range members {
		if id := favoriteTitleID(m); id > 0 {
			ids = append(ids, id)
		}
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT t.tmdb_id, t.media_type, COALESCE(e.season,0)
FROM title t LEFT JOIN episode e ON e.tmdb_id=t.tmdb_id AND e.season>0 AND e.episode>0
WHERE t.tmdb_id IN (SELECT value FROM json_each(?)) ORDER BY 1,3`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := make(map[int64]favoriteTitle)
	for rows.Next() {
		var id int64
		var season int
		var media string
		if err := rows.Scan(&id, &media, &season); err != nil {
			return nil, err
		}
		title := titles[id]
		title.mediaType = media
		if season > 0 {
			title.seasons = append(title.seasons, season)
		}
		titles[id] = title
	}
	return titles, rows.Err()
}

func applyFavorites(ctx context.Context, tx *sql.Tx, state registry.FavoriteSync, entries []registry.FavoriteEntry, change *favoriteChange, result *FavoriteResult) (bool, error) {
	old, err := favoriteMembers(ctx, tx, state.Generation)
	if err != nil {
		return false, err
	}
	if change != nil && change.match != nil {
		return false, applyFavoriteMatch(ctx, tx, state, old, entries, *change.match, result)
	}
	previous := make(map[string]registry.FavoriteMember, len(old))
	for _, m := range old {
		previous[m.EntryID] = m
	}

	var members []registry.FavoriteMember
	conflict := change != nil
	for _, e := range entries {
		m, seen := previous[e.EntryID]
		if !seen {
			m = registry.FavoriteMember{Generation: state.Generation, EntryID: e.EntryID, Disposition: registry.FavoriteAuthorized}
			if state.Completed == 0 {
				m.Disposition = registry.FavoriteIgnored
			}
		}
		m.TMDBID, m.Name, m.MediaType = e.TMDBID, e.Name, e.MediaType
		members = append(members, m)
	}
	set, err := resolveFavorites(ctx, tx, state, members)
	if err != nil {
		return false, err
	}
	if change != nil && change.preview != nil && reflect.DeepEqual(*change.preview, set.preview(change.version, state)) {
		conflict = false
		for i := range members {
			if members[i].CanTakeover() {
				members[i].Disposition = registry.FavoriteAuthorized
			}
		}
	}
	for _, m := range members {
		result.countMember(m)
		if !reflect.DeepEqual(previous[m.EntryID], m) {
			result.membersChanged = true
			if err := putFavoriteMember(ctx, tx, m); err != nil {
				return false, err
			}
		}
		delete(previous, m.EntryID)
	}
	for id := range previous {
		result.membersChanged = true
		if _, err := tx.ExecContext(ctx, `DELETE FROM favorite_member WHERE generation=? AND entry_id=?`, state.Generation, id); err != nil {
			return false, err
		}
	}
	if err := publishFavoriteFlags(ctx, tx, state.Generation, result); err != nil {
		return false, err
	}
	if err := set.reconcileIntents(ctx, tx, state, result); err != nil {
		return false, err
	}
	return conflict, nil
}

func (r *FavoriteResult) countMember(m registry.FavoriteMember) {
	r.Count++
	if m.Reason != "" && m.Reason != "manual_decision" {
		r.Pending++
	}
}

func putFavoriteMember(ctx context.Context, tx *sql.Tx, m registry.FavoriteMember) error {
	seasons, err := json.Marshal(m.InitialSeasons)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO favorite_member
(generation,entry_id,media_type,tmdb_id,name,matched_id,disposition,initial_seasons,reason)
VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(generation,entry_id) DO UPDATE SET media_type=excluded.media_type,tmdb_id=excluded.tmdb_id,name=excluded.name,
matched_id=excluded.matched_id,disposition=excluded.disposition,initial_seasons=excluded.initial_seasons,reason=excluded.reason`,
		m.Generation, m.EntryID, m.MediaType, m.TMDBID, m.Name, m.MatchedID, m.Disposition, string(seasons), m.Reason)
	return err
}

func publishFavoriteFlags(ctx context.Context, tx *sql.Tx, generation int64, result *FavoriteResult) error {
	const matched = `FROM favorite_member
WHERE generation=? AND matched_id>0 AND reason!='favorite_unregistered'`
	for _, stmt := range []string{
		`UPDATE user_state SET favorited=0 WHERE favorited=1 AND tmdb_id NOT IN
(SELECT matched_id ` + matched + `) RETURNING tmdb_id`,
		`INSERT INTO user_state(tmdb_id,favorited)
SELECT DISTINCT matched_id,1 ` + matched + `
ON CONFLICT(tmdb_id) DO UPDATE SET favorited=1 WHERE user_state.favorited IS NOT 1 RETURNING tmdb_id`,
	} {
		rows, err := tx.QueryContext(ctx, stmt, generation)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			result.ChangedTitles = append(result.ChangedTitles, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (set favoriteSet) reconcileIntents(ctx context.Context, tx *sql.Tx, state registry.FavoriteSync, result *FavoriteResult) error {
	now := time.Now().Unix()
	authorized := set.targets(false)
	for id, allowed := range authorized {
		plan := FavoritePlan{TMDBID: id, Seasons: allowed}
		if err := plan.apply(ctx, tx, state, set.live[id], result, now); err != nil {
			return err
		}
	}
	for id, live := range set.live {
		if _, ok := authorized[id]; ok || live.Mode != registry.SaveModeFollowFavorite || live.State != registry.SaveIntentActive || live.FavoriteGeneration == nil || *live.FavoriteGeneration != state.Generation {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_save_intent SET state='canceled',end_reason='favorite_removed',
revision=revision+1,updated_at=?,canceled_at=? WHERE id=?`, now, now, live.ID); err != nil {
			return err
		}
		result.Ended++
		result.ChangedTitles = append(result.ChangedTitles, id)
	}
	return nil
}

func (p FavoritePlan) action(state registry.FavoriteSync, live registry.LocalSaveIntent) string {
	switch {
	case len(p.Seasons) == 0:
		return "none"
	case live.ID == 0:
		return "create"
	case live.FavoriteGeneration != nil && *live.FavoriteGeneration == state.Generation && !slices.Equal(p.Seasons, live.AllowedSeasons):
		return "update"
	default:
		return "none"
	}
}

func (p FavoritePlan) apply(ctx context.Context, tx *sql.Tx, state registry.FavoriteSync, live registry.LocalSaveIntent, result *FavoriteResult, now int64) error {
	switch p.action(state, live) {
	case "update":
		seasons, err := json.Marshal(p.Seasons)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_save_intent SET allowed_seasons=?,updated_at=? WHERE id=?`, string(seasons), now, live.ID); err != nil {
			return err
		}
	case "create":
		_, err := insertSaveIntent(ctx, tx, registry.LocalSaveIntent{TMDBID: p.TMDBID, MediaType: "tv", Scope: registry.SaveScopeTitle,
			Mode: registry.SaveModeFollowFavorite, TargetQuality: state.Policy.TargetQuality, MinQuality: state.Policy.MinQuality,
			State: registry.SaveIntentActive, Revision: 1, CreatedAt: now, UpdatedAt: now,
			FavoriteGeneration: &state.Generation, AllowedSeasons: p.Seasons})
		if err != nil {
			return err
		}
		result.Created++
	default:
		return nil
	}
	result.ChangedTitles = append(result.ChangedTitles, p.TMDBID)
	return nil
}
