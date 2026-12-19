package registry

import (
	"errors"
	"fmt"
	"strings"
)

// Withdrawal scopes. A withdrawal keeps one *work* or one *episode*
// out of the media library. It is deliberately not a title state: the title,
// episode rows, user_state and source rows stay intact, and lifecycle states
// (including Stale/Pruned/missing) never describe it.
const (
	// WithdrawalScopeTitle covers every episode of the work, including seasons
	// and episodes that do not exist yet. It is the only scope a movie can use.
	WithdrawalScopeTitle = "title"
	// WithdrawalScopeEpisode covers exactly one (season, episode) of a work.
	WithdrawalScopeEpisode = "episode"
)

// ValidWithdrawal checks the scope/coordinate shape before a row reaches the
// database. The DDL carries the same CHECK, but a clear Go error is what keeps a
// command from turning an operator typo into a schema constraint message.
func ValidWithdrawal(w *Withdrawal) error {
	if w == nil {
		return errors.New("withdrawal: nil row")
	}
	if w.TMDBID <= 0 {
		return fmt.Errorf("withdrawal: tmdb_id must be > 0, got %d", w.TMDBID)
	}
	switch w.Scope {
	case WithdrawalScopeTitle:
		if w.Season != nil || w.Episode != nil {
			return errors.New("withdrawal: a title-scope marker must not carry season/episode")
		}
	case WithdrawalScopeEpisode:
		if w.Season == nil || w.Episode == nil {
			return errors.New("withdrawal: an episode-scope marker requires both season and episode")
		}
		if *w.Season <= 0 || *w.Episode <= 0 {
			return fmt.Errorf("withdrawal: episode coordinates must be > 0, got S%02dE%02d", *w.Season, *w.Episode)
		}
	default:
		return fmt.Errorf("withdrawal: unknown scope %q (want %s or %s)", w.Scope, WithdrawalScopeTitle, WithdrawalScopeEpisode)
	}
	if w.MediaType != nil {
		mediaType := strings.ToLower(strings.TrimSpace(*w.MediaType))
		if mediaType == "movie" && w.Scope == WithdrawalScopeEpisode {
			return errors.New("withdrawal: a movie requires title scope")
		}
		if mediaType != "" && mediaType != "tv" && mediaType != "movie" {
			return fmt.Errorf("withdrawal: media_type %q must be tv or movie", *w.MediaType)
		}
	}
	return nil
}

// WithdrawalApplies reports whether this marker blocks (tmdbID, season, episode).
// A title marker covers every coordinate of the work; an episode marker only its
// exact (season, episode). Coordinates <= 0 never match an episode marker: an
// episode-scope row is never written for them, and a caller that does not know
// the episode must not treat it as blocked.
func WithdrawalApplies(w *Withdrawal, tmdbID int64, season, episode int) bool {
	if w == nil || w.RestoredAt != nil || w.TMDBID != tmdbID {
		return false
	}
	if w.Scope == WithdrawalScopeTitle {
		return true
	}
	if w.Scope != WithdrawalScopeEpisode || w.Season == nil || w.Episode == nil {
		return false
	}
	return season > 0 && episode > 0 && *w.Season == season && *w.Episode == episode
}

// WithdrawalKey identifies one marker independently of its row id. It is the
// scope key the unique index enforces, used by restore ("remove exactly this
// marker") and by the store's idempotent upsert.
type WithdrawalKey struct {
	TMDBID  int64
	Scope   string
	Season  int // 0 for title scope
	Episode int
}

// Key returns the marker's scope key.
func (w *Withdrawal) Key() WithdrawalKey {
	key := WithdrawalKey{TMDBID: w.TMDBID, Scope: w.Scope}
	if w.Season != nil {
		key.Season = *w.Season
	}
	if w.Episode != nil {
		key.Episode = *w.Episode
	}
	return key
}

// Label renders the marker for reports: "title" or "S01E03".
func (w *Withdrawal) Label() string {
	if w.Scope == WithdrawalScopeTitle {
		return "title"
	}
	if w.Season == nil || w.Episode == nil {
		return "episode"
	}
	return fmt.Sprintf("S%02dE%02d", *w.Season, *w.Episode)
}
