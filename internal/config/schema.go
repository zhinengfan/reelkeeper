// Package config defines the four YAML documents that drive ReelKeeper:
// sources, rules, corrections, and hooks.
package config

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Sources is the sources.yaml document: the pluggable content sources.
type Sources struct {
	Services `yaml:",inline"`
	CMS      []CMSSource `yaml:"cms"`
	Pan      []PanSource `yaml:"pan"`
	BT       []BTSource  `yaml:"bt"`
	// Discover is the automatic discovery plan used by `rk auto --discover` and
	// the `rk serve` timer. Absent/empty = keep the built-in order.
	Discover []DiscoverSource `yaml:"discover"`
	FNTv     FNTVConfig       `yaml:"fntv"`
	// Playback is the `playback:` block: how a playback request aggregates the
	// enabled CMS sites, which budgets apply, and how lines are preferred
	// It is optional; an absent block keeps the documented defaults.
	Playback PlaybackRules `yaml:"playback"`
	// Transfer is the `transfer:` block: the external service that turns a PanSou
	// share link into files under the rclone mount. Absent = no
	// handoff: pan sources whose locator is still a share link cannot be landed.
	Transfer TransferRules `yaml:"transfer"`
}

// DiscoverSource is one row of the `discover:` section: a source plus the
// parameters its Pull receives. Rows run in document order.
//
// The fields mirror discover.Options one-for-one; every field is passed to every
// source, and each source reads what it understands (Options is deliberately
// shared, see internal/discover/discover.go). Site is the only field that adds
// wiring: source: cms references one cms[].key of the same document.
type DiscoverSource struct {
	Source string `yaml:"source"` // douban | tmdb | bangumi | mikan | cms
	Site   string `yaml:"site"`   // cms[].key; required for source: cms, rejected otherwise
	Region string `yaml:"region"` // tmdb: origin country filter (e.g. KR); empty = trending
	Class  string `yaml:"class"`  // cms: category id or name; tmdb/douban: media-type override
	Tag    string `yaml:"tag"`    // douban: list tag; bangumi: rank | calendar
	Limit  int    `yaml:"limit"`  // desired candidates; 0 = 20
}

// discoverFieldNames lists the YAML keys DiscoverSource accepts, in struct
// order. It is derived from the tags instead of hard-coded, so
// adding a field cannot make the unknown-field diagnostic go stale.
func discoverFieldNames() []string {
	typ := reflect.TypeOf(DiscoverSource{})
	names := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		tag := strings.Split(typ.Field(i).Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		names = append(names, tag)
	}
	return names
}

// CMSSource is one AppleCMS-compatible site.
//
// One stable key can carry several API endpoints: the site's original API
// (`api` + `referer`, or the first `endpoints[]` row) plus mirrors of the same
// site. `endpoints` is ordered and each row carries its own Referer, so a
// blocked primary can be followed by a mirror.
type CMSSource struct {
	Key     string `yaml:"key"`     // Stable ID used by routing and events.
	Name    string `yaml:"name"`    // Display name.
	API     string `yaml:"api"`     // AppleCMS JSON API base URL (the site's original endpoint).
	Referer string `yaml:"referer"` // Referer required by that API.
	Alive   bool   `yaml:"alive"`   // Operator switch; false disables the site.
	// Endpoints is the ordered mirror list after api (when both are present).
	// Empty = one endpoint from api/referer.
	Endpoints []CMSEndpoint `yaml:"endpoints"`
	// APIPolicy optionally adds a site-wide admission gate. Empty policies keep
	// the physical endpoint quotas, independent of the site key.
	APIPolicy CMSAPIPolicy `yaml:"api_policy"`
}

// CMSAPIRate is one purpose's token-bucket and in-flight limit. All API
// endpoints of a site share this policy when the purpose matches.
type CMSAPIRate struct {
	Burst          int           `yaml:"burst"`
	RefillInterval time.Duration `yaml:"refill_interval"`
	MaxInFlight    int           `yaml:"max_in_flight"`
}

func (r *CMSAPIRate) UnmarshalYAML(node *yaml.Node) error {
	type rate CMSAPIRate
	if err := node.Decode((*rate)(r)); err != nil {
		return err
	}
	if r.Burst <= 0 || r.RefillInterval <= 0 || r.MaxInFlight <= 0 {
		return fmt.Errorf("cms api_policy at line %d requires burst > 0, refill_interval > 0 and max_in_flight > 0", node.Line)
	}
	return nil
}

// CMSAPIPolicy separates interactive playback from background CMS traffic.
type CMSAPIPolicy struct {
	Playback   CMSAPIRate `yaml:"playback"`
	Background CMSAPIRate `yaml:"background"`
}

// CMSEndpoint is one API address of a CMS site.
type CMSEndpoint struct {
	API      string `yaml:"api"`       // AppleCMS JSON API base URL.
	Referer  string `yaml:"referer"`   // This endpoint's real site domain.
	SharedID bool   `yaml:"shared_id"` // Asserts the same vod_id space as the site key.
}

// EndpointList returns the effective ordered endpoint list: api (when set)
// first, then endpoints[] in document order.
//
// The first endpoint is the site's identity baseline and always counts as
// sharing the key's vod_id space — it defines it. Additional endpoints are
// mirrors for search; they may serve a persisted locator's detail request only
// when the operator confirmed the ID space with `shared_id: true`.
func (s CMSSource) EndpointList() []CMSEndpoint {
	endpoints := make([]CMSEndpoint, 0, 1+len(s.Endpoints))
	if api := strings.TrimSpace(s.API); api != "" {
		endpoints = append(endpoints, CMSEndpoint{
			API:      api,
			Referer:  strings.TrimSpace(s.Referer),
			SharedID: true,
		})
	}
	for _, endpoint := range s.Endpoints {
		endpoint.API = strings.TrimSpace(endpoint.API)
		endpoint.Referer = strings.TrimSpace(endpoint.Referer)
		endpoints = append(endpoints, endpoint)
	}
	if len(endpoints) > 0 {
		endpoints[0].SharedID = true
	}
	return endpoints
}

// TransferRules is the `transfer:` section: how a pan share identity becomes a
// readable directory under the rclone mount.
//
// Only the external task service is configurable here; the mount itself is
// pan[].mount_root. The save_root → mount_subdir pair is the one mapping
// ReelKeeper cannot discover (a cloud-side directory and 飞牛's rclone view of
// it), so the operator states it and the handoff verifies it by reading the
// mount on every transfer.
type TransferRules struct {
	QAS QASTransferConfig `yaml:"qas"`
}

// QASTransferConfig is the quark-auto-save channel.
//
// The token never appears in YAML: TokenEnv names an environment variable, the
// same pattern as bt[].apikey_env. That keeps a token out of the data directory
// (and out of backups) while still being configuration.
type QASTransferConfig struct {
	// Base is the QAS web root, e.g. http://qas:5005. Empty = the channel
	// is not configured.
	Base string `yaml:"base"`
	// TokenEnv is the environment variable holding the QAS API token.
	TokenEnv string `yaml:"token_env"`
	// SaveRoot is the cloud-side directory our tasks save into, e.g. /rk.
	SaveRoot string `yaml:"save_root"`
	// MountSubdir is the directory inside pan[].mount_root that mirrors SaveRoot
	// (e.g. rk for /rk). Empty = the mount root mirrors the drive root.
	MountSubdir string `yaml:"mount_subdir"`
	// TaskPrefix namespaces the tasks this adapter creates and is the deletion
	// guard (an operator's own task is never removed). Default rk.
	TaskPrefix string `yaml:"task_prefix"`
}

// Configured reports whether the QAS transfer channel was asked for at all.
func (q QASTransferConfig) Configured() bool {
	return strings.TrimSpace(q.Base) != ""
}

// Validate rejects a half-configured transfer channel. A base URL without a save
// root (or the reverse) would assemble a handoff that cannot map a transfer onto
// the mount, which is exactly the kind of silent half-wiring the other channels
// reject at load time.
func (q QASTransferConfig) Validate() error {
	base := strings.TrimSpace(q.Base)
	saveRoot := strings.TrimSpace(q.SaveRoot)
	if base == "" && saveRoot == "" {
		return nil
	}
	if base == "" {
		return fmt.Errorf("transfer.qas.save_root is set but transfer.qas.base is empty")
	}
	if err := validateHTTPURL(base); err != nil {
		return fmt.Errorf("transfer.qas.base %q: %w", base, err)
	}
	if saveRoot == "" {
		return fmt.Errorf("transfer.qas.base is set but transfer.qas.save_root is empty")
	}
	if !strings.HasPrefix(saveRoot, "/") {
		return fmt.Errorf("transfer.qas.save_root %q must be an absolute cloud path", saveRoot)
	}
	if subdir := strings.TrimSpace(q.MountSubdir); subdir != "" {
		if strings.HasPrefix(subdir, "/") || slices.Contains(strings.Split(subdir, "/"), "..") {
			return fmt.Errorf("transfer.qas.mount_subdir %q must be a relative path inside the mount", subdir)
		}
	}
	if prefix := strings.TrimSpace(q.TaskPrefix); prefix != "" {
		if strings.ContainsAny(prefix, " /\\") {
			return fmt.Errorf("transfer.qas.task_prefix %q must not contain spaces or slashes", prefix)
		}
	}
	return nil
}

// PanSource is one cloud-drive provider, mounted locally by rclone.
//
// internal/source/pan parses this section itself (it also needs Base), so keep
// Site in internal/source/pan/sites.go in sync.
type PanSource struct {
	Key       string `yaml:"key"`        // Stable ID used by routing.
	Provider  string `yaml:"provider"`   // quark / aliyun / …
	MountRoot string `yaml:"mount_root"` // Local rclone mount root, e.g. /mnt/example-drive.
}

// BTSource is one indexer/downloader pair.
type BTSource struct {
	Key        string       `yaml:"key"`
	URL        string       `yaml:"url"`        // Indexer base URL (Prowlarr).
	APIKeyEnv  string       `yaml:"apikey_env"` // Env var holding the indexer API key.
	Downloader BTDownloader `yaml:"downloader"`
}

// BTDownloader is the torrent client that receives selected releases.
//
// Kind, Category and SavePath must be explicit for the download executor: qB
// reconciliation matches on instance + infohash + expected path/category, so a
// guessed value would either adopt a foreign task or lose a managed one.
type BTDownloader struct {
	Kind        string `yaml:"kind"`         // qbittorrent (explicit, required by the executor)
	URL         string `yaml:"url"`          // Client base URL.
	UsernameEnv string `yaml:"username_env"` // Env var holding the username.
	PasswordEnv string `yaml:"password_env"` // Env var holding the password.
	SavePath    string `yaml:"save_path"`    // Download directory on the client.
	Category    string `yaml:"category"`     // qB category/label used for exact reconciliation.
}

// FNTVConfig points at 飞牛影视, the only front end.
type FNTVConfig struct {
	Credential       string `yaml:"credential_ref,omitempty" json:"-"`
	Base             string `yaml:"base"`            // 飞牛 API base URL.
	TVLibraryGUID    string `yaml:"tv_library_guid"` // Accepted for configuration compatibility only.
	StrmZeroModeRoot string `yaml:"strm_zero_mode_root"`
	MediaRoot        string `yaml:"media_root"` // NAS-local media library root; never a CIFS path.

	// SyncUserState is the `rk serve` timer's per-round favorites/progress sync
	// Absent = DefaultSyncUserState (on). Explicit false = the timer
	// never calls 飞牛: the operator keeps local file writing only, and user_state
	// is refreshed solely by the explicit `rk library sync`. It lives here, next
	// to base, because it governs whether this API is touched at all — it is
	// a connectivity decision, not a matching/routing policy (rules.yaml).
	SyncUserState *bool `yaml:"sync_user_state"`
}

// DefaultSyncUserState is on: user_state is only useful when it is refreshed
// automatically — with the table empty, favorited is always false and
// watched_to always null, so "only download what is favorited" and
// "watched → Watching" can never fire.
const DefaultSyncUserState = true

// SyncUserStateEnabled reports whether the `rk serve` timer syncs 飞牛 each
// round. A document that never mentions the key keeps the default (on).
// PlaybackSettings returns the effective playback policy: the document's
// `playback:` block with every unset field filled from the defaults above.
func (s *Sources) PlaybackSettings() PlaybackRules {
	if s == nil {
		return PlaybackRules{}.WithDefaults()
	}
	return s.Playback.WithDefaults()
}

// WithDefaults fills every unset field with its documented default and returns
// the effective policy. It never mutates the receiver, so callers can compare
// the operator's document with what the server actually uses.
func (p PlaybackRules) WithDefaults() PlaybackRules {
	out := p
	if out.Budget <= 0 {
		out.Budget = DefaultPlaybackBudget
	}
	if out.SearchTimeout <= 0 {
		out.SearchTimeout = DefaultPlaybackSearchTimeout
	}
	if out.RequestTimeout <= 0 {
		out.RequestTimeout = DefaultPlaybackRequestTimeout
	}
	if out.CMSConcurrency <= 0 {
		out.CMSConcurrency = DefaultPlaybackConcurrency
	}
	if out.MediaConcurrency <= 0 {
		out.MediaConcurrency = DefaultPlaybackConcurrency
	}
	if out.MaxCandidates <= 0 {
		out.MaxCandidates = DefaultPlaybackMaxCandidates
	}
	if out.SampleBytes <= 0 {
		out.SampleBytes = DefaultPlaybackSampleBytes
	}
	if out.SampleBytes < MinPlaybackSampleBytes {
		// Programmatic callers (and an older document fed through WithDefaults)
		// cannot make every probe end before the media-segment floor: that would
		// silently turn measurement off. A YAML document is rejected loudly by
		// Validate instead.
		out.SampleBytes = MinPlaybackSampleBytes
	}
	if out.CacheTTL == nil {
		ttl := DefaultPlaybackCacheTTL
		out.CacheTTL = &ttl
	}
	if out.FailureTTL == nil {
		ttl := DefaultPlaybackFailureTTL
		out.FailureTTL = &ttl
	}
	if out.SegmentAttempts <= 0 {
		out.SegmentAttempts = DefaultPlaybackSegmentAttempts
	}
	if out.TargetThroughputKBps <= 0 {
		out.TargetThroughputKBps = DefaultPlaybackTargetThroughputKBps
	}
	if out.TargetTTFB <= 0 {
		out.TargetTTFB = DefaultPlaybackTargetTTFB
	}
	if out.Weights == (PlaybackWeights{}) {
		out.Weights = PlaybackWeights{Throughput: 1, TTFB: 1, Health: 1}
	}
	if len(out.QualityKeywords) == 0 {
		out.QualityKeywords = append([]string(nil), DefaultPlaybackQualityKeywords...)
	}
	if out.QualityWeight <= 0 {
		out.QualityWeight = DefaultPlaybackQualityWeight
	}
	return out
}

// PositionalOrDefault reports whether unlabeled lines may be located by
// position.
func (p PlaybackRules) PositionalOrDefault() bool {
	if p.PositionalFallback == nil {
		return DefaultPlaybackPositionalFallback
	}
	return *p.PositionalFallback
}

// EffectiveCacheTTL and EffectiveFailureTTL resolve the pointer fields without
// forcing callers to know about the defaults.
func (p PlaybackRules) EffectiveCacheTTL() time.Duration {
	if p.CacheTTL == nil {
		return DefaultPlaybackCacheTTL
	}
	return *p.CacheTTL
}

func (p PlaybackRules) EffectiveFailureTTL() time.Duration {
	if p.FailureTTL == nil {
		return DefaultPlaybackFailureTTL
	}
	return *p.FailureTTL
}

// Validate rejects a policy that would make playback unbounded or negative.
// It runs from LoadSources and `rk rules validate`, so a typo is loud at
// start-up instead of turning into a request that never ends.
func (p PlaybackRules) Validate() error {
	for _, field := range []struct {
		name  string
		value time.Duration
	}{
		{"budget", p.Budget},
		{"search_timeout", p.SearchTimeout},
		{"request_timeout", p.RequestTimeout},
		{"target_ttfb", p.TargetTTFB},
	} {
		if field.value < 0 {
			return fmt.Errorf("playback.%s %s must be >= 0", field.name, field.value)
		}
	}
	if p.CacheTTL != nil && *p.CacheTTL < 0 {
		return fmt.Errorf("playback.cache_ttl %s must be >= 0", *p.CacheTTL)
	}
	if p.FailureTTL != nil && *p.FailureTTL < 0 {
		return fmt.Errorf("playback.failure_ttl %s must be >= 0", *p.FailureTTL)
	}
	if p.CMSConcurrency < 0 {
		return fmt.Errorf("playback.cms_concurrency %d must be >= 0", p.CMSConcurrency)
	}
	if p.MediaConcurrency < 0 {
		return fmt.Errorf("playback.media_concurrency %d must be >= 0", p.MediaConcurrency)
	}
	if p.MaxCandidates < 0 {
		return fmt.Errorf("playback.max_candidates %d must be >= 0", p.MaxCandidates)
	}
	if p.SampleBytes < 0 {
		return fmt.Errorf("playback.sample_bytes %d must be >= 0", p.SampleBytes)
	}
	if p.SampleBytes > 0 && p.SampleBytes < MinPlaybackSampleBytes {
		return fmt.Errorf("playback.sample_bytes %d is below the %d-byte floor "+
			"(a smaller sample cannot prove the body is a media segment, so every line "+
			"would become unmeasured); leave it unset for %d or use >= %d",
			p.SampleBytes, MinPlaybackSampleBytes, DefaultPlaybackSampleBytes, MinPlaybackSampleBytes)
	}
	if p.SegmentAttempts < 0 {
		return fmt.Errorf("playback.segment_attempts %d must be >= 0", p.SegmentAttempts)
	}
	if p.MinThroughputKBps < 0 {
		return fmt.Errorf("playback.min_throughput_kbps %d must be >= 0", p.MinThroughputKBps)
	}
	if p.TargetThroughputKBps < 0 {
		return fmt.Errorf("playback.target_throughput_kbps %d must be >= 0", p.TargetThroughputKBps)
	}
	for _, field := range []struct {
		name  string
		value float64
	}{
		{"quality_weight", p.QualityWeight},
		{"weights.throughput", p.Weights.Throughput},
		{"weights.ttfb", p.Weights.TTFB},
		{"weights.health", p.Weights.Health},
	} {
		if field.value < 0 || math.IsNaN(field.value) || math.IsInf(field.value, 0) {
			return fmt.Errorf("playback.%s %v must be finite and >= 0", field.name, field.value)
		}
	}
	return nil
}

func (s *Sources) SyncUserStateEnabled() bool {
	if s == nil || s.FNTv.SyncUserState == nil {
		return DefaultSyncUserState
	}
	return *s.FNTv.SyncUserState
}

// PlaybackRules is the sources.yaml `playback:` block. It governs one
// playback request: how many sites are searched and lines probed concurrently,
// how long the request may take, how much traffic the first-segment sample may
// use, how long selection facts are trusted, and which signals pick the line.
//
// It lives in sources.yaml rather than in a new document because every knob here
// describes how to talk to the configured CMS sites — the same scope as cms[]
// and their alive switch. Zero values mean "use the built-in default", except
// for the pointer fields, where an explicit false/0 is a meaningful choice.
type PlaybackRules struct {
	// ServeURL is the player-reachable base URL written into strm files.
	ServeURL string `yaml:"serve_url"`

	// Budget bounds one whole playback attempt (search → match → locate →
	// probe → choose). When it expires, the request answers with the candidates
	// that finished; it never waits for the slowest site.
	Budget time.Duration `yaml:"budget"`
	// SearchTimeout bounds one CMS search request.
	SearchTimeout time.Duration `yaml:"search_timeout"`
	// RequestTimeout bounds one playlist/segment/key fetch during probing.
	RequestTimeout time.Duration `yaml:"request_timeout"`
	// CMSConcurrency bounds concurrent CMS searches. MediaConcurrency
	// independently bounds playlist/first-segment probes; media CDN traffic never
	// waits for the CMS admission gate.
	CMSConcurrency   int `yaml:"cms_concurrency"`
	MediaConcurrency int `yaml:"media_concurrency"`
	// MaxCandidates caps the initial lines measured and the lines measured
	// per sibling endpoint when media fails before playback.
	MaxCandidates int `yaml:"max_candidates"`
	// SampleBytes is how much of the first segment is read to estimate
	// throughput. It is a hard cap on the traffic a probe causes.
	SampleBytes int64 `yaml:"sample_bytes"`
	// MinThroughputKBps is a hard gate on measured throughput. 0 = no gate.
	// An unmeasured line is never rejected by it (unknown is not a failure).
	MinThroughputKBps int `yaml:"min_throughput_kbps"`
	// CacheTTL is how long a successful selection (site+line+URL) is reused.
	// nil = DefaultPlaybackCacheTTL; an explicit 0 disables the cache.
	CacheTTL *time.Duration `yaml:"cache_ttl"`
	// FailureTTL is how long a failed probe/segment stays a demotion signal.
	// nil = DefaultPlaybackFailureTTL; an explicit 0 disables the memory.
	FailureTTL *time.Duration `yaml:"failure_ttl"`
	// SegmentAttempts is the bounded retry count for one segment fetch. Retries
	// reuse the same upstream URL: an HLS segment from another site is not a
	// substitute for the requested one.
	SegmentAttempts int `yaml:"segment_attempts"`
	// PositionalFallback allows locating an episode by its position inside a
	// line, but only where the label leaves nothing to guess: a single entry whose
	// label declares exactly that one episode (第05-05集 / 全1集), see
	// cms.OrderContract. Absent = true. It never applies to a line with any episode
	// number, air date, range or unreadable name, and an equal entry count is not
	// enough for several entries (a three-entry list can be 1,2,3 or 3,2,1).
	//
	// vod_remarks is not order evidence ("更新至20集" also describes a line that
	// returned only the newest three), a list shorter than a declared span is not
	// its prefix, and URL naming is no evidence at all.
	//
	// All three resolution paths share the decision: the stable /hls?tmdb= entry,
	// the write-time L1 check.
	PositionalFallback *bool `yaml:"positional_fallback"`

	// TargetThroughputKBps normalizes measured throughput into the [0,1] score
	// component. TargetTTFB does the same for first-byte time.
	TargetThroughputKBps int           `yaml:"target_throughput_kbps"`
	TargetTTFB           time.Duration `yaml:"target_ttfb"`

	// Weights combine the three measured signals. They are relative, not
	// percentages, and every choice is reported with the numbers behind it.
	Weights PlaybackWeights `yaml:"weights"`
	// PreferSites is a tie-breaker: listed sites win over unlisted ones, earlier
	// entries over later ones. It never overrides a hard filter or a failed
	// probe.
	PreferSites []string `yaml:"prefer_sites"`
	// QualityKeywords / QualityWeight add a small preference when a line or
	// episode name advertises the keyword (4K / 1080P / 蓝光). It is a
	// preference, not a claim about the actual bitrate.
	QualityKeywords []string `yaml:"quality_keywords"`
	QualityWeight   float64  `yaml:"quality_weight"`
}

// PlaybackWeights is `playback.weights`: relative importance of the measured
// throughput, the first-byte time, and the recent-failure memory.
type PlaybackWeights struct {
	Throughput float64 `yaml:"throughput"`
	TTFB       float64 `yaml:"ttfb"`
	Health     float64 `yaml:"health"`
}

// Playback defaults. They are deliberately conservative: one playback
// request may touch every enabled site, so the budgets bound both latency and
// traffic instead of trusting the network.
const (
	// DefaultPlaybackBudget is the whole-attempt ceiling. Production /hls TTFB
	// measured ~1.7s; 8s leaves room for one slow site without a black screen.
	DefaultPlaybackBudget = 8 * time.Second
	// DefaultPlaybackSearchTimeout bounds one CMS search.
	DefaultPlaybackSearchTimeout = 5 * time.Second
	// DefaultPlaybackRequestTimeout bounds one probe fetch.
	DefaultPlaybackRequestTimeout = 4 * time.Second
	// DefaultPlaybackConcurrency keeps a single play request from hammering sites.
	DefaultPlaybackConcurrency = 4
	// DefaultPlaybackMaxCandidates bounds how many lines are measured.
	DefaultPlaybackMaxCandidates = 12
	// DefaultPlaybackSampleBytes is 256 KiB: enough to measure throughput, small
	// enough that one probe is not a download.
	DefaultPlaybackSampleBytes int64 = 256 << 10
	// MinPlaybackSampleBytes is the smallest sample that can still prove a body is
	// a media segment (internal/play's sample floor uses the same constant).
	//
	// It is enforced in two places on purpose: Validate rejects a YAML document
	// that asks for less (loud, with the accepted range), while WithDefaults
	// raises a smaller value supplied programmatically (tests, future callers) so
	// no code path can silently turn every line into "unmeasured" and disable the
	// min_throughput_kbps gate. Operators get an error; library callers get the
	// floor.
	MinPlaybackSampleBytes int64 = 1024
	// DefaultPlaybackMinThroughputKBps is no gate by default.
	DefaultPlaybackMinThroughputKBps = 0
	// DefaultPlaybackCacheTTL keeps a working selection for one minute. CMS
	// playlist URLs do expire, so a cached selection is always re-fetched before
	// it is served; the TTL only decides how long the cached choice is preferred.
	DefaultPlaybackCacheTTL = 60 * time.Second
	// DefaultPlaybackFailureTTL keeps a failed probe as a demotion signal for a
	// minute. Long enough to steer the next click, short enough not to
	// permanently suppress a line after one bad sample.
	DefaultPlaybackFailureTTL = 60 * time.Second
	// DefaultPlaybackSegmentAttempts is the bounded same-URL retry count.
	DefaultPlaybackSegmentAttempts = 2
	// DefaultPlaybackPositionalFallback trusts in-line position only when a line
	// carries no episode numbers at all.
	DefaultPlaybackPositionalFallback = true
	// DefaultPlaybackTargetThroughputKBps is the throughput that earns full
	// marks.
	DefaultPlaybackTargetThroughputKBps = 2000
	// DefaultPlaybackTargetTTFB is the first-byte time that earns full marks.
	DefaultPlaybackTargetTTFB = 500 * time.Millisecond
	// DefaultPlaybackQualityWeight is the small bonus for a quality keyword.
	DefaultPlaybackQualityWeight = 0.15
)

// DefaultPlaybackQualityKeywords are the strings that mark a better line in CMS
// line/episode names. They are matched case-insensitively as substrings.
var DefaultPlaybackQualityKeywords = []string{"4k", "2160p", "1080p", "蓝光"}

// Rules is the rules.yaml document: matching weights, routing, and lifecycle
// thresholds. Rules live in YAML, not in the database.
type Rules struct {
	Match     MatchRules     `yaml:"match"`
	Routing   []RoutingRule  `yaml:"routing"`
	Lifecycle LifecycleRules `yaml:"lifecycle"`
	// Limits is the safety-net block. internal/rules ignores it (it
	// does not use KnownFields), so the runtime reads it through LoadRules.
	Limits LimitRules `yaml:"limits"`
	// Verify configures the write-time structural check (L1) and the
	// freshness TTL of the resulting `verified_at` fact.
	Verify VerifyRules `yaml:"verify"`
}

// LimitRules is the rules.yaml `limits:` block: hard caps that apply to every
// title regardless of which source supplied its episode count.
//
// It lives in rules.yaml next to the other operator knobs so a deployment has
// one policy file. The block is optional, but "optional" no longer means "no
// safety net": LoadRules fills the defaults below, so a rules.yaml
// that never copied the block still caps a title at 60 episodes. Only an
// explicit 0 turns the cap off.
type LimitRules struct {
	// MaxEpisodesPerTitle is the one remaining hard ceiling: any expansion of a
	// title must stay within it, counted in first-season episodes. The first N
	// episodes in (season, episode)
	// order land; the rest are recorded as missing and reported, but the title
	// is never failed. Absent = DefaultMaxEpisodesPerTitle; 0 = unlimited
	// (explicit opt-out).
	MaxEpisodesPerTitle int `yaml:"max_episodes_per_title"`

	// Explicit records which keys rules.yaml actually named. LoadRules fills it
	// from the document; the startup log uses it to tell "default 60" apart from
	// "operator wrote 60". It is not decoded from YAML.
	Explicit LimitFields `yaml:"-"`
}

// LimitFields records, per limits key, whether the document set it. A field is
// false when the effective value came from the built-in default.
type LimitFields struct {
	MaxEpisodesPerTitle bool
}

// DefaultMaxEpisodesPerTitle is the safety net used when rules.yaml does not
// mention limits.max_episodes_per_title. The example has
// carried 60 all along, but the code default was 0 = unlimited, so a
// deployment without the block could still fill the library with one 828-episode
// variety show (incident of 2026-10-28). An explicit 0 in rules.yaml still means
// unlimited: the operator can always take the net down.
const DefaultMaxEpisodesPerTitle = 60

// VerifyRules is the rules.yaml `verify:` block: the write-time structural
// check (L1) and the freshness TTL of the resulting verified_at fact.
//
// Only CMS strm files are verified (the check resolves a CMS playlist); a pan
// mp4 artifact is a real downloaded file and has nothing to resolve. When the
// check is off, no episode is verified and verified_at stays NULL — the TTL criterion
// then reports every artifact as unverified, which is honest, not a bug.
type VerifyRules struct {
	// BeforeWrite enables L1: before a strm is written, fetch the episode's
	// current playlist and require it to parse as HLS (first tag #EXTM3U). It
	// costs about one /hls request per episode (~1.7s TTFB in production).
	// Absent = DefaultVerifyBeforeWrite (on).
	BeforeWrite *bool `yaml:"before_write"`
	// Concurrency caps how many L1 checks run at once, so one round cannot fire
	// dozens of CMS requests. Absent/0 = DefaultVerifyConcurrency.
	Concurrency int `yaml:"concurrency"`
	// TTLDays is how long a successful verification stays fresh for the
	// `rk doctor` staleness count. Absent/0 = DefaultVerifiedTTLDays. The field
	// does not re-verify anything automatically; it only makes staleness visible.
	TTLDays int `yaml:"ttl_days"`
}

// Defaults for the verify: block.
const (
	// DefaultVerifyBeforeWrite is on: an unverified write is how 43% of one
	// day's files became structurally dead, so silence must mean "verify".
	DefaultVerifyBeforeWrite = true
	// DefaultVerifyConcurrency bounds the parallel L1 checks per materialize
	// call. Four keeps a 60-episode title near 25s worst case without opening
	// dozens of sockets at a CMS that is already the bottleneck.
	DefaultVerifyConcurrency = 4
	// DefaultVerifiedTTLDays is the freshness window of a verification.
	DefaultVerifiedTTLDays = 7
)

// VerifyBeforeWrite reports whether L1 runs before writing.
func (r Rules) VerifyBeforeWrite() bool {
	if r.Verify.BeforeWrite == nil {
		return DefaultVerifyBeforeWrite
	}
	return *r.Verify.BeforeWrite
}

// VerifyConcurrency returns the parallel L1 budget (never zero).
func (r Rules) VerifyConcurrency() int {
	if r.Verify.Concurrency <= 0 {
		return DefaultVerifyConcurrency
	}
	return r.Verify.Concurrency
}

// VerifiedTTLDays returns the verification freshness window (never zero).
func (r Rules) VerifiedTTLDays() int {
	if r.Verify.TTLDays <= 0 {
		return DefaultVerifiedTTLDays
	}
	return r.Verify.TTLDays
}

// MatchRules controls automatic TMDB match acceptance.
type MatchRules struct {
	AutoAcceptScore float64      `yaml:"auto_accept_score"` // Above this score accept automatically; below goes to the queue.
	Weights         MatchWeights `yaml:"weights"`
}

// MatchWeights are the per-signal weights used to score TMDB candidates.
type MatchWeights struct {
	NameExact   float64 `yaml:"name_exact"`
	YearExact   float64 `yaml:"year_exact"`
	OriginExact float64 `yaml:"origin_exact"`
	KeywordHit  float64 `yaml:"keyword_hit"`
}

// RoutingRule selects source order and quality for titles matching When.
type RoutingRule struct {
	When             RouteCondition `yaml:"when"`
	Prefer           []string       `yaml:"prefer"`            // Source kinds in priority order: cms, pan, bt.
	MinQuality       string         `yaml:"min_quality"`       // e.g. 1080p; empty = no floor.
	Action           string         `yaml:"action"`            // e.g. "download"; empty = stream.
	TargetQuality    string         `yaml:"target_quality"`    // Legacy target with resolution tolerance.
	PreferredQuality string         `yaml:"preferred_quality"` // Preference paired with min_quality.
}

// RouteCondition is the predicate of a RoutingRule. An absent field means
// "don't care"; Favorited is a pointer so absent differs from false.
type RouteCondition struct {
	Origin    string   `yaml:"origin"`    // Country code, e.g. KR.
	Tags      []string `yaml:"tags"`      // Free-form tags such as 4K.
	Favorited *bool    `yaml:"favorited"` // Pointer: absent ≠ false.
}

// LifecycleRules controls when content becomes stale and is pruned.
type LifecycleRules struct {
	StaleAfterDays    int     `yaml:"stale_after_days"`     // Days without viewing before Stale.
	PruneWhenDiskOver float64 `yaml:"prune_when_disk_over"` // Disk usage ratio (0–1) that starts pruning.
	KeepIfFavorited   bool    `yaml:"keep_if_favorited"`
	KeepIfWatching    bool    `yaml:"keep_if_watching"`
}

// Corrections is the corrections.yaml document: deterministic title fixes
// produced by AI/humans. A hit bypasses TMDB search.
type Corrections struct {
	Corrections []Correction `yaml:"corrections"`
}

// Correction maps a raw title pattern to a TMDB ID.
type Correction struct {
	Pattern string `yaml:"pattern"` // Exact or regular expression, matched against the raw title.
	Year    int    `yaml:"year"`    // Optional disambiguating year; 0 = unspecified.
	TMDBID  int64  `yaml:"tmdb_id"` // Target TMDB ID.
	Note    string `yaml:"note"`    // Why this correction exists.
}

// Hooks is the hooks.yaml document. Subscriptions are nested under the
// top-level "hooks:" key.
type Hooks struct {
	Subscriptions HookSet `yaml:"hooks"`
}

// HookSet groups webhook subscriptions by lifecycle hook point (on_*).
type HookSet struct {
	OnAvailable []HookSubscription `yaml:"on_available"`
	OnWatching  []HookSubscription `yaml:"on_watching"`
}

// HookSubscription is one webhook endpoint and the events it wants.
type HookSubscription struct {
	URL    string   `yaml:"url"`    // HTTP endpoint to POST to.
	Events []string `yaml:"events"` // Event topics, e.g. title.available.
}
