// Package rules implements the deterministic rule system: routing (rules.yaml), matching weights, lifecycle
// pruning, and the corrections that AI/humans write back (corrections.yaml).
//
// The rules engine contains no network or database code. It only parses,
// validates and evaluates the YAML documents; the match package supplies TMDB
// results and the store records hit counts.
package rules

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// File names inside a data directory.
const (
	RulesFile       = "rules.yaml"
	CorrectionsFile = "corrections.yaml"
	SourcesFile     = "sources.yaml"
	HooksFile       = "hooks.yaml"
)

// Media types accepted by a correction.
const (
	MediaTypeTV    = "tv"
	MediaTypeMovie = "movie"
)

// Who wrote a correction.
const (
	AddedByAI    = "ai"
	AddedByHuman = "human"
)

// Prune rule actions.
const (
	ActionKeep  = "keep"
	ActionPrune = "prune"
)

// Routing actions (rules.yaml routing[].action). An absent action means stream:
// the automated round only reads, it never creates a download task.
const (
	ActionStream   = "stream"
	ActionDownload = "download"
)

// Source kinds a routing rule can name. cms is the
// streaming channel; pan and bt are disk-landing channels and therefore need
// the explicit download permission of the `download:` block.
const (
	SourceKindCMS = "cms"
	SourceKindPan = "pan"
	SourceKindBT  = "bt"
)

// Denial reasons carried by RouteDecision.Denial. They say why an automated
// round may not land this title on disk even though a rule asked for it.
const (
	// DenialRuleStream: the matched rule is (or defaults to) action: stream.
	DenialRuleStream = "rule_stream"
	// DenialPermissionOff: download.auto is false/absent.
	DenialPermissionOff = "permission_off"
	// DenialNoChannel: the permission is on, but no download channel survived
	// the intersection of download.kinds and the rule's prefer list.
	DenialNoChannel = "no_channel"
	// DenialUnverified: the rules could not be re-read from disk, so nothing on
	// disk can be verified against the permission. An earlier snapshot may still
	// stream, but it may not authorize a copy that deletes the source.
	DenialUnverified = "rules_unverified"
	// DenialManualRepair: the caller is an explicit repair (`rk episode backfill`,
	// `rk library reconcile --rebuild`), which writes strm from streaming source
	// rows and never lands anything. It is not a policy refusal: no rule was asked.
	DenialManualRepair = "manual_repair"
)

// Defaults mirror configs/rules.example.yaml.
// They are only used when the YAML omits a value; nothing here is hard-coded
// policy for a configured deployment.
const (
	DefaultAutoAcceptScore = 0.85
	DefaultPruneEnabled    = false
)

// RuleSet is the rules.yaml document.
type RuleSet struct {
	Match     MatchRules     `yaml:"match"`
	Routing   []RoutingRule  `yaml:"routing"`
	Download  DownloadRules  `yaml:"download"`
	Lifecycle LifecycleRules `yaml:"lifecycle"`
}

// DownloadRules is the rules.yaml `download:` block: the explicit permission an
// automated round needs before it may create a real download (BT task or pan
// copy) on its own.
//
// The two permission keys, both required, and neither has an implicit "all" value:
//
//	auto: true      the round may land downloads at all (absent/false = never)
//	kinds: [pan]    which channels it may use (absent/empty = no channel)
//
// The remaining fields are optional tuned defaults for polling, retry limits,
// verification, repair, size/capacity gates and the first-version strm policy;
// absent values are filled by Effective(). They never widen auto/kinds alone.
//
// The per-rule half of the decision stays in routing[].action: download. A
// deployment that writes only one of the two halves gets stream-only behaviour:
// the shipped example keeps action: download so the intent is documented, while
// the shipped permission stays off. That is the difference between "I wrote a
// wish" and "I allowed a download", and it is why no config can turn real
// downloads on by accident.
type DownloadRules struct {
	Auto              bool     `yaml:"auto"`
	Kinds             []string `yaml:"kinds"`
	AutoGrants        []string `yaml:"auto_grants,omitempty"`
	SkipFailedSources bool     `yaml:"skip_failed_sources,omitempty"`

	PollInterval          time.Duration `yaml:"poll_interval"`
	StallAfter            time.Duration `yaml:"stall_after"`
	MaxAttempts           int           `yaml:"max_attempts"`
	MaxTasksPerRound      int           `yaml:"max_tasks_per_round"`
	ExternalTorrentReuse  bool          `yaml:"external_torrent_reuse"`
	StrmPolicy            string        `yaml:"strm_policy"`
	RollbackRetentionDays int           `yaml:"rollback_retention_days"`
	AllowPack             PackPolicy    `yaml:"allow_pack"`
	QualityUpgrade        UpgradePolicy `yaml:"quality_upgrade"`

	Verify   DownloadVerifyRules   `yaml:"verify"`
	Repair   DownloadRepairRules   `yaml:"repair"`
	Limits   DownloadLimits        `yaml:"limits"`
	Capacity DownloadCapacityRules `yaml:"capacity"`

	explicit downloadExplicit
}

// DownloadVerifyRules is the production verification policy. Probe, first-frame
// decode and SHA-256 are mandatory; the quality and duration fields only add
// thresholds to that evidence.
type DownloadVerifyRules struct {
	Probe                 string        `yaml:"probe"`
	Decode                string        `yaml:"decode"`
	Hash                  string        `yaml:"hash"`
	EnforceQualityFloor   bool          `yaml:"enforce_quality_floor"`
	MinWidth              int           `yaml:"min_width"`
	MinHeight             int           `yaml:"min_height"`
	ResolutionTolerance   float64       `yaml:"resolution_tolerance"`
	MinDuration           time.Duration `yaml:"min_duration"`
	TMDBDurationTolerance float64       `yaml:"tmdb_duration_tolerance"`
}

// DownloadRepairRules controls whether a missing registered local file may be
// downloaded again and how long the loss must be observed first.
type DownloadRepairRules struct {
	AutoRedownload bool          `yaml:"auto_redownload"`
	GracePeriod    time.Duration `yaml:"grace_period"`
}

// DownloadLimits are hard candidate-size ceilings in GiB.
type DownloadLimits struct {
	MaxEpisodeSizeGB float64 `yaml:"max_episode_size_gb"`
	MaxPackSizeGB    float64 `yaml:"max_pack_size_gb"`
}

// DownloadCapacityRules is the free-space gate. Required free bytes are
// max(estimated*multiplier + headroom, minimum reserve).
type DownloadCapacityRules struct {
	Multiplier       float64 `yaml:"multiplier"`
	HeadroomGB       float64 `yaml:"headroom_gb"`
	MinimumReserveGB float64 `yaml:"minimum_reserve_gb"`
}

// MatchRules controls automatic TMDB match acceptance.
type MatchRules struct {
	AutoAcceptScore *float64     `yaml:"auto_accept_score"`
	Weights         MatchWeights `yaml:"weights"`
}

// MatchWeights are the per-signal weights used by internal/match.
type MatchWeights struct {
	NameExact   float64 `yaml:"name_exact"`
	YearExact   float64 `yaml:"year_exact"`
	OriginExact float64 `yaml:"origin_exact"`
	KeywordHit  float64 `yaml:"keyword_hit"`
}

// DefaultWeights apply only when every weight in
// the file is zero, so a deployment can tune individual signals.
func DefaultWeights() MatchWeights {
	return MatchWeights{NameExact: 1.0, YearExact: 0.9, OriginExact: 0.8, KeywordHit: 0.7}
}

// AutoAccept returns the configured threshold, or the default when omitted.
func (r RuleSet) AutoAccept() float64 {
	if r.Match.AutoAcceptScore == nil || *r.Match.AutoAcceptScore < 0 {
		return DefaultAutoAcceptScore
	}
	return *r.Match.AutoAcceptScore
}

// EffectiveWeights returns the configured weights, or the defaults when the
// whole weights block is absent.
func (r RuleSet) EffectiveWeights() MatchWeights {
	w := r.Match.Weights
	if w == (MatchWeights{}) {
		return DefaultWeights()
	}
	return w
}

// RoutingRule selects source order and quality for titles matching When.
type RoutingRule struct {
	Purpose          string         `yaml:"purpose,omitempty"`
	Grant            string         `yaml:"grant,omitempty"`
	When             RouteCondition `yaml:"when"`
	Prefer           []string       `yaml:"prefer"`
	MinQuality       string         `yaml:"min_quality"`
	Action           string         `yaml:"action"`
	TargetQuality    string         `yaml:"target_quality"`
	PreferredQuality string         `yaml:"preferred_quality,omitempty"`
}

// RouteCondition is the predicate of a RoutingRule. Absent fields mean "don't
// care"; Favorited is a pointer so absent differs from false.
type RouteCondition struct {
	Origin    string   `yaml:"origin"`
	Tags      []string `yaml:"tags"`
	Favorited *bool    `yaml:"favorited"`

	unknown []string
}

// UnmarshalYAML decodes only the conditions the engine knows and records every
// other key instead of silently dropping it. Dropping a typo such as
// `origins: KR` would otherwise turn the rule into a match-all rule.
func (c *RouteCondition) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("when must be a mapping, got %s", nodeKindName(node.Kind))
	}
	type fields RouteCondition
	if err := node.Decode((*fields)(c)); err != nil {
		return err
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		switch key {
		case "origin", "tags", "favorited":
		default:
			c.unknown = append(c.unknown, key)
		}
	}
	sort.Strings(c.unknown)
	return nil
}

// UnknownFields lists the `when` keys this build ignored. It is empty for a
// fully understood condition.
func (c RouteCondition) UnknownFields() []string {
	return append([]string(nil), c.unknown...)
}

// LifecycleRules wraps the prune policy. Prune is a pointer so a missing block
// means "not configured", which is equivalent to disabled.
type LifecycleRules struct {
	Prune *PruneRules `yaml:"prune"`
}

// PruneRules is the lifecycle.prune block of rules.yaml.
type PruneRules struct {
	Enabled   bool        `yaml:"enabled"`
	DiskGuard float64     `yaml:"disk_guard"`
	Rules     []PruneRule `yaml:"rules"`
	AppliesTo []string    `yaml:"applies_to"`
}

// PruneRule is one ordered prune/keep decision.
type PruneRule struct {
	Name   string         `yaml:"name"`
	When   PruneCondition `yaml:"when"`
	Action string         `yaml:"action"`
}

// PruneCondition is the predicate of a PruneRule. All present fields must
// match (logical AND). Pointers distinguish absent from zero.
type PruneCondition struct {
	Favorited         *bool  `yaml:"favorited"`
	WatchedEpisodes   *int   `yaml:"watched_episodes"`
	WatchedEpisodesGE *int   `yaml:"watched_episodes_gte"`
	OlderThanDays     *int   `yaml:"older_than_days"`
	State             string `yaml:"state"`

	unknown []string
}

// UnmarshalYAML mirrors RouteCondition: unknown keys are recorded so a typo
// cannot turn a conservative keep rule into an unintended prune rule.
func (c *PruneCondition) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("prune when must be a mapping, got %s", nodeKindName(node.Kind))
	}
	type fields PruneCondition
	if err := node.Decode((*fields)(c)); err != nil {
		return err
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		switch key {
		case "favorited", "watched_episodes", "watched_episodes_gte", "older_than_days", "state":
		default:
			c.unknown = append(c.unknown, key)
		}
	}
	sort.Strings(c.unknown)
	return nil
}

// UnknownFields lists ignored `when` keys of a prune rule.
func (c PruneCondition) UnknownFields() []string {
	return append([]string(nil), c.unknown...)
}

// CorrectionsDoc is the corrections.yaml document.
type CorrectionsDoc struct {
	Corrections []Correction `yaml:"corrections"`
}

// Correction maps a raw title pattern to a TMDB ID.
//
// AddedBy / AddedAt are mandatory for new rules but optional on read: files
// written before those fields existed are treated as human-authored.
type Correction struct {
	Pattern   string `yaml:"pattern"`
	Year      int    `yaml:"year,omitempty"`
	TMDBID    int64  `yaml:"tmdb_id"`
	MediaType string `yaml:"media_type,omitempty"`
	Note      string `yaml:"note,omitempty"`
	AddedBy   string `yaml:"added_by,omitempty"`
	AddedAt   string `yaml:"added_at,omitempty"`
}

// EffectiveMediaType defaults an omitted media_type to "tv".
func (c Correction) EffectiveMediaType() string {
	if c.MediaType == "" {
		return MediaTypeTV
	}
	return c.MediaType
}

// RouteDecision is the result of RouteFor.
// Candidate acquisition (SourceFinder) and materialization (Materializer /
// Downloader) both receive this value, and both ask it the same question
// (Allows), so a candidate can never be fetched that materialization would
// refuse on policy grounds.
//
// Action is the rule's intent (stream or download) and stays readable even when
// the download is not permitted; Download/DownloadKinds are the effective
// permission after intersecting the `download:` block with that intent. The two
// are deliberately separate: "wanted" and "allowed" are not the same fact, and
// collapsing them is how a config typo becomes a real download.
type RouteDecision struct {
	Prefer           []string `json:"prefer"`
	MinQuality       string   `json:"min_quality"`
	Action           string   `json:"action"`
	TargetQuality    string   `json:"target_quality,omitempty"`
	PreferredQuality string   `json:"preferred_quality,omitempty"`

	// RuleIndex is the routing rule that decided this title; -1 means no rule
	// matched (the default: stream only).
	RuleIndex int `json:"rule_index"`
	// Download reports whether this round may land the title on disk by creating
	// a BT task or a pan copy.
	Download bool `json:"download"`
	// DownloadKinds is the effective, ordered set of permitted landing channels
	// (a subset of {pan, bt}).
	DownloadKinds []string `json:"download_kinds,omitempty"`
	// Denial is non-empty exactly when Download is false: rule_stream,
	// permission_off, no_channel or rules_unverified (the rule files could not be
	// re-read, so FailClosedForLanding withdrew the grant).
	Denial string `json:"denial,omitempty"`
}

// Allows reports whether a source row / source channel of this kind may be used
// under this decision. It is the single policy predicate of the round: the
// finder calls it before probing a channel, the engine calls it before
// materializing a row.
//
// An empty Prefer list means "no channel preference": every streaming channel
// is allowed and no landing channel is, which is exactly the shipped default.
func (d RouteDecision) Allows(kind string) bool {
	kind = normalizeSourceKind(kind)
	if kind == "" {
		return false
	}
	if IsDownloadKind(kind) {
		return d.Download && containsKind(d.DownloadKinds, kind)
	}
	if len(d.Prefer) == 0 {
		return true
	}
	return containsKind(d.Prefer, kind)
}

// FailClosedForLanding returns the decision a step may use when the rule files
// could not be re-read. Streaming stays as the previous snapshot resolved it —
// playing a line writes nothing outside ReelKeeper — but every landing channel
// is withdrawn, because a pan copy can delete the cloud source and "the rules
// parsed a moment ago" is not evidence that they permit it now. A refusal that
// already came from the snapshot is left alone: it stays as actionable as it
// was.
func (d RouteDecision) FailClosedForLanding() RouteDecision {
	if !d.Download {
		return d
	}
	d.Download = false
	d.DownloadKinds = nil
	d.Denial = DenialUnverified
	return d
}

// ManualRepairDecision is the policy an explicit repair acts on: `rk episode
// backfill` and `rk library reconcile --rebuild` fix an existing library and are
// not automated rounds, so the routing rules do not decide whether they may
// write. They may only write strm from streaming rows (the callers filter the
// rows), and they never download — which is why this decision carries no
// landing permission even when `download:` is configured and the automatic rule
// for the same title prefers pan or bt.
func ManualRepairDecision() RouteDecision {
	return RouteDecision{Action: ActionStream, RuleIndex: -1, Denial: DenialManualRepair}
}

// IsDownloadKind reports whether sources of this kind must be copied into the
// media library before anything can be played.
func IsDownloadKind(kind string) bool {
	switch normalizeSourceKind(kind) {
	case SourceKindPan, SourceKindBT:
		return true
	default:
		return false
	}
}

// normalizeSourceKind lower-cases and trims a source kind.
func normalizeSourceKind(kind string) string {
	return strings.ToLower(strings.TrimSpace(kind))
}

// containsKind reports whether kinds contains want (case-insensitive).
func containsKind(kinds []string, want string) bool {
	want = normalizeSourceKind(want)
	for _, kind := range kinds {
		if normalizeSourceKind(kind) == want {
			return true
		}
	}
	return false
}

// Quality ranks of routing.min_quality / target_quality. Higher is better.
const (
	qualityRank480p  = 10
	qualityRank720p  = 20
	qualityRank1080p = 30
	qualityRank2160p = 40
)

// QualityRank maps a quality label to a comparable rank. ok=false means the
// label is not a resolution this build understands (an empty or free-text
// value); callers must not treat that as "bad quality".
func QualityRank(quality string) (rank int, ok bool) {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "2160p", "4k", "uhd":
		return qualityRank2160p, true
	case "1080p", "1080i", "fhd":
		return qualityRank1080p, true
	case "720p", "720i", "hd":
		return qualityRank720p, true
	case "480p", "sd":
		return qualityRank480p, true
	default:
		return 0, false
	}
}

// MeetsQualityFloor reports whether a candidate's advertised quality satisfies
// the rule's min_quality floor.
//
// Three cases are deliberate:
//   - an empty floor allows everything (no rule matched, or min_quality absent);
//   - an unparsable floor is not a floor (knownFloor=false) so a typo degrades to
//     "no gate" instead of silently blocking every title, and `rk rules validate`
//     reports the typo;
//   - a candidate that advertises no quality passes. CMS remarks usually carry no
//     resolution at all (source.quality is a hint, not a probe), and treating
//     "not advertised" as "too low" would turn the shipped rules.yaml
//     (min_quality: 1080p) into a stop for every Korean drama.
func MeetsQualityFloor(candidate, floor string) (ok bool, knownFloor bool) {
	floorRank, floorKnown := QualityRank(floor)
	if strings.TrimSpace(floor) == "" {
		return true, true
	}
	if !floorKnown {
		return true, false
	}
	rank, known := QualityRank(candidate)
	if !known {
		return true, true
	}
	return rank >= floorRank, true
}

// nodeKindName makes YAML kind errors readable.
func nodeKindName(kind yaml.Kind) string {
	switch kind {
	case yaml.DocumentNode:
		return "document"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "mapping"
	case yaml.ScalarNode:
		return "scalar"
	case yaml.AliasNode:
		return "alias"
	default:
		return "kind " + strconv.Itoa(int(kind))
	}
}

// Today is the date format used by added_at, kept in one place so tests can
// assert on a stable shape.
func Today() string {
	return time.Now().Format("2006-01-02")
}

// trimLower is a small helper shared by tag matching.
func trimLower(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
