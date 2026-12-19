// Package select is the single "which candidate is the show?" decision point. Sources (CMS, BT and pan)
// only produce Candidate rows; this package applies the operator's YAML rules and returns either one
// candidate or an error that names every candidate and why it lost. It exists because selection used to
// live in two places (the CMS package and cmd/rk) with two different normalizers, and because a
// containment match was decisive: "狂飙" silently matched "纳斯卡：全速狂飙 第二季". Containment is now
// a weak signal (default 20 points) that cannot pass the default 60-point gate on its own.
// Source-specific dimensions keep that engine: Candidate carries an Attrs map, and AttrRule (attrs.go)
// lets `selection.bt.yaml` / `selection.pan.yaml` score and filter resolution / source / codec / group /
// size / seeders / plugin without teaching the engine what a torrent is.
package selector

import (
	"fmt"
	"strings"
)

// Defaults are the values built into the binary. configs/selection.cms.example.yaml
// ships the same numbers, so an operator can read (and change) every weight
// without reading Go. A missing selection.cms.yaml is valid: the engine then
// uses exactly these values.
const (
	DefaultYearTolerance = 1
	DefaultMinScore      = 60
	DefaultTitleExact    = 100
	DefaultTitlePrefix   = 50
	DefaultTitleContains = 20
	DefaultTypeMatch     = 30
	DefaultAreaMatch     = 25
	DefaultHasActor      = 10
	DefaultRemarksDone   = 5
)

// Source kinds. Each kind has its own defaults and its own
// <dataDir>/selection.<kind>.yaml; the engine above them is identical.
const (
	KindCMS = "cms"
	KindBT  = "bt"
	KindPan = "pan"
)

// BT / pan defaults. They live here, next to the engine, so the built-in
// fallback and the shipped example cannot describe different rule sets: an
// operator who deletes selection.bt.yaml gets exactly what the example says.
const (
	// DefaultBTMinScore is the same gate as CMS, but it is reached differently:
	// a torrent name carries no vod_class / vod_area, so a plain 1080p WEB-DL
	// scores 60 + 40 = 100 and passes, while a 720p HDTV (20 + 10) does not --
	// loud failure instead of silently downloading a bad release.
	DefaultBTMinScore = 60
	// DefaultPanMinScore is deliberately inert. PanSou returns whole-show share
	// links and `rk episode fetch --source pan` records all of them; a link
	// that names the show already scores title_contains (20), so the default
	// keeps everything that passed the filters. Raise it to keep only
	// high-quality links.
	DefaultPanMinScore = 20
	// DefaultBTMaxSizeGB is the absolute ceiling for one release (30 GB), the
	// same number internal/source/bt.DefaultMaxSizeGB uses. It rejects
	// multi-hundred-GB 4K remux packs unless the operator raises it.
	DefaultBTMaxSizeGB = 30.0
	// DefaultBTMinGBPerEpisode floors the size by the claimed episode count
	// — a "16 集合集" that weighs 2 GB is truncated or fake.
	DefaultBTMinGBPerEpisode = 0.3
	// DefaultBTYearTolerance is the BT year gate. Unlike CMS, the year is
	// parsed out of the release name ("The.Untamed.2019.S01" -> 2019) rather
	// than read from a column, so ±1 is the honest window: indexers label a
	// 2019 show 2020 about as often as they get it right. A release name
	// without a year is not a conflict (missing evidence).
	DefaultBTYearTolerance = 1
)

// bytesPerGB converts the YAML-facing GB numbers into the byte values the BT
// adapter writes into attrs.size_bytes.
const bytesPerGB = float64(int64(1) << 30)

// DefaultTypeWhitelist is what type_match scores against. Keep it to the broad
// CMS categories; a site-specific label ("现代都市") is not a media type.
var DefaultTypeWhitelist = []string{
	"韩剧", "美剧", "国产剧", "日剧", "港剧", "台剧", "电影", "动漫", "综艺",
}

// DefaultTypeBlacklist drops the categories that a movie/TV library never wants.
// "记录片" (sic) is the spelling several CMS sites use for 纪录片.
var DefaultTypeBlacklist = []string{"短剧", "反转爽剧", "爽剧", "记录片"}

// DefaultBTGroups are the release groups worth a bonus. They are a starting
// point, not a trust list: the operator edits selection.bt.yaml.
var DefaultBTGroups = []string{"NTb", "CMCT", "FRDS", "WiKi", "QHstudIo"}

// DefaultPanNoise are the note keywords that mark a short-drama / vertical-video
// link. PanSou's Telegram channels are full of them and a movie/TV library never
// wants them (same reasoning as DefaultTypeBlacklist).
var DefaultPanNoise = []string{"短剧", "竖屏", "小程序剧", "抖音合集", "快手短剧"}

// Filters are the hard gates: a candidate that fails one is
// eliminated before scoring; it can never win.
type Filters struct {
	// YearTolerance is the allowed distance from Query.Year in years.
	// 0 means "do not filter by year at all". A candidate
	// whose year is unknown (0) is never filtered out: "unknown" is not proof
	// of a mismatch, and many CMS sites leave vod_year empty.
	YearTolerance int `yaml:"year_tolerance"`
	// AreaWhitelist is matched against vod_area. Empty means "any area".
	AreaWhitelist []string `yaml:"area_whitelist"`
	// AreaConflict drops a candidate whose stated region conflicts with
	// Query.Area (both sides must be recognized regions; see region.go). nil
	// means true: a 2024 mainland short drama sharing the title of a 2022 Korean
	// drama is the wrong work, and losing 25 points of area_match never
	// disqualified it. A candidate with an empty or unrecognized vod_area is
	// missing evidence and is never dropped by this rule.
	AreaConflict *bool `yaml:"area_conflict"`
	// TypeBlacklist is matched against vod_class (substring, normalized).
	TypeBlacklist []string `yaml:"type_blacklist"`
	// RequireTitle drops a candidate whose title does not contain the keyword.
	// nil means true (the CMS behaviour). BT sets false:
	// Prowlarr already searched by keyword, and "Dark.Glory.S01.1080p" carries
	// no Chinese title to match.
	RequireTitle *bool `yaml:"require_title"`
	// SeasonStrict drops a candidate whose title differs only by a season
	// marker ("黑暗荣耀 第二季" vs "黑暗荣耀"). nil means true -- that check is
	// what stopped the cross-show mix-up. BT and pan set false: a torrent or a share
	// link for the whole show legitimately says "S01-S02" / "第1-2季".
	SeasonStrict *bool `yaml:"season_strict"`
	// RequireAlias makes the trusted title list an eligibility gate: the
	// candidate must name Query.Title or one of Query.Aliases as a *delimited
	// unit* (evidence.go), otherwise it is eliminated. nil means false, which
	// keeps the CMS / pan behaviour (require_title on a single keyword) alone.
	// BT sets true: Prowlarr answers with release names that do not repeat the
	// Chinese title, and "contains the keyword somewhere" is not evidence of
	// identity against a catalog of unrelated releases.
	RequireAlias *bool `yaml:"require_alias"`
	// Attrs are source-specific requirements. See AttrRule.
	Attrs []AttrRule `yaml:"attrs"`
}

// requireTitle reports whether the title must contain the query (default true).
func (f Filters) requireTitle() bool { return f.RequireTitle == nil || *f.RequireTitle }

// areaConflict reports whether a recognized, differing region eliminates a
// candidate (default true).
func (f Filters) areaConflict() bool { return f.AreaConflict == nil || *f.AreaConflict }

// requireAlias reports whether the candidate must name a trusted title
// (default false).
func (f Filters) requireAlias() bool { return f.RequireAlias != nil && *f.RequireAlias }

// seasonStrict reports whether a season-only difference eliminates a candidate
// (default true).
func (f Filters) seasonStrict() bool { return f.SeasonStrict == nil || *f.SeasonStrict }

// Scoring is the additive part. Exactly one title weight
// applies per candidate (exact > prefix > contains); metadata weights are
// independent and missing fields score zero instead of subtracting.
type Scoring struct {
	TitleExact      int            `yaml:"title_exact"`      // normalized equality
	TitlePrefix     int            `yaml:"title_prefix"`     // candidate starts with the keyword
	TitleContains   int            `yaml:"title_contains"`   // ★ weak signal, must not decide alone
	TypeMatch       int            `yaml:"type_match"`       // class hits TypeWhitelist
	AreaMatch       int            `yaml:"area_match"`       // vod_area matches Query.Area
	HasActor        int            `yaml:"has_actor"`        // vod_actor is not empty
	RemarksComplete int            `yaml:"remarks_complete"` // vod_remarks contains 完结
	SiteBonus       map[string]int `yaml:"site_bonus"`       // site key → extra points
	// Attrs are source-specific bonuses. Every matching rule adds
	// its points; a rule on a missing attribute adds nothing.
	Attrs []AttrRule `yaml:"attrs"`
}

// Rules is one selection document (selection.<kind>.yaml) plus the top-level
// knobs. Kind is not part of the YAML: the loader sets it from the file name so
// error hints can name the file the operator must edit.
type Rules struct {
	Kind          string   `yaml:"-"`
	Filters       Filters  `yaml:"filters"`
	Scoring       Scoring  `yaml:"scoring"`
	TypeWhitelist []string `yaml:"type_whitelist"`
	MinScore      int      `yaml:"min_score"`
	// RequireUnique refuses to pick when the winner is not unique. It defaults
	// to true for CMS: silently taking the first of several same-name entries
	// is the bug this must not bring back. BT and pan
	// default to false: several releases of the same show are the normal case,
	// and `rk episode fetch` wants a fallback list, not an ambiguity error.
	RequireUnique bool `yaml:"require_unique"`
}

// DefaultRules returns a fresh copy of the CMS rules.
func DefaultRules() *Rules { return DefaultRulesFor(KindCMS) }

// DefaultRulesFor returns a fresh copy of the built-in rules for one source
// kind. An unknown kind falls back to CMS; config.LoadSelectionFor rejects the
// typo instead, so it cannot reach the engine.
func DefaultRulesFor(kind string) *Rules {
	rules := &Rules{
		Kind: KindCMS,
		Filters: Filters{
			YearTolerance: DefaultYearTolerance,
			AreaWhitelist: nil,
			TypeBlacklist: append([]string(nil), DefaultTypeBlacklist...),
		},
		Scoring: Scoring{
			TitleExact:      DefaultTitleExact,
			TitlePrefix:     DefaultTitlePrefix,
			TitleContains:   DefaultTitleContains,
			TypeMatch:       DefaultTypeMatch,
			AreaMatch:       DefaultAreaMatch,
			HasActor:        DefaultHasActor,
			RemarksComplete: DefaultRemarksDone,
			SiteBonus:       map[string]int{},
		},
		TypeWhitelist: append([]string(nil), DefaultTypeWhitelist...),
		MinScore:      DefaultMinScore,
		RequireUnique: true,
	}
	switch normalizeKind(kind) {
	case KindBT:
		applyBTDefaults(rules)
	case KindPan:
		applyPanDefaults(rules)
	}
	return rules
}

// normalizeKind lowercases a kind and treats "" as CMS.
func normalizeKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindBT:
		return KindBT
	case KindPan:
		return KindPan
	default:
		return KindCMS
	}
}

// applyBTDefaults installs the torrent rules. Every number here also appears in
// configs/selection.bt.example.yaml; internal/config's
// TestSelectionExamplesMatchDefaults asserts the two never drift.
func applyBTDefaults(rules *Rules) {
	rules.Kind = KindBT
	rules.Filters = Filters{
		// The year comes out of the release name (bt parses it into
		// Candidate.Year), so it is real evidence: ±1 rejects a different work
		// that merely shares characters with the title. A name without a
		// year is not filtered.
		YearTolerance: DefaultBTYearTolerance,
		// Prowlarr's search is not the title gate: an indexer answers with its
		// whole catalog of near-matching releases. require_alias is the gate
		// (trusted title / alias, matched as a delimited unit), so the weaker
		// "contains the keyword" check stays off.
		RequireTitle: boolPtr(false),
		RequireAlias: boolPtr(true),
		SeasonStrict: boolPtr(false),
		Attrs: []AttrRule{
			{Field: "attrs.size_bytes", Gte: floatPtr(1), Max: floatPtr(DefaultBTMaxSizeGB * bytesPerGB),
				Reason: "unknown size or exceeds 30GB"},
			{Field: "attrs.gb_per_episode", Gte: floatPtr(DefaultBTMinGBPerEpisode),
				Reason: "under 0.3GB per episode (possibly truncated or fake)"},
		},
	}
	rules.Scoring = Scoring{
		// Title tiers stay configured for the case where the release name does
		// carry the show name; they are not required (RequireTitle is false).
		TitleExact:    DefaultTitleExact,
		TitlePrefix:   DefaultTitlePrefix,
		TitleContains: DefaultTitleContains,
		SiteBonus:     map[string]int{},
		Attrs: []AttrRule{
			{Field: "attrs.resolution", Match: "^2160p$", Score: 100, Note: "2160p/4K"},
			{Field: "attrs.resolution", Match: "^1080p$", Score: 60, Note: "1080p"},
			{Field: "attrs.resolution", Match: "^720p$", Score: 20, Note: "720p"},
			{Field: "attrs.source", Match: "^(REMUX|BluRay)$", Score: 50, Note: "Blu-ray/REMUX"},
			{Field: "attrs.source", Match: "^WEB-DL$", Score: 40, Note: "WEB-DL"},
			{Field: "attrs.source", Match: "^WEBRip$", Score: 25, Note: "WEBRip"},
			{Field: "attrs.source", Match: "^HDTV$", Score: 10, Note: "HDTV"},
			{Field: "attrs.codec", Match: "^x265$", Score: 15, Note: "x265/HEVC (smaller files)"},
			{Field: "attrs.codec", Match: "^x264$", Score: 10, Note: "x264"},
			{Field: "title", Match: "中字|中英|简繁|chs|cht", Score: 20, Note: "Chinese subtitles"},
			{Field: "attrs.group", Match: "^(" + strings.Join(DefaultBTGroups, "|") + ")$",
				Score: 30, Note: "preferred release group"},
			{Field: "attrs.gb_per_episode", Max: floatPtr(8), Score: 10, Note: "at most 8GB per episode"},
			// Seeders are capped at +10 in total: indexer numbers are estimates
			// (measured 118 vs 141 and 24 vs 0 on the same release),
			// so they nudge a tie-break but can never beat resolution/source.
			{Field: "attrs.seeders", Gte: floatPtr(1), Score: 4, Note: "at least 1 seeder"},
			{Field: "attrs.seeders", Gte: floatPtr(10), Score: 3, Note: "at least 10 seeders"},
			{Field: "attrs.seeders", Gte: floatPtr(100), Score: 3, Note: "at least 100 seeders"},
			{Field: "attrs.episodes", Gte: floatPtr(2), Score: 15, Note: "multi-episode pack"},
		},
	}
	rules.TypeWhitelist = nil
	rules.MinScore = DefaultBTMinScore
	rules.RequireUnique = false
}

// applyPanDefaults installs the cloud-drive rules. Every number here also
// appears in configs/selection.pan.example.yaml; internal/config's
// TestSelectionExamplesMatchDefaults asserts the two never drift.
func applyPanDefaults(rules *Rules) {
	rules.Kind = KindPan
	rules.Filters = Filters{
		YearTolerance: 0,
		RequireTitle:  boolPtr(true),
		SeasonStrict:  boolPtr(false),
		Attrs: []AttrRule{
			{Field: "title", NotMatch: strings.Join(DefaultPanNoise, "|"),
				Reason: "short-form or vertical video title"},
		},
	}
	rules.Scoring = Scoring{
		TitleExact:    DefaultTitleExact,
		TitlePrefix:   DefaultTitlePrefix,
		TitleContains: DefaultTitleContains,
		SiteBonus:     map[string]int{},
		Attrs: []AttrRule{
			{Field: "attrs.resolution", Match: "^2160p$", Score: 60, Note: "2160p/4K"},
			{Field: "attrs.resolution", Match: "^1080p$", Score: 40, Note: "1080p"},
			{Field: "attrs.resolution", Match: "^720p$", Score: 20, Note: "720p"},
			{Field: "attrs.source", Match: "^plugin:", Score: 20, Note: "PanSou plugin"},
			{Field: "attrs.source", Match: "^tg:", Score: 5, Note: "Telegram channel"},
			{Field: "attrs.password", Match: ".", Score: 5, Note: "extraction code provided"},
		},
	}
	rules.TypeWhitelist = nil
	rules.MinScore = DefaultPanMinScore
	rules.RequireUnique = false
}

// hintFile is the rule document an error hint should name.
func (r *Rules) hintFile() string {
	if r == nil {
		return "selection." + KindCMS + ".yaml"
	}
	return "selection." + normalizeKind(r.Kind) + ".yaml"
}

// SetAttrMin rewrites the lower bound of every filters.attrs requirement on
// field, appending one when the document has none.
func (r *Rules) SetAttrMin(field string, value float64, reason string) {
	r.setAttrBound(field, value, reason, false)
}

// SetAttrMax rewrites the upper bounds on field, appending one if needed.
func (r *Rules) SetAttrMax(field string, value float64, reason string) {
	r.setAttrBound(field, value, reason, true)
}

func (r *Rules) setAttrBound(field string, value float64, reason string, upper bool) {
	if r == nil {
		return
	}
	want := attrPath(field)
	replaced := false
	for i := range r.Filters.Attrs {
		rule := &r.Filters.Attrs[i]
		if attrPath(rule.Field) != want {
			continue
		}
		switch {
		case upper && (rule.Lte != nil || rule.Max != nil):
			rule.Lte = nil
			rule.Max = floatPtr(value)
		case !upper && rule.Gte != nil:
			rule.Gte = floatPtr(value)
		default:
			continue
		}
		if reason != "" {
			rule.Reason = reason
		}
		replaced = true
	}
	if replaced {
		return
	}
	rule := AttrRule{Field: "attrs." + want, Reason: reason}
	if upper {
		rule.Max = floatPtr(value)
	} else {
		rule.Gte = floatPtr(value)
	}
	r.Filters.Attrs = append(r.Filters.Attrs, rule)
}

func boolPtr(value bool) *bool { return &value }

func floatPtr(value float64) *float64 { return &value }

// Validate rejects rules that would make selection silently useless. It is
// called by config.LoadSelection so `rk episode fetch` / `rk auto` fail on a
// hand-edited file instead of scoring with negative weights. It also compiles
// every attr regexp once, so the hot path never recompiles.
func (r *Rules) Validate() error {
	if r == nil {
		return nil
	}
	if r.Filters.YearTolerance < 0 {
		return fmt.Errorf("filters.year_tolerance %d must be >= 0 (0 = unlimited)", r.Filters.YearTolerance)
	}
	if r.MinScore < 0 {
		return fmt.Errorf("min_score %d must be >= 0", r.MinScore)
	}
	weights := map[string]int{
		"scoring.title_exact":      r.Scoring.TitleExact,
		"scoring.title_prefix":     r.Scoring.TitlePrefix,
		"scoring.title_contains":   r.Scoring.TitleContains,
		"scoring.type_match":       r.Scoring.TypeMatch,
		"scoring.area_match":       r.Scoring.AreaMatch,
		"scoring.has_actor":        r.Scoring.HasActor,
		"scoring.remarks_complete": r.Scoring.RemarksComplete,
	}
	for name, value := range weights {
		if value < 0 {
			return fmt.Errorf("%s %d must be >= 0", name, value)
		}
	}
	for site, bonus := range r.Scoring.SiteBonus {
		if strings.TrimSpace(site) == "" {
			return fmt.Errorf("scoring.site_bonus has an empty site key")
		}
		_ = bonus // A negative bonus is a legitimate penalty.
	}
	for i := range r.Filters.Attrs {
		if err := r.Filters.Attrs[i].validate(fmt.Sprintf("filters.attrs[%d]", i)); err != nil {
			return err
		}
	}
	for i := range r.Scoring.Attrs {
		if err := r.Scoring.Attrs[i].validate(fmt.Sprintf("scoring.attrs[%d]", i)); err != nil {
			return err
		}
	}
	black := make(map[string]string, len(r.Filters.TypeBlacklist))
	for _, entry := range r.Filters.TypeBlacklist {
		key := Normalize(entry)
		if key == "" {
			return fmt.Errorf("filters.type_blacklist contains an empty entry")
		}
		black[key] = entry
	}
	for _, entry := range r.TypeWhitelist {
		key := Normalize(entry)
		if key == "" {
			return fmt.Errorf("type_whitelist contains an empty entry")
		}
		if hit, dup := black[key]; dup {
			return fmt.Errorf("type %q is in both type_whitelist and filters.type_blacklist", hit)
		}
	}
	return nil
}
