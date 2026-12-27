package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"unicode"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type pendingFavorite struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	MediaType  string `json:"media_type"`
	TMDBID     int64  `json:"tmdb_id,omitempty"`
	Reason     string `json:"reason"`
	Authorized bool   `json:"authorized"`
	CanMatch   bool   `json:"can_match"`
}

type favoriteTarget struct {
	TMDBID int64  `json:"tmdb_id"`
	Title  string `json:"title"`
	Year   int    `json:"year,omitempty"`
}

type favoriteMatchView struct {
	ID         string `json:"id"`
	TMDBID     int64  `json:"tmdb_id"`
	Authorized bool   `json:"authorized"`
	Action     string `json:"action"`
	Seasons    []int  `json:"seasons"`
	Reason     string `json:"reason,omitempty"`
	Confirm    string `json:"confirm"`
}

func (a *setupApplication) checkMatchEnrollment(base *rules.Snapshot, p store.FavoritePreview) error {
	doc, err := config.ParseSources(base.Files[rules.SourcesFile])
	if err != nil || !doc.SyncUserStateEnabled() || resolveSourcesPath(a.saves.global, a.saves.opts.sources) != filepath.Join(a.dir, rules.SourcesFile) {
		return store.ErrFavoriteUnavailable
	}
	e, err := setup.EffectiveEnrollment(base, doc.Automation.FavoriteRef)
	if err != nil || e.Account != p.Account || !reflect.DeepEqual(e.Policy, p.Policy) {
		return store.ErrFavoriteIdentity
	}
	return nil
}

func favoriteName(name string, private map[string]bool) string {
	title := decision.DisplayName(name)
	lower := strings.ToLower(title)
	if lower == "" || private[lower] {
		return "Untitled"
	}
	for _, part := range strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '-' && r != '_'
	}) {
		if private[part] {
			return "Untitled"
		}
	}
	return title
}

func (a *setupApplication) pendingFavorites(ctx context.Context, st *store.Store, base *rules.Snapshot, p store.FavoritePreview, v *followView, selection *setup.FavoriteMatch) (*store.FavoriteMatchPreview, error) {
	if err := a.checkMatchEnrollment(base, p); err != nil {
		return nil, err
	}
	private := map[string]bool{strings.ToLower(p.Account.ServerID): true, strings.ToLower(p.Account.SubjectID): true}
	for _, m := range p.Members {
		private[strings.ToLower(m.EntryID)] = true
	}
	addTarget := func(t store.FavoriteMatchTarget) {
		v.Targets = append(v.Targets, favoriteTarget{TMDBID: t.TMDBID, Title: favoriteName(t.Name, private), Year: t.Year})
	}
	hasChoice := false
	for _, m := range p.Members {
		if m.Matched() {
			continue
		}
		h := sha256.New()
		fmt.Fprintf(h, "%d/%d/%q/%q/%q", p.Version.Generation, v.trustedSince, p.Account.ServerID, p.Account.SubjectID, m.EntryID)
		id := hex.EncodeToString(h.Sum(nil))
		if selection != nil && (selection.ID != id || !m.CanMatch()) {
			continue
		}
		media := m.MediaType
		if media != "tv" && media != "movie" {
			media = "unknown"
		}
		v.Pending = append(v.Pending, pendingFavorite{
			ID: id, Title: favoriteName(m.Name, private), MediaType: media,
			TMDBID: cmp.Or(m.TMDBID, m.MatchedID), Reason: m.Reason,
			Authorized: m.Disposition == registry.FavoriteAuthorized, CanMatch: m.CanMatch(),
		})
		if selection != nil {
			match, err := st.PreviewFavoriteMatch(ctx, p.Version, m.EntryID, selection.TMDBID)
			if err != nil {
				return nil, err
			}
			addTarget(match.Target)
			return &match, nil
		}
		hasChoice = hasChoice || m.CanMatch()
	}
	if !hasChoice {
		return nil, nil
	}
	targets, err := st.FavoriteMatchTargets(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		addTarget(t)
	}
	return nil, nil
}

func matchView(c panel.Change[setup.Draft], p store.FavoriteMatchPreview, trustedSince int64) (*favoriteMatchView, error) {
	// The review spans identical polls. The store still commits against the
	// latest exact revision and rechecks the entire source list.
	p.Version.Revision = trustedSince
	b, err := json.Marshal(struct {
		RequestID, Revision string
		Match               store.FavoriteMatchPreview
	}{c.RequestID, c.BaseRevision, p})
	if err != nil {
		return nil, err
	}
	return &favoriteMatchView{
		ID: c.Draft.Match.ID, TMDBID: p.Target.TMDBID, Authorized: p.Authorized,
		Action: p.Action, Seasons: p.Seasons, Reason: p.Reason, Confirm: fmt.Sprintf("%x", sha256.Sum256(b)),
	}, nil
}
