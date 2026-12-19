package selector

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Sentinel errors. Callers use errors.Is; the returned *Error also carries the
// scored candidate table so a caller could render it as JSON later.
var (
	// ErrEmptyQuery means the keyword normalized to nothing.
	ErrEmptyQuery = errors.New("select: empty query title")
	// ErrNoCandidates means the sources answered but returned nothing at all.
	ErrNoCandidates = errors.New("select: no candidates")
	// ErrAllFiltered means every candidate failed a hard filter.
	ErrAllFiltered = errors.New("select: every candidate was hard-filtered")
	// ErrBelowThreshold means the best eligible score did not reach MinScore.
	ErrBelowThreshold = errors.New("select: best score is below min_score")
	// ErrAmbiguous means require_unique refused to pick between candidates that
	// are indistinguishable at the winning title tier (or share the top score).
	ErrAmbiguous = errors.New("select: ambiguous")
)

// Title tiers, lowest first. A candidate must reach TierContains to be
// eligible: metadata points (type / area / actor / remarks) must never let an
// unrelated entry win on their own.
const (
	TierNone = iota
	TierContains
	TierPrefix
	TierExact
)

// TierName renders a tier for error messages.
func TierName(tier int) string {
	switch tier {
	case TierExact:
		return "exact title"
	case TierPrefix:
		return "title prefix"
	case TierContains:
		return "title contains"
	default:
		return "title mismatch"
	}
}

// Query is what the caller is looking for. Year 0 / Area "" mean "unknown",
// which disables the corresponding filter instead of rejecting everything.
type Query struct {
	Title string
	// Year is the work's premiere year (registry title.year). 0 = unknown.
	Year int
	Area string // free text, e.g. 韩国 (see AreaForOrigin)

	// TargetYears are the calendar years the requested season/episodes actually
	// air, taken from metadata the caller already has (auto: TMDB episode air
	// dates; playback: the registry's episode.air_date; movies and manual --year
	// requests leave it empty). Each target year and the premiere year has its
	// own tolerance window. See year.go.
	TargetYears []int

	// Aliases are other trusted names for the same work: the registry's
	// name_zh / name_en (from TMDB, written by the match layer) and
	// operator-confirmed aliases. They are evidence of identity, not search
	// hints — see Filters.RequireAlias and evidence.go.
	Aliases []string

	// Season is the season the caller wants (0 = unknown). It is only used as a
	// conflict check: a candidate that states other seasons is eliminated, a
	// candidate that states none stays eligible.
	Season int

	// MediaType is the type of the work, "tv" or "movie" ("" = unknown). Like
	// Season it only eliminates an explicit conflict.
	MediaType string
}

// Candidate is one source's answer to Query. It is deliberately flat: the
// engine knows nothing about AppleCMS, Prowlarr, or PanSou.
type Candidate struct {
	Site    string // sources.yaml key, e.g. demoalpha
	ID      int64  // source-local id (CMS: vod_id; 0 for BT/pan)
	Title   string // raw title, e.g. 黑暗荣耀 第二季 / a torrent name / a PanSou note
	Year    int    // 0 = unknown
	Area    string // CMS: vod_area
	Class   string // CMS: vod_class / type_name
	Actor   string // CMS: vod_actor
	Remarks string // CMS: vod_remarks

	// Attrs carries the dimensions a source has but the CMS fields do not
	// Keys are the adapter's contract, referenced by
	// selection.<kind>.yaml via AttrRule.Field="attrs.<key>":
	//   BT:  resolution source codec group size_bytes size_gb gb_per_episode
	//        seeders indexer episodes
	//   pan: source share_url resolution password datetime
	// nil means "this source reports nothing extra" (CMS), which keeps every
	// CMS rule and error line byte-for-byte unchanged.
	Attrs map[string]string

	// Seasons lists the seasons the candidate explicitly says it covers, e.g.
	// [1,2] for a "S01-S02" pack. nil means "not stated" (CMS, pan, and BT
	// releases without coordinates), which is never a conflict.
	Seasons []int

	// MediaType is the type the candidate explicitly states ("tv" / "movie"),
	// or "" when the source says nothing. BT fills it from the indexer's
	// newznab category.
	MediaType string
}

// Row is one scored candidate. Rows are what the error table and the success
// report are built from, so every number a user sees is traceable.
type Row struct {
	Index        int // index into the input slice
	Candidate    Candidate
	Score        int
	Tier         int
	Reasons      []string
	Filtered     bool
	FilterReason string

	// matched is the trusted name (Query.Title or one of Query.Aliases) the
	// title tier was computed against. Empty when nothing matched. It only
	// feeds reason text and the season check, never the score.
	matched titleRef
}

// Decision is the winning candidate plus the table it won against.
type Decision struct {
	Index     int
	Score     int
	Candidate Candidate
	Reasons   []string
	Rows      []Row
	Sites     int
	Total     int
}

// ReasonText is the "why this score" string ("标题精确 100 + 分类命中 30").
func (d *Decision) ReasonText() string {
	if d == nil {
		return ""
	}
	return reasonsText(d.Reasons)
}

// Error is a selection failure with the full scored table attached.
type Error struct {
	Type     error
	Query    Query
	Sites    int
	Total    int
	MinScore int
	TopScore int
	Rows     []Row
	// File is the rule document the hint should name (selection.<kind>.yaml),
	// so a BT failure points at selection.bt.yaml instead of the CMS file.
	File string
}

// Error implements error.
func (e *Error) Error() string {
	label := strconv.Quote(e.Query.Title)
	if e.Query.Year > 0 {
		label += fmt.Sprintf("(%d)", e.Query.Year)
	}
	var b strings.Builder
	switch e.Type {
	case ErrNoCandidates:
		fmt.Fprintf(&b, "no candidates for %s", label)
		return b.String()
	case ErrAllFiltered:
		fmt.Fprintf(&b, "no match for %s (%d sites, all %d candidates filtered out)",
			label, e.Sites, e.Total)
	case ErrBelowThreshold:
		fmt.Fprintf(&b, "no match for %s (%d sites, %d candidates, best score %d below minimum %d)",
			label, e.Sites, e.Total, e.TopScore, e.MinScore)
	case ErrAmbiguous:
		tied := 0
		tiers := make([]string, 0, 2)
		seenTier := make(map[int]struct{}, 2)
		for _, row := range e.Rows {
			if row.Score == e.TopScore {
				tied++
			}
			if _, ok := seenTier[row.Tier]; !ok {
				seenTier[row.Tier] = struct{}{}
				tiers = append(tiers, TierName(row.Tier))
			}
		}
		depth := "tiers: " + strings.Join(tiers, ", ")
		if tied == len(e.Rows) && len(e.Rows) > 1 {
			fmt.Fprintf(&b, "%s: %d candidates tied (score=%d, %s), no automatic selection",
				label, len(e.Rows), e.TopScore, depth)
		} else {
			fmt.Fprintf(&b, "%s: %d ambiguous candidates (best score=%d, %s), no automatic selection",
				label, len(e.Rows), e.TopScore, depth)
		}
	default:
		fmt.Fprintf(&b, "%s: %v", label, e.Type)
	}
	b.WriteString(FormatRows(e.Rows))
	b.WriteString("\n  hint: " + e.hint())
	return b.String()
}

// Unwrap keeps errors.Is(err, ErrBelowThreshold) working through fmt.Errorf.
func (e *Error) Unwrap() error { return e.Type }

// hint is the actionable half of the error: which knob changes the outcome.
func (e *Error) hint() string {
	file := e.File
	if strings.TrimSpace(file) == "" {
		file = "selection.cms.yaml"
	}
	switch e.Type {
	case ErrAllFiltered:
		return "check the title and aliases or narrow with --site. Review year_tolerance, area_whitelist, type_blacklist and attrs in " + file
	case ErrBelowThreshold:
		return fmt.Sprintf("lower min_score in %s (currently %d), refine the title or specify --site",
			file, e.MinScore)
	case ErrAmbiguous:
		return "narrow with --year or --site. Set require_unique=false only if same-name matches are interchangeable"
	default:
		return "refine the keyword and check for live sites in sources.yaml"
	}
}

// maxErrorRows caps the table so one bad query cannot print hundreds of lines.
const maxErrorRows = 25

// FormatRows renders the candidate table used by every selection error.
func FormatRows(rows []Row) string {
	var b strings.Builder
	shown := len(rows)
	if shown > maxErrorRows {
		shown = maxErrorRows
	}
	for i := 0; i < shown; i++ {
		row := rows[i]
		mark := "·"
		if row.Filtered {
			mark = "✗"
		}
		// idText is empty for BT/pan candidates (ID is a CMS column). Omitting it
		// keeps "vod=0" out of the table without changing a single CMS line.
		idText := ""
		if row.Candidate.ID > 0 {
			idText = fmt.Sprintf(" vod=%d", row.Candidate.ID)
		}
		fmt.Fprintf(&b, "\n  %d. %s [%s]%s %s  %s %s %s%s  score=%d (%s)",
			i+1, mark, dash(row.Candidate.Site), idText,
			dash(row.Candidate.Title), dash(row.Candidate.Area), dash(row.Candidate.Class),
			yearText(row.Candidate.Year), attrSummary(row.Candidate.Attrs), row.Score, reasonsText(row.Reasons))
		if row.Filtered && row.FilterReason != "" {
			fmt.Fprintf(&b, ", rejected: %s", row.FilterReason)
		}
	}
	if len(rows) > shown {
		fmt.Fprintf(&b, "\n  … %d more candidates", len(rows)-shown)
	}
	return b.String()
}

// Pick scores every candidate, applies the hard filters, and returns the single
// winner or an *Error that lists what it rejected and why.
//
// Order: score → hard-filter → threshold → ambiguity. The
// threshold is checked before ambiguity so "no candidate is good enough" is
// reported as such instead of as a tie between two bad matches.
func Pick(candidates []Candidate, q Query, rules *Rules) (*Decision, error) {
	if rules == nil {
		rules = DefaultRules()
	}
	rows, sites, err := evaluate(candidates, q, rules)
	if err != nil {
		return nil, err
	}

	eligible := eligibleRows(rows)
	if len(eligible) == 0 {
		return nil, errorFor(rules, q, ErrAllFiltered, sites, len(rows), 0, rows, rows)
	}

	top := eligible[0]
	if top.Score < rules.MinScore {
		return nil, errorFor(rules, q, ErrBelowThreshold, sites, len(rows), top.Score, rows, nil)
	}

	if rules.RequireUnique {
		if peers := ambiguousPeers(eligible, top, rules); len(peers) > 1 {
			return nil, errorFor(rules, q, ErrAmbiguous, sites, len(rows), top.Score, rows, peers)
		}
	}

	return &Decision{
		Index:     top.Index,
		Score:     top.Score,
		Candidate: top.Candidate,
		Reasons:   top.Reasons,
		Rows:      rows,
		Sites:     sites,
		Total:     len(rows),
	}, nil
}

// Rank scores every candidate, applies the hard filters, and returns every
// candidate that passed both the filters and MinScore, best first.
//
// Pick answers "which one of these is the show?" and refuses to choose between
// equals. Rank answers "which of these may I keep?" and is what pan uses: PanSou
// returns whole-show share links, so `rk episode fetch --source pan` records all
// acceptable links (best first) instead of throwing away everything but one.
// A call that accepts nothing returns the same *Error Pick would, table included.
func Rank(candidates []Candidate, q Query, rules *Rules) ([]Row, error) {
	if rules == nil {
		rules = DefaultRules()
	}
	rows, sites, err := evaluate(candidates, q, rules)
	if err != nil {
		return nil, err
	}

	eligible := eligibleRows(rows)
	if len(eligible) == 0 {
		return nil, errorFor(rules, q, ErrAllFiltered, sites, len(rows), 0, rows, nil)
	}
	if eligible[0].Score < rules.MinScore {
		return nil, errorFor(rules, q, ErrBelowThreshold, sites, len(rows), eligible[0].Score, rows, nil)
	}
	accepted := make([]Row, 0, len(eligible))
	for _, row := range eligible {
		if row.Score >= rules.MinScore {
			accepted = append(accepted, row)
		}
	}
	return accepted, nil
}

// evaluate is the shared half of Pick and Rank: score, hard-filter, sort.
func evaluate(candidates []Candidate, q Query, rules *Rules) ([]Row, int, error) {
	titles := queryTitles(q)
	if len(titles) == 0 {
		return nil, 0, errorFor(rules, q, ErrEmptyQuery, 0, 0, 0, nil, nil)
	}
	if len(candidates) == 0 {
		return nil, 0, errorFor(rules, q, ErrNoCandidates, 0, 0, 0, nil, nil)
	}

	rows := make([]Row, 0, len(candidates))
	for i, candidate := range candidates {
		rows = append(rows, scoreCandidate(i, candidate, titles, q, rules))
	}
	for i := range rows {
		rows[i].Filtered, rows[i].FilterReason = hardFilter(rows[i], titles, q, rules)
	}
	sortRows(rows)
	return rows, distinctSites(rows), nil
}

// eligibleRows keeps the sorted eligible rows (the table is sorted with
// eligible first, so one pass is enough).
func eligibleRows(rows []Row) []Row {
	eligible := make([]Row, 0, len(rows))
	for _, row := range rows {
		if !row.Filtered {
			eligible = append(eligible, row)
		}
	}
	return eligible
}

// errorFor builds the failure value with the rule file attached. listed is the
// table to render; peers is the narrower ambiguity table when there is one.
func errorFor(rules *Rules, q Query, kind error, sites, total, top int, listed, peers []Row) *Error {
	if peers != nil {
		listed = peers
	}
	return &Error{
		Type:     kind,
		Query:    q,
		Sites:    sites,
		Total:    total,
		MinScore: rules.MinScore,
		TopScore: top,
		Rows:     listed,
		File:     rules.hintFile(),
	}
}

// ambiguousPeers returns the candidates require_unique refuses to choose
// between. Two things count:
//
//  1. the same top score (a tie is an error, never a silent pick);
//  2. the same winning title tier (the safety property). Two entries
//     whose normalized titles are both exactly "黑暗荣耀" are two different
//     shows; category / actor / remarks points cannot prove which one the
//     operator meant, so a 140-vs-105 gap must not silently decide it.
//
// site_bonus is the deliberate exception: it is the operator saying "this site
// is more trustworthy", so the same tier with a different bonus is not an
// ambiguity. That is what makes a two-site deployment usable.
//
// Tier 0 never wins (it is hard-filtered), so it cannot create ambiguity.
func ambiguousPeers(eligible []Row, top Row, rules *Rules) []Row {
	peers := make([]Row, 0, 4)
	for _, row := range eligible {
		sameTierAndBonus := top.Tier > TierNone && row.Tier == top.Tier &&
			siteBonus(row.Candidate.Site, rules) == siteBonus(top.Candidate.Site, rules)
		if row.Score == top.Score || sameTierAndBonus {
			peers = append(peers, row)
		}
	}
	return peers
}

// siteBonus reads the configured per-site bonus (0 when the site has none).
func siteBonus(site string, rules *Rules) int {
	if rules == nil {
		return 0
	}
	return rules.Scoring.SiteBonus[site]
}

// scoreCandidate computes every signal once. Filters never subtract points:
// a candidate's score must be explainable on its own.
func scoreCandidate(index int, candidate Candidate, titles []titleRef, q Query, rules *Rules) Row {
	row := Row{Index: index, Candidate: candidate}
	title := Normalize(candidate.Title)
	row.Tier, row.matched = matchTitle(titles, title)
	// aliasNote names the trusted name when it was an alias, so "标题前缀 50"
	// stays explainable without changing any single-title (CMS) line.
	aliasNote := ""
	if row.matched.raw != "" && row.matched.raw != strings.TrimSpace(q.Title) {
		aliasNote = fmt.Sprintf(" (alias %s)", row.matched.raw)
	}
	add := func(points int, format string, args ...any) {
		if points == 0 {
			return
		}
		row.Score += points
		row.Reasons = append(row.Reasons, fmt.Sprintf(format, args...))
	}

	switch row.Tier {
	case TierExact:
		add(rules.Scoring.TitleExact, "exact title %d%s", rules.Scoring.TitleExact, aliasNote)
	case TierPrefix:
		add(rules.Scoring.TitlePrefix, "title prefix %d%s", rules.Scoring.TitlePrefix, aliasNote)
	case TierContains:
		if seasonDiffers(row.matched.normalized, title) {
			add(rules.Scoring.TitleContains, "title contains %d (different season)%s", rules.Scoring.TitleContains, aliasNote)
		} else {
			add(rules.Scoring.TitleContains, "title contains %d%s", rules.Scoring.TitleContains, aliasNote)
		}
	}

	if hit := whitelistHit(candidate.Class, rules.TypeWhitelist); hit != "" {
		add(rules.Scoring.TypeMatch, "category match %d (%s)", rules.Scoring.TypeMatch, hit)
	}
	if strings.TrimSpace(q.Area) != "" && areaMatches(q.Area, candidate.Area) {
		add(rules.Scoring.AreaMatch, "region match %d (%s)", rules.Scoring.AreaMatch, candidate.Area)
	}
	if strings.TrimSpace(candidate.Actor) != "" {
		add(rules.Scoring.HasActor, "cast listed %d", rules.Scoring.HasActor)
	}
	if strings.Contains(candidate.Remarks, "完结") {
		add(rules.Scoring.RemarksComplete, "complete %d", rules.Scoring.RemarksComplete)
	}
	if bonus, ok := rules.Scoring.SiteBonus[candidate.Site]; ok {
		add(bonus, "site bonus %d (%s)", bonus, candidate.Site)
	}
	if note := rules.Filters.yearNote(row, q); note != "" {
		// Accepted outside the year window because it is a later entry of the
		// same work; the note carries no points, it explains the table.
		row.Reasons = append(row.Reasons, note)
	}
	// source-specific dimensions. A rule on a missing attribute adds
	// nothing ("unknown" must never be a bonus), and every matching rule adds
	// its points -- unlike the title tiers, these are independent signals.
	for i := range rules.Scoring.Attrs {
		rule := &rules.Scoring.Attrs[i]
		value, ok := candidate.Attr(rule.Field)
		if !ok {
			continue
		}
		if holds, _ := rule.holds(value); !holds {
			continue
		}
		add(rule.Score, "%s %d", rule.label(value), rule.Score)
	}
	return row
}

// hardFilter applies the rule filters plus the attr
// requirements. Every failing reason is reported, not just the first one: a
// "年份不符" (year mismatch) reason alone would hide that the category was also
// blacklisted, and the operator needs both to tune the file.
func hardFilter(row Row, titles []titleRef, q Query, rules *Rules) (bool, string) {
	candidate := row.Candidate
	reasons := make([]string, 0, 3)
	// A season marker is a different entry, not a near-miss: with the year
	// tolerance at ±1, "黑暗荣耀 第二季" (2023) would otherwise collect enough
	// metadata points to pass the gate for "黑暗荣耀" (2022) -- the exact
	// cross-show case this rule exists to stop. BT/pan turn this off: a season pack is normal.
	if rules.Filters.seasonStrict() && row.matched.normalized != "" &&
		seasonDiffers(row.matched.normalized, Normalize(candidate.Title)) {
		reasons = append(reasons, fmt.Sprintf("different season (%s)", dash(candidate.Title)))
	}
	// BT and pan skip the keyword requirement: their adapter already searched
	// by keyword, and a release name / share note is not expected to repeat it.
	if rules.Filters.requireTitle() && row.Tier == TierNone {
		reasons = append(reasons, "title lacks keyword")
	}
	// The relevance gate: the candidate must name one of the trusted
	// titles as a delimited unit. This is the one check where missing evidence
	// is a failure -- a release that names none of the trusted titles has
	// nothing proving it is the same work, which is exactly how an unrelated
	// 2160p release used to win on resolution points alone.
	if rules.Filters.requireAlias() {
		if _, ok := delimitedEvidence(candidate.Title, titles); !ok {
			reasons = append(reasons, "no trusted title or alias in release ("+trustedTitlesText(titles)+")")
		}
	}
	// Year evidence is directional (see year.go): earlier than the work is always
	// a conflict, later is only a conflict without same-work evidence.
	if conflict, detail := rules.Filters.yearConflict(row, q); conflict {
		reasons = append(reasons, detail)
	}
	// Season and type are conflict checks, not requirements: an explicit
	// "only S02" / "movie" eliminates the candidate, while an unstated one is
	// missing evidence and stays eligible (the release may simply not say).
	if seasonConflict(q.Season, candidate.Seasons) {
		reasons = append(reasons, fmt.Sprintf("season conflict (release only includes %s, expected S%02d)",
			seasonListText(candidate.Seasons), q.Season))
	}
	if mediaTypeConflict(q.MediaType, candidate.MediaType) {
		reasons = append(reasons, fmt.Sprintf("type conflict (got %s, expected %s)",
			mediaTypeText(candidate.MediaType), mediaTypeText(q.MediaType)))
	}
	// Region is identity evidence, not a ranking hint: the 2024 mainland short
	// drama that shares 「黑暗荣耀」 with the 2022 Korean one used to lose only the
	// 25-point area_match bonus and could still win on metadata. The threshold is
	// one *unambiguous* region on each side (see regionConflict): an empty or
	// unrecognized vod_area, and a multi-region co-production label, are missing
	// evidence and stay eligible.
	if rules.Filters.areaConflict() && regionConflict(q.Area, candidate.Area) {
		reasons = append(reasons, fmt.Sprintf("region conflict (got %s, expected %s)",
			regionText(candidate.Area), regionText(q.Area)))
	}
	if len(rules.Filters.AreaWhitelist) > 0 {
		switch {
		case strings.TrimSpace(candidate.Area) == "":
			reasons = append(reasons, "unknown region, allowed: "+strings.Join(rules.Filters.AreaWhitelist, "/"))
		case !areaInWhitelist(candidate.Area, rules.Filters.AreaWhitelist):
			reasons = append(reasons, fmt.Sprintf("region %s outside allowlist %s",
				candidate.Area, strings.Join(rules.Filters.AreaWhitelist, "/")))
		}
	}
	if hit := blacklistHit(candidate.Class, rules.Filters.TypeBlacklist); hit != "" {
		reasons = append(reasons, fmt.Sprintf("category %s matches blocklist %s", dash(candidate.Class), hit))
	}
	// Attr requirements (size cap, per-episode floor, pan noise,
	// plugin whitelist). A missing attribute fails the requirement: an unknown
	// size cannot be proven to be under the cap.
	for i := range rules.Filters.Attrs {
		rule := &rules.Filters.Attrs[i]
		value, ok := candidate.Attr(rule.Field)
		if !ok {
			reasons = append(reasons, rule.failureReason(
				fmt.Sprintf("missing %s", attrPath(rule.Field))))
			continue
		}
		if holds, detail := rule.holds(value); !holds {
			reasons = append(reasons, rule.failureReason(detail))
		}
	}
	if len(reasons) == 0 {
		return false, ""
	}
	return true, strings.Join(reasons, "; ")
}

// titleTier classifies how well the candidate title matches the keyword.
//
// Season markers are the one exception to "startswith = prefix": 黑暗荣耀 第二季
// begins with 黑暗荣耀 but is a different entry. When the only difference is a
// season marker, the candidate is demoted to the weak containment tier and then
// hard-filtered (see hardFilter), so it can neither win on its own nor hide a
// missing entry behind metadata points.
func titleTier(wanted, title string) int {
	if wanted == "" || title == "" {
		return TierNone
	}
	if title == wanted {
		return TierExact
	}
	if seasonless(title) == seasonless(wanted) {
		return TierContains // same show, different season/part
	}
	if strings.HasPrefix(title, wanted) {
		return TierPrefix
	}
	if strings.Contains(title, wanted) {
		return TierContains
	}
	return TierNone
}

// seasonDiffers reports whether the title carries a season marker the keyword
// does not (or vice versa) while the season-less forms are equal.
func seasonDiffers(wanted, title string) bool {
	return title != wanted && seasonless(title) == seasonless(wanted)
}

var seasonMarkerPattern = regexp.MustCompile(`(?:第[0-9零一二三四五六七八九十百两]+[季部]|season\d+|part\d+|s\d{1,2}(?:e\d{1,4})?)$`)

// seasonless removes a trailing season marker from an already-normalized title.
func seasonless(normalized string) string {
	for {
		trimmed := seasonMarkerPattern.ReplaceAllString(normalized, "")
		if trimmed == normalized {
			return normalized
		}
		normalized = trimmed
	}
}

// areaMatches is the scoring half of the region evidence, and it deliberately
// keeps the historical first-match semantics: AreaCode answers "which region does
// this label name first?" (so "Korea" matches 韩国 and "UK" matches 英国), and a
// label AreaCode cannot place falls back to the text containment the CMS sites'
// free-form labels have always relied on. Only the hard filter (regionConflict)
// requires an unambiguous single region.
func areaMatches(wanted, area string) bool {
	left, right := AreaCode(wanted), AreaCode(area)
	if left != "" && right != "" {
		return left == right
	}
	a, b := Normalize(wanted), Normalize(area)
	if a == "" || b == "" {
		return false
	}
	return strings.Contains(a, b) || strings.Contains(b, a)
}

// areaInWhitelist reports whether area matches any whitelist entry.
func areaInWhitelist(area string, whitelist []string) bool {
	for _, entry := range whitelist {
		if areaMatches(entry, area) {
			return true
		}
	}
	return false
}

// whitelistHit returns the whitelist entry the class contains, or "".
func whitelistHit(class string, whitelist []string) string {
	normalized := Normalize(class)
	if normalized == "" {
		return ""
	}
	for _, entry := range whitelist {
		key := Normalize(entry)
		if key != "" && strings.Contains(normalized, key) {
			return entry
		}
	}
	return ""
}

// blacklistHit is whitelistHit's opposite: any blacklisted substring eliminates
// the candidate ("反转爽剧" must catch "反转爽剧" and "爽剧" catches it too).
func blacklistHit(class string, blacklist []string) string {
	normalized := Normalize(class)
	if normalized == "" {
		return ""
	}
	for _, entry := range blacklist {
		key := Normalize(entry)
		if key != "" && strings.Contains(normalized, key) {
			return entry
		}
	}
	return ""
}

// sortRows orders the table: eligible candidates first (they are the actionable
// ones), then by score, then by site/id so repeated runs print the same table.
func sortRows(rows []Row) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Filtered != b.Filtered {
			return !a.Filtered
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Candidate.Site != b.Candidate.Site {
			return a.Candidate.Site < b.Candidate.Site
		}
		if a.Candidate.ID != b.Candidate.ID {
			return a.Candidate.ID < b.Candidate.ID
		}
		return a.Index < b.Index
	})
}

// distinctSites counts how many sources contributed a candidate.
func distinctSites(rows []Row) int {
	seen := make(map[string]struct{}, 4)
	for _, row := range rows {
		seen[row.Candidate.Site] = struct{}{}
	}
	return len(seen)
}

func reasonsText(reasons []string) string {
	if len(reasons) == 0 {
		return "no matching signals"
	}
	return strings.Join(reasons, " + ")
}

func yearText(year int) string {
	if year <= 0 {
		return "-"
	}
	return strconv.Itoa(year)
}

func dash(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "-"
	}
	return value
}

// Normalize is the only title normalizer in the selection path (the old CMS
// selector and the old auto selector each had their own). It
// lowercases, folds
// full-width characters, drops a bracketed or trailing release year, and keeps
// letters/digits only — but unlike internal/match.Normalize it keeps season
// markers, because "黑暗荣耀 第二季" is not the same entry as "黑暗荣耀".
func Normalize(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	text = strings.Map(foldWidth, text)
	text = strings.ToLower(text)
	text = bracketedYearPattern.ReplaceAllString(text, "")
	text = trailingYearPattern.ReplaceAllString(text, "")
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var (
	bracketedYearPattern = regexp.MustCompile(`[\(\[【（]\s*(?:19|20)\d{2}\s*[\)\]】）]`)
	// A trailing release year is stripped only when it is *delimited* (space or
	// punctuation) or carries 年. Without that rule "狂飙1998" normalizes to
	// "狂飙" and becomes an exact-title match for 狂飙.
	trailingYearPattern = regexp.MustCompile(`(?:[\s._·\-]+(?:19|20)\d{2}\s*年?|(?:19|20)\d{2}\s*年)\s*$`)
)

// TitleYears returns the release years that Normalize removes from a title.
func TitleYears(raw string) []int {
	text := strings.Map(foldWidth, strings.TrimSpace(raw))
	matches := bracketedYearPattern.FindAllString(text, -1)
	if suffix := trailingYearPattern.FindString(bracketedYearPattern.ReplaceAllString(text, "")); suffix != "" {
		matches = append(matches, suffix)
	}
	years := make([]int, 0, len(matches))
	for _, match := range matches {
		years = append(years, ParseYear(match))
	}
	return years
}

// foldWidth maps full-width ASCII (０-９, （）, spaces) to its half-width form.
func foldWidth(r rune) rune {
	switch {
	case r == '\u3000':
		return ' '
	case r >= '\uff01' && r <= '\uff5e':
		return r - 0xfee0
	default:
		return r
	}
}

// ParseYear extracts the four-digit year from a CMS field ("2022",
// "2022-10-05", "2022年"). 0 means "the source did not tell us".
func ParseYear(raw string) int {
	raw = strings.TrimSpace(raw)
	for i := 0; i+4 <= len(raw); i++ {
		chunk := raw[i : i+4]
		if !isFourDigits(chunk) {
			continue
		}
		year, err := strconv.Atoi(chunk)
		if err != nil || year < 1900 || year > 2999 {
			continue
		}
		return year
	}
	return 0
}

func isFourDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
