package registry

import (
	"reflect"
	"slices"
	"strings"
)

// FavoriteAccount identifies the signed-in subject independently of any token.
type FavoriteAccount struct {
	ServerID  string `json:"server_id"`
	SubjectID string `json:"subject_id"`
}

func (a FavoriteAccount) Valid() bool {
	for _, id := range []string{a.ServerID, a.SubjectID} {
		if id == "" || len(id) > 256 || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/\\?#\r\n\x00") {
			return false
		}
	}
	return true
}

// FavoritePolicy binds consent to an account. Without a separate minimum,
// the legacy target is also the hard floor.
type FavoritePolicy struct {
	Seasons       []int    `json:"seasons"`
	FutureSeasons bool     `json:"future_seasons"`
	Kinds         []string `json:"kinds"`
	TargetQuality string   `json:"target_quality"`
	MinQuality    string   `json:"min_quality"`
	AllowPack     bool     `json:"allow_pack"`
}

func (p FavoritePolicy) SameScope(other FavoritePolicy) bool {
	if p.MinQuality != "" {
		p.TargetQuality = other.TargetQuality
	}
	return reflect.DeepEqual(p, other)
}

type FavoriteEnrollment struct {
	Account FavoriteAccount `json:"account"`
	Policy  FavoritePolicy  `json:"policy"`
}

type FavoriteEntry struct {
	EntryID   string
	MediaType string
	TMDBID    int64
	Name      string
}

// Complete requires positive evidence of the end of the list, even for zero
// entries. A play response can never supply this evidence.
type FavoriteSnapshot struct {
	Account  FavoriteAccount
	Entries  []FavoriteEntry
	Complete bool
	Total    int
}

type FavoriteVersion struct {
	Generation int64 `json:"generation"`
	Revision   int64 `json:"revision"`
}

type FavoriteSync struct {
	// First verified revision of the current, unchanged membership in this process.
	TrustedSince int64          `db:"-" json:"-"`
	Generation   int64          `db:"generation"`
	ServerID     string         `db:"server_id"`
	SubjectID    string         `db:"subject_id"`
	Policy       FavoritePolicy `db:"policy"`
	Revision     int64          `db:"revision"`
	Completed    int64          `db:"completed"`
	Reason       string         `db:"reason"`
	LastAttempt  int64          `db:"last_attempt"`
	LastSuccess  int64          `db:"last_success"`
	ClosedAt     *int64         `db:"closed_at"`
}

func (s FavoriteSync) Version() FavoriteVersion {
	return FavoriteVersion{Generation: s.Generation, Revision: s.Revision}
}

const (
	FavoriteIgnored    = "ignored"
	FavoriteAuthorized = "authorized"
	FavoriteManual     = "manual"
)

// A member can be authorized before it can be matched. A match alone
// never changes the disposition of an old favorite.
type FavoriteMember struct {
	Generation     int64  `db:"generation" json:"generation"`
	EntryID        string `db:"entry_id" json:"entry_id"`
	MediaType      string `db:"media_type" json:"media_type"`
	TMDBID         int64  `db:"tmdb_id" json:"tmdb_id"`
	Name           string `db:"name" json:"name"`
	MatchedID      int64  `db:"matched_id" json:"matched_id"`
	Disposition    string `db:"disposition" json:"disposition"`
	InitialSeasons []int  `db:"initial_seasons" json:"initial_seasons,omitempty"`
	Reason         string `db:"reason" json:"reason,omitempty"`
}

func (m FavoriteMember) CanMatch() bool {
	return m.MediaType == "tv" && m.TMDBID == 0 && m.MatchedID == 0 &&
		(m.Disposition == FavoriteIgnored || m.Disposition == FavoriteAuthorized)
}

func (m FavoriteMember) Matched() bool {
	return m.MatchedID > 0 && m.Reason != "favorite_unregistered"
}

func (m FavoriteMember) CanTakeover() bool {
	return m.Disposition == FavoriteIgnored && m.MediaType == "tv" && m.Matched()
}

type ArtifactRetention struct {
	ArtifactID int64 `db:"artifact_id"`
	IntentID   int64 `db:"intent_id"`
}

type EpisodeKey struct {
	MediaType string
	TMDBID    int64
	Season    int
	Episode   int
}

// SaveDecision covers registry permissions only. Callers must also enforce
// the effective route, scheduler, release date and local file checks.
type SaveDecision struct {
	Authorization JobAuthorization
	Intent        LocalSaveIntent
	Favorite      *FavoritePolicy
	Reason        string
}

func (d SaveDecision) AllowsKind(kind string) bool {
	return d.Authorization != "" && d.Reason == "" && kind != "" &&
		(d.Favorite == nil || slices.Contains(d.Favorite.Kinds, kind))
}
