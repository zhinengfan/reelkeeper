package registry

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Local save intents and exclusions are the owner's explicit decisions about
// which coordinates should keep a local copy. user_state.favorited alone
// never grants permission to download.
const (
	SaveScopeTitle   = "title"
	SaveScopeSeason  = "season"
	SaveScopeEpisode = "episode"

	SaveModeOff            = "off"
	SaveModeOn             = "on"
	SaveModeFollowFavorite = "follow_favorite"

	SaveIntentActive   = "active"
	SaveIntentPaused   = "paused"
	SaveIntentCanceled = "canceled"
)

// LocalSaveIntent is one explicit "keep this coordinate locally" decision.
// Season/Episode are nil for a title-scope intent and Episode is nil for a
// season-scope intent.
type LocalSaveIntent struct {
	ID                 int64  `db:"id"`
	TMDBID             int64  `db:"tmdb_id"`
	MediaType          string `db:"media_type"`
	Scope              string `db:"scope"`
	Season             *int   `db:"season"`
	Episode            *int   `db:"episode"`
	Mode               string `db:"mode"`
	TargetQuality      string `db:"target_quality"`
	MinQuality         string `db:"min_quality" json:",omitempty"`
	FavoriteGeneration *int64 `db:"favorite_generation" json:",omitempty"`
	AllowedSeasons     []int  `db:"allowed_seasons" json:",omitempty"`
	EndReason          string `db:"end_reason" json:",omitempty"`
	State              string `db:"state"`
	Revision           int64  `db:"revision"`
	CreatedAt          int64  `db:"created_at"`
	UpdatedAt          int64  `db:"updated_at"`
	CanceledAt         *int64 `db:"canceled_at"`
}

// SaveIntentKey is the identity of one active or paused intent. It mirrors the
// NULL-safe ux_local_save_intent_active index.
type SaveIntentKey struct {
	TMDBID    int64
	MediaType string
	Scope     string
	Season    int
	Episode   int
}

// Key returns the intent's uniqueness key.
func (i *LocalSaveIntent) Key() SaveIntentKey {
	key := SaveIntentKey{TMDBID: i.TMDBID, MediaType: i.MediaType, Scope: i.Scope}
	if i.Season != nil {
		key.Season = *i.Season
	}
	if i.Episode != nil {
		key.Episode = *i.Episode
	}
	return key
}

// ValidSaveIntent checks the coordinate shape and the enumerated values before
// a row reaches the database. The DDL carries the same CHECK constraints.
func ValidSaveIntent(i *LocalSaveIntent) error {
	if i == nil {
		return errors.New("save intent: nil row")
	}
	if i.TMDBID <= 0 {
		return fmt.Errorf("save intent: tmdb_id must be > 0, got %d", i.TMDBID)
	}
	if err := validMediaType(i.MediaType); err != nil {
		return fmt.Errorf("save intent: %w", err)
	}
	switch i.Scope {
	case SaveScopeTitle:
		if i.Season != nil || i.Episode != nil {
			return errors.New("save intent: a title-scope intent must not carry season/episode")
		}
	case SaveScopeSeason:
		if i.Season == nil || *i.Season <= 0 {
			return errors.New("save intent: a season-scope intent requires season > 0")
		}
		if i.Episode != nil {
			return errors.New("save intent: a season-scope intent must not carry episode")
		}
	case SaveScopeEpisode:
		if i.Season == nil || i.Episode == nil {
			return errors.New("save intent: an episode-scope intent requires both season and episode")
		}
		if *i.Season <= 0 || *i.Episode <= 0 {
			return fmt.Errorf("save intent: episode coordinates must be > 0, got S%02dE%02d",
				*i.Season, *i.Episode)
		}
	default:
		return fmt.Errorf("save intent: unknown scope %q", i.Scope)
	}
	if i.MediaType == "movie" && i.Scope != SaveScopeTitle {
		return errors.New("save intent: a movie can only carry a title-scope intent")
	}
	switch i.Mode {
	case SaveModeOff, SaveModeOn, SaveModeFollowFavorite:
	default:
		return fmt.Errorf("save intent: unknown mode %q", i.Mode)
	}
	switch i.State {
	case SaveIntentActive, SaveIntentPaused, SaveIntentCanceled:
	default:
		return fmt.Errorf("save intent: unknown state %q", i.State)
	}
	if i.Revision < 0 {
		return fmt.Errorf("save intent: revision must not be negative, got %d", i.Revision)
	}
	return nil
}

// ValidSaveIntentTransition reports whether an intent may move between states.
// Canceled is history; pausing an already paused intent is not a state change.
func ValidSaveIntentTransition(from, to string) bool {
	if from == SaveIntentActive {
		return to == SaveIntentPaused || to == SaveIntentCanceled
	}
	return from == SaveIntentPaused && to == SaveIntentCanceled
}

// SaveModeEnabled reports whether the mode alone grants manual consent.
func SaveModeEnabled(mode string) bool {
	return mode == SaveModeOn
}

// A temporary sync failure suspends dispatch, not protection. Legacy
// follow_favorite rows have no enrollment and never grant either.
func SaveIntentProtecting(intent *LocalSaveIntent) bool {
	if intent == nil || intent.State != SaveIntentActive || intent.CanceledAt != nil {
		return false
	}
	return SaveModeEnabled(intent.Mode) || (intent.Mode == SaveModeFollowFavorite &&
		intent.Scope == SaveScopeTitle && intent.MediaType == "tv" &&
		intent.FavoriteGeneration != nil && *intent.FavoriteGeneration > 0 && len(intent.AllowedSeasons) > 0)
}

// SaveIntentCovers reports whether a live save intent covers one coordinate.
// Title scope covers the whole work; season scope covers that season; episode
// scope covers exactly one season/episode pair. Missing or zero season/episode
// coordinates do not match a scoped intent, and an unknown scope protects
// nothing.
func SaveIntentCovers(intent *LocalSaveIntent, tmdbID int64, season, episode int) bool {
	return SaveIntentProtecting(intent) && intent.covers(tmdbID, season, episode)
}

// ResolveSaveIntent includes a paused or disabled override. A canceled row
// is history, so it no longer overrides a broader plan.
func ResolveSaveIntent(intents []LocalSaveIntent, mediaType string, tmdbID int64, season, episode int) (LocalSaveIntent, bool) {
	var best LocalSaveIntent
	bestRank := 0
	for _, intent := range intents {
		if intent.MediaType != mediaType || intent.State == SaveIntentCanceled || intent.CanceledAt != nil || !intent.covers(tmdbID, season, episode) {
			continue
		}
		rank := 1 // A manual decision at any scope takes precedence over following.
		if intent.Mode != SaveModeFollowFavorite {
			rank = 2
			switch intent.Scope {
			case SaveScopeEpisode:
				rank = 4
			case SaveScopeSeason:
				rank = 3
			}
		}
		if rank > bestRank || rank == bestRank && intent.ID > best.ID {
			best, bestRank = intent, rank
		}
	}
	return best, bestRank > 0
}

func (intent LocalSaveIntent) covers(tmdbID int64, season, episode int) bool {
	if intent.TMDBID != tmdbID {
		return false
	}
	if intent.Mode == SaveModeFollowFavorite {
		return intent.Scope == SaveScopeTitle && intent.MediaType == "tv" &&
			intent.FavoriteGeneration != nil && *intent.FavoriteGeneration > 0 &&
			season > 0 && episode > 0 && slices.Contains(intent.AllowedSeasons, season)
	}
	switch intent.Scope {
	case SaveScopeTitle:
		return true
	case SaveScopeSeason:
		return season > 0 && intent.Season != nil && *intent.Season == season
	case SaveScopeEpisode:
		return season > 0 && episode > 0 && intent.Season != nil && intent.Episode != nil &&
			*intent.Season == season && *intent.Episode == episode
	default:
		return false
	}
}

// A one-off request from the restricted Agent cannot override a pause or an off decision.
func BlocksAgentRequest(intents []LocalSaveIntent, tmdbID int64, season, episode int) bool {
	intent, found := ResolveSaveIntent(intents, "tv", tmdbID, season, episode)
	return found && !SaveIntentProtecting(&intent)
}

// SaveIntentsCover reports whether any live intent covers the coordinate.
func SaveIntentsCover(intents []LocalSaveIntent, tmdbID int64, season, episode int) bool {
	for i := range intents {
		if SaveIntentCovers(&intents[i], tmdbID, season, episode) {
			return true
		}
	}
	return false
}

// SaveIntentsCoverTitle reports whether the work has a live intent at any
// scope. One protected episode is enough to keep a whole title out of the
// terminal Stale→Pruned transition: a later cleanup could otherwise delete
// that episode's file once the title is Pruned.
func SaveIntentsCoverTitle(intents []LocalSaveIntent, tmdbID int64) bool {
	for i := range intents {
		if SaveIntentProtecting(&intents[i]) && intents[i].TMDBID == tmdbID {
			return true
		}
	}
	return false
}

// LocalSaveExclusion is one "do not auto-save this coordinate" marker. A nil
// season/episode pair covers the whole work; otherwise both identify one
// episode. Restored rows are kept as history and never block.
type LocalSaveExclusion struct {
	ID         int64  `db:"id"`
	TMDBID     int64  `db:"tmdb_id"`
	MediaType  string `db:"media_type"`
	Season     *int   `db:"season"`
	Episode    *int   `db:"episode"`
	Reason     string `db:"reason"`
	CreatedAt  int64  `db:"created_at"`
	RestoredAt *int64 `db:"restored_at"`
}

// ValidSaveExclusion checks the coordinate shape before a row reaches the
// database.
func ValidSaveExclusion(e *LocalSaveExclusion) error {
	if e == nil {
		return errors.New("save exclusion: nil row")
	}
	if e.TMDBID <= 0 {
		return fmt.Errorf("save exclusion: tmdb_id must be > 0, got %d", e.TMDBID)
	}
	if strings.TrimSpace(e.MediaType) != "" {
		if err := validMediaType(e.MediaType); err != nil {
			return fmt.Errorf("save exclusion: %w", err)
		}
	}
	if e.Season == nil && e.Episode == nil {
		return nil
	}
	if e.Season == nil || e.Episode == nil {
		return errors.New("save exclusion: season and episode must both be set or both be nil")
	}
	if *e.Season <= 0 || *e.Episode <= 0 {
		return errors.New("save exclusion: season and episode must be > 0")
	}
	return nil
}

func validMediaType(mediaType string) error {
	switch mediaType {
	case "tv", "movie":
		return nil
	default:
		return fmt.Errorf("media_type %q must be tv or movie", mediaType)
	}
}
