package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestFavoriteMatchChecksDecisionInsideCommit(t *testing.T) {
	for _, change := range []string{"manual", "seasons", "disabled", "account", "tampered preview"} {
		t.Run(change, func(t *testing.T) {
			s, ctx := newStore(t)
			registerFavoriteTitle(t, s, 21)
			if _, err := s.EnableFavoriteFollow(ctx, enrollment()); err != nil {
				t.Fatal(err)
			}
			syncList(t, s)
			m := favorite(0, "choice")
			v := syncList(t, s, m).Version
			match, err := s.PreviewFavoriteMatch(ctx, v, m.EntryID, 21)
			if err != nil || match.Action != "create" {
				t.Fatal("expected a new follow plan", err)
			}
			if change == "tampered preview" {
				match.Seasons = []int{1, 2}
			}
			read := func(ctx context.Context) (registry.FavoriteSnapshot, error) {
				var err error
				switch change {
				case "manual":
					_, err = s.CreateSaveOff(ctx, registry.SaveIntentKey{MediaType: "tv", TMDBID: 21, Scope: registry.SaveScopeTitle})
				case "seasons":
					err = s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 21, Season: 3, Episode: 1})
				case "disabled":
					err = s.DisableFavoriteFollow(ctx, v.Generation)
				case "account":
					e := enrollment()
					e.Account.SubjectID = "next-viewer"
					_, err = s.EnableFavoriteFollow(ctx, e)
				}
				if err != nil {
					t.Fatal(err)
				}
				return favoriteList(m)(ctx)
			}
			if result, err := s.MatchFavorite(ctx, match, read); !errors.Is(err, store.ErrVersionConflict) || result.Created != 0 {
				t.Fatal("stale confirmation succeeded", err)
			}
			if yes, err := s.IsFavorited(ctx, 21); err != nil || yes {
				t.Fatal("stale match changed the favorite flag", err)
			}
			got, err := s.ListSaveIntents(ctx, 21, true)
			if err != nil || change != "manual" && len(got) != 0 || change == "manual" && (len(got) != 1 || got[0].Mode != registry.SaveModeOff) {
				t.Fatal("stale match granted a plan or overwrote a manual decision", err)
			}
		})
	}
}

func TestFavoriteMatchUnitesAuthorizedSeasonsOnly(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: 21, MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 21, Season: 1, Episode: 1}); err != nil {
		t.Fatal(err)
	}
	e := enrollment()
	e.Policy.Seasons = []int{1, 2}
	if _, err := s.EnableFavoriteFollow(ctx, e); err != nil {
		t.Fatal(err)
	}
	syncList(t, s)
	initial, missing := favorite(21, "initial"), favorite(0, "missing")
	syncList(t, s, initial)
	before := favoriteDecision(t, s, 21, 1, 1, "").Intent
	for _, n := range []int{2, 3} {
		if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 21, Season: n, Episode: 1}); err != nil {
			t.Fatal(err)
		}
	}
	version := syncList(t, s, initial, missing).Version
	favoriteDecision(t, s, 21, 2, 1, "favorite_season_not_allowed")
	p, err := s.PreviewFavoriteMatch(ctx, version, missing.EntryID, 21)
	if err != nil || p.Action != "update" || p.Prior.ID != before.ID || !slices.Equal(p.Seasons, []int{1, 2}) {
		t.Fatal("preview missed the scope change", err)
	}
	r, err := s.MatchFavorite(ctx, p, favoriteList(missing, initial))
	if err != nil || r.Created != 0 || !slices.Equal(r.ChangedTitles, []int64{21}) {
		t.Fatal("expected one updated plan", err)
	}
	if current := favoriteDecision(t, s, 21, 2, 1, "").Intent; current.ID != before.ID || !slices.Equal(current.AllowedSeasons, p.Seasons) {
		t.Fatal("scope was not updated in place")
	}
	favoriteDecision(t, s, 21, 3, 1, "favorite_season_not_allowed")
	if _, err := s.PreviewFavoriteMatch(ctx, r.Version, missing.EntryID, 21); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatal("offered a second binding", err)
	}
	syncList(t, s, initial)
	favoriteDecision(t, s, 21, 2, 1, "favorite_season_not_allowed")
}

func TestFavoriteMatchRespectsManualDecision(t *testing.T) {
	s, ctx := newStore(t)
	registerFavoriteTitle(t, s, 31)
	off, err := s.CreateSaveOff(ctx, registry.SaveIntentKey{MediaType: "tv", TMDBID: 31, Scope: registry.SaveScopeTitle})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnableFavoriteFollow(ctx, enrollment()); err != nil {
		t.Fatal(err)
	}
	syncList(t, s)
	m := favorite(0, "choice")
	version := syncList(t, s, m).Version
	p, err := s.PreviewFavoriteMatch(ctx, version, m.EntryID, 31)
	if err != nil || p.Action != "none" || p.Reason != "manual_decision" || len(p.Seasons) != 0 {
		t.Fatal("preview ignored a manual stop", err)
	}
	if r, err := s.MatchFavorite(ctx, p, favoriteList(m)); err != nil || r.Created != 0 {
		t.Fatal("manual stop was replaced", err)
	}
	if yes, err := s.IsFavorited(ctx, 31); err != nil || !yes {
		t.Fatal("manual stop suppressed the favorite fact", err)
	}
	if d := favoriteDecision(t, s, 31, 2, 1, "intent_off"); d.Intent.ID != off.ID {
		t.Fatal("changed the manual decision")
	}
}
