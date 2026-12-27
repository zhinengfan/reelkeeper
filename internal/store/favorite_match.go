package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type FavoriteMatchTarget struct {
	TMDBID int64
	Name   string
	Year   int
}

const matchTargets = `SELECT tmdb_id,COALESCE(NULLIF(trim(name_zh),''),name_en,''),COALESCE(year,0)
FROM title WHERE media_type='tv' AND tmdb_id>0`

func (s *Store) FavoriteMatchTargets(ctx context.Context) ([]FavoriteMatchTarget, error) {
	rows, err := s.db.QueryContext(ctx, matchTargets+" ORDER BY 2,3,1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []FavoriteMatchTarget
	for rows.Next() {
		var t FavoriteMatchTarget
		if err := rows.Scan(&t.TMDBID, &t.Name, &t.Year); err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	return targets, rows.Err()
}

// FavoriteMatchPreview stays inside the service. Member is the proposed
// binding. The prior decision must still be current at commit.
type FavoriteMatchPreview struct {
	Version    registry.FavoriteVersion
	Account    registry.FavoriteAccount
	Policy     registry.FavoritePolicy
	Member     registry.FavoriteMember
	Target     FavoriteMatchTarget
	Prior      registry.LocalSaveIntent
	Authorized bool
	Action     string
	Seasons    []int
	Reason     string
}

func (p FavoriteMatchPreview) plan() FavoritePlan {
	return FavoritePlan{TMDBID: p.Target.TMDBID, Seasons: p.Seasons}
}

func (s *Store) PreviewFavoriteMatch(ctx context.Context, version registry.FavoriteVersion, entryID string, tmdbID int64) (FavoriteMatchPreview, error) {
	var preview FavoriteMatchPreview
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		state, members, err := reviewableFavorites(ctx, tx)
		if err != nil {
			return err
		}
		if state.Version() != version {
			return ErrVersionConflict
		}
		preview, err = previewFavoriteMatch(ctx, tx, state, members, entryID, tmdbID)
		return err
	})
	return preview, err
}

func previewFavoriteMatch(ctx context.Context, q queryer, state registry.FavoriteSync, members []registry.FavoriteMember, entryID string, tmdbID int64) (FavoriteMatchPreview, error) {
	var p FavoriteMatchPreview
	i := slices.IndexFunc(members, func(m registry.FavoriteMember) bool { return m.EntryID == entryID })
	if i < 0 || !members[i].CanMatch() {
		return p, ErrVersionConflict
	}
	err := q.QueryRowContext(ctx, matchTargets+" AND tmdb_id=?", tmdbID).Scan(&p.Target.TMDBID, &p.Target.Name, &p.Target.Year)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	m := members[i]
	p.Authorized = m.Disposition == registry.FavoriteAuthorized
	m.MatchedID = tmdbID
	set, err := resolveFavorites(ctx, q, state, []registry.FavoriteMember{m})
	if err != nil {
		return p, err
	}
	p.Version = registry.FavoriteVersion{Generation: state.Generation, Revision: state.Completed}
	p.Account = registry.FavoriteAccount{ServerID: state.ServerID, SubjectID: state.SubjectID}
	p.Policy, p.Member, p.Prior = state.Policy, set.members[0], set.live[tmdbID]
	p.Reason = p.Member.Reason
	p.Seasons = []int{}
	// A second entry for a show can add seasons, but cannot remove an
	// existing grant or turn an ignored entry into an authorized one.
	if p.Prior.Mode == registry.SaveModeFollowFavorite && p.Prior.State == registry.SaveIntentActive {
		p.Seasons = append(p.Seasons, p.Prior.AllowedSeasons...)
	}
	switch p.Member.Disposition {
	case registry.FavoriteIgnored:
		p.Reason = "favorite_takeover_required"
	case registry.FavoriteAuthorized:
		p.Seasons = append(p.Seasons, set.allowed[entryID]...)
		slices.Sort(p.Seasons)
		p.Seasons = slices.Compact(p.Seasons)
	}
	p.Action = p.plan().action(state, p.Prior)
	return p, nil
}

func applyFavoriteMatch(ctx context.Context, tx *sql.Tx, state registry.FavoriteSync, old []registry.FavoriteMember, entries []registry.FavoriteEntry, match FavoriteMatchPreview, result *FavoriteResult) error {
	if !slices.EqualFunc(old, entries, func(m registry.FavoriteMember, e registry.FavoriteEntry) bool {
		return m.EntryID == e.EntryID && m.MediaType == e.MediaType && m.TMDBID == e.TMDBID && m.Name == e.Name
	}) {
		return ErrVersionConflict
	}
	current, err := previewFavoriteMatch(ctx, tx, state, old, match.Member.EntryID, match.Target.TMDBID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, match) {
		return ErrVersionConflict
	}
	if err := putFavoriteMember(ctx, tx, current.Member); err != nil {
		return err
	}
	result.membersChanged = true
	for _, m := range old {
		if m.EntryID == current.Member.EntryID {
			m = current.Member
		}
		result.countMember(m)
	}
	if err := publishFavoriteFlags(ctx, tx, state.Generation, result); err != nil {
		return err
	}
	return current.plan().apply(ctx, tx, state, current.Prior, result, time.Now().Unix())
}
