package registry

import (
	"testing"
)

// Active save-intent coverage is the single predicate prune and cleanup share.
// These cases pin the scope shape and the states/modes that must never protect.
func TestSaveIntentCoversScopes(t *testing.T) {
	season, episode := 1, 2
	otherSeason, otherEpisode := 2, 3
	now := int64(1700000000)

	cases := []struct {
		name   string
		intent LocalSaveIntent
		checks []struct {
			tmdbID          int64
			season, episode int
			want            bool
		}
	}{
		{
			name:   "title scope covers the whole work",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeTitle, Mode: SaveModeOn, State: SaveIntentActive},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, true}, {7, 2, 3, true}, {7, 0, 0, true}, {8, 1, 2, false},
			},
		},
		{
			name:   "season scope covers only that season",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeSeason, Season: &season, Mode: SaveModeOn, State: SaveIntentActive},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, true}, {7, 1, 9, true}, {7, 2, 3, false}, {7, 0, 0, false}, {8, 1, 2, false},
			},
		},
		{
			name:   "episode scope covers only the exact coordinate",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeEpisode, Season: &season, Episode: &episode, Mode: SaveModeOn, State: SaveIntentActive},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, true}, {7, 1, 3, false}, {7, otherSeason, otherEpisode, false}, {7, 0, 0, false},
			},
		},
		{
			name:   "paused never protects",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeTitle, Mode: SaveModeOn, State: SaveIntentPaused},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, false},
			},
		},
		{
			name:   "canceled never protects",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeTitle, Mode: SaveModeOn, State: SaveIntentCanceled},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, false},
			},
		},
		{
			name:   "canceled_at history never protects even when state says active",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeTitle, Mode: SaveModeOn, State: SaveIntentActive, CanceledAt: &now},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, false},
			},
		},
		{
			name:   "follow_favorite never protects in the first version",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeTitle, Mode: SaveModeFollowFavorite, State: SaveIntentActive},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, false},
			},
		},
		{
			name:   "off never protects",
			intent: LocalSaveIntent{TMDBID: 7, Scope: SaveScopeTitle, Mode: SaveModeOff, State: SaveIntentActive},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, false},
			},
		},
		{
			name:   "unknown scope protects nothing",
			intent: LocalSaveIntent{TMDBID: 7, Scope: "collections", Mode: SaveModeOn, State: SaveIntentActive},
			checks: []struct {
				tmdbID          int64
				season, episode int
				want            bool
			}{
				{7, 1, 2, false},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, check := range tc.checks {
				got := SaveIntentCovers(&tc.intent, check.tmdbID, check.season, check.episode)
				if got != check.want {
					t.Fatalf("SaveIntentCovers(tmdb=%d S%dE%d) = %v, want %v",
						check.tmdbID, check.season, check.episode, got, check.want)
				}
			}
		})
	}
}

func TestSaveIntentsCoverAndCoverTitle(t *testing.T) {
	season, episode := 1, 2
	activeTitle := LocalSaveIntent{TMDBID: 7, Scope: SaveScopeTitle, Mode: SaveModeOn, State: SaveIntentActive}
	activeEpisode := LocalSaveIntent{TMDBID: 7, Scope: SaveScopeEpisode, Season: &season, Episode: &episode, Mode: SaveModeOn, State: SaveIntentActive}
	paused := LocalSaveIntent{TMDBID: 8, Scope: SaveScopeTitle, Mode: SaveModeOn, State: SaveIntentPaused}
	follow := LocalSaveIntent{TMDBID: 9, Scope: SaveScopeTitle, Mode: SaveModeFollowFavorite, State: SaveIntentActive}

	if !SaveIntentsCover([]LocalSaveIntent{activeTitle}, 7, 5, 5) {
		t.Fatal("title intent must cover an episode it never named")
	}
	if !SaveIntentsCover([]LocalSaveIntent{paused, activeEpisode}, 7, season, episode) {
		t.Fatal("an episode intent must cover its exact coordinate")
	}
	if SaveIntentsCover([]LocalSaveIntent{activeEpisode}, 7, season, episode+1) {
		t.Fatal("an episode intent must not cover a sibling episode")
	}
	if !SaveIntentsCoverTitle([]LocalSaveIntent{paused, activeEpisode}, 7) {
		t.Fatal("one active scoped intent protects the whole title from terminal prune")
	}
	if SaveIntentsCoverTitle([]LocalSaveIntent{paused, follow}, 8) ||
		SaveIntentsCoverTitle([]LocalSaveIntent{paused, follow}, 9) {
		t.Fatal("paused and follow_favorite are not protecting states")
	}
	if SaveIntentProtecting(nil) {
		t.Fatal("a nil row must not be a protecting intent")
	}
}
