package registry

// TestRegistryColumns checks the db tags and pointer fields against SQLite.

// Title is one work (movie or series), keyed by TMDB ID.
type Title struct {
	// TMDBID is the primary key. It may be negative for titles that are not
	// matched yet; those temporary IDs are replaced once matching succeeds.
	TMDBID     int64    `db:"tmdb_id"`
	MediaType  string   `db:"media_type"` // NOT NULL: "movie" or "tv".
	NameZH     *string  `db:"name_zh"`    // Nullable: some works have no Chinese title.
	NameEN     *string  `db:"name_en"`    // Nullable: some works have no English title.
	Year       *int     `db:"year"`       // Nullable: TMDB may not know the release year.
	Origin     *string  `db:"origin"`     // Nullable: country code (KR / CN / US …) may be unknown.
	Genres     *string  `db:"genres"`     // Nullable: JSON array text; empty is stored as NULL.
	Keywords   *string  `db:"keywords"`   // Nullable: JSON array text; empty is stored as NULL.
	Popularity *float64 `db:"popularity"` // Nullable: TMDB popularity may be missing.
	State      State    `db:"state"`      // NOT NULL: current lifecycle state (see state.go).
	// DiscoveredFrom is nullable because manually inserted titles have no source.
	DiscoveredFrom *string `db:"discovered_from"`
	DiscoveredAt   *int64  `db:"discovered_at"` // Nullable epoch seconds; zero is not a valid time.
	UpdatedAt      *int64  `db:"updated_at"`    // Nullable epoch seconds; zero is not a valid time.
}

// Episode is one episode of a series; the composite key is
// (TMDBID, Season, Episode).
type Episode struct {
	TMDBID  int64   `db:"tmdb_id"` // Part of the primary key.
	Season  int     `db:"season"`  // Part of the primary key.
	Episode int     `db:"episode"` // Part of the primary key.
	Name    *string `db:"name"`    // Nullable: episode titles are often missing.
	// AirDate is the episode's broadcast date as "YYYYMMDD".
	// Nullable: older rows and unaired episodes have no date, and the refresh
	// fills them in later. It is the only persisted date coordinate — playback
	// reads it, never the network.
	AirDate *string `db:"air_date"`
	// RuntimeMinutes is TMDB's episode runtime when supplied. NULL means the
	// metadata source did not provide one; verification then uses min_duration.
	RuntimeMinutes *int   `db:"runtime_minutes"`
	State          *State `db:"state"` // Nullable: episode-level state may be unset.
}

// Source is one candidate location of a title or episode. A title may have
// many sources across kinds and qualities.
type Source struct {
	ID int64 `db:"id"` // Primary key, AUTOINCREMENT.
	// The remaining columns are nullable because an unclassified or
	// season-pack source may omit the title link, episode coordinates, or
	// kind/quality/locator until the adapter fills them in.
	TMDBID    *int64  `db:"tmdb_id"`
	Season    *int    `db:"season"`
	Episode   *int    `db:"episode"`
	Kind      *string `db:"kind"`    // cms | pan | bt
	Quality   *string `db:"quality"` // 2160p / 1080p / 720p
	Locator   *string `db:"locator"`
	Alive     *bool   `db:"alive"`      // SQL default 1; NULL means "not probed yet".
	Priority  *int    `db:"priority"`   // Computed from rules.yaml; NULL before routing.
	CheckedAt *int64  `db:"checked_at"` // Nullable epoch seconds; NULL = never checked.
}

// Artifact is one file written into the media library.
type Artifact struct {
	ID int64 `db:"id"` // Primary key, AUTOINCREMENT.
	// Title coordinates are nullable because the schema does not mark them NOT NULL;
	// a partially written artifact may exist before its title is linked.
	TMDBID  *int64 `db:"tmdb_id"`
	Season  *int   `db:"season"`
	Episode *int   `db:"episode"`
	// Path is nullable; UNIQUE(path) still permits multiple NULLs.
	// Values are NAS-local paths such as /vol2/…/tv/剧名 (年份)/剧名 S01E01.strm.
	Path      *string `db:"path"`
	Kind      *string `db:"kind"`       // strm | mp4
	WrittenAt *int64  `db:"written_at"` // Nullable epoch seconds.
	Scanned   *bool   `db:"scanned"`    // SQL default 0; NULL means "scan state unknown".
	// VerifiedAt is the epoch second of the last successful write-time
	// structural check (L1: the episode playlist parsed as HLS). NULL
	// means "never verified", which is not the same as "verified long ago":
	// the TTL criterion in `rk doctor` ages a NULL from WrittenAt instead. It is a
	// fact with an expiry, not a one-off optimistic flag.
	VerifiedAt *int64 `db:"verified_at"`
	// TaskID, Format and Bytes are write provenance: which task wrote the
	// artifact, its format and its size. NULL = that fact is not recorded for
	// this artifact (the write did not record it). They stay out of the artifact
	// JSON contracts until a later change exposes them deliberately.
	TaskID *int64  `db:"task_id" json:"-"`
	Format *string `db:"format" json:"-"`
	Bytes  *int64  `db:"bytes" json:"-"`
}

// Withdrawal is one persisted "keep this work/episode out of the library"
// decision. See withdrawal.go for scope semantics; the executable
// DDL lives in internal/store/schema.go.
type Withdrawal struct {
	ID        int64   `db:"id"`
	TMDBID    int64   `db:"tmdb_id"`
	MediaType *string `db:"media_type"`
	Scope     string  `db:"scope"`
	Season    *int    `db:"season"`
	Episode   *int    `db:"episode"`
	// IntentID is the plan intent that created the row. NULL means the
	// row was written by a non-plan caller (tests/admin); a plan can then only use
	// it by matching the approved active-marker id.
	IntentID  *string `db:"intent_id"`
	Note      *string `db:"note"`
	CreatedAt int64   `db:"created_at"`
	UpdatedAt int64   `db:"updated_at"`
	// RestoredAt is NULL while the marker is active; a timestamp means the
	// operator restored it. Restored rows are history: they do not block writes,
	// and they make an old plan's intent stale.
	RestoredAt *int64 `db:"restored_at"`
}

// UserState is per-title watch state synced from 飞牛影视.
type UserState struct {
	TMDBID    int64  `db:"tmdb_id"`    // Primary key.
	Favorited *bool  `db:"favorited"`  // SQL default 0; NULL means "unknown".
	WatchedTo *int   `db:"watched_to"` // Nullable: 0 and NULL differ (never vs unknown).
	LastSeen  *int64 `db:"last_seen"`  // Nullable epoch seconds.
}

// DecisionQueue is a pending decision for AI or a human to resolve.
type DecisionQueue struct {
	ID int64 `db:"id"` // Primary key, AUTOINCREMENT.
	// Kind is nullable because the schema does not declare NOT NULL; new producers
	// should always set match_ambiguous | no_source | scan_failed | download_stuck.
	Kind      *string `db:"kind"`
	Payload   *string `db:"payload"`    // Nullable JSON: candidates, original filename, error.
	CreatedAt *int64  `db:"created_at"` // Nullable epoch seconds.
	// ResolvedAt is NULL while the item is pending; Resolution is NULL until resolved.
	ResolvedAt *int64  `db:"resolved_at"`
	Resolution *string `db:"resolution"`
}

// Event is one entry of the append-only event stream.
type Event struct {
	ID      int64   `db:"id"`      // Primary key, AUTOINCREMENT.
	At      *int64  `db:"at"`      // Nullable epoch seconds.
	Topic   *string `db:"topic"`   // Nullable: title.available / episode.materialized / source.probe …
	Payload *string `db:"payload"` // Nullable JSON body.
}

// Alias maps a raw title (from a CMS or torrent) to a TMDB ID.
type Alias struct {
	Raw    string  `db:"raw"`     // Primary key: the original title text.
	TMDBID *int64  `db:"tmdb_id"` // Nullable: an alias may be recorded before it is matched.
	Note   *string `db:"note"`    // Nullable: why the alias exists.
}
