package discover

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	// mikanClassicPath is the "list mode" RSS feed: one <item> per episode.
	mikanClassicPath = "/RSS/Classic"

	// mikanDefaultUserAgent is a desktop browser UA. Mikan's Cloudflare front
	// is unfriendly to bot-looking UAs; a real browser string is the documented
	// working configuration.
	mikanDefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

	mikanDefaultTimeout = 20 * time.Second

	// mikanDefaultLimit is the number of aggregated works returned when
	// Options.Limit is zero.
	mikanDefaultLimit = 20

	// mikanMaxResponseBytes caps the RSS body. The live Classic feed is ~95 KB;
	// a multi-megabyte body means an error page or a runaway mirror.
	mikanMaxResponseBytes = 16 << 20

	// mikanErrorBodyBytes is how much of a failed response is quoted.
	mikanErrorBodyBytes = 256
)

// MikanConfig configures a Classic RSS source.
type MikanConfig struct {
	// BaseURL is the required root of the feed service.
	BaseURL string
	// UserAgent overrides the default browser UA.
	UserAgent string
	// Timeout bounds one HTTP request; zero means mikanDefaultTimeout.
	Timeout time.Duration
}

// MikanSource discovers anime works from Mikan's episode RSS feed.
//
// The feed is episode-level, so Pull aggregates episodes of the same work into
// one Candidate. Title extraction is the whole point of this source: see
// mikanParseTitle.
type MikanSource struct {
	baseURL   string
	userAgent string
	hc        *http.Client
}

// NewMikan returns a source for cfg with defaults applied.
func NewMikan(cfg MikanConfig) *MikanSource {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	userAgent := strings.TrimSpace(cfg.UserAgent)
	if userAgent == "" {
		userAgent = mikanDefaultUserAgent
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = mikanDefaultTimeout
	}
	return &MikanSource{
		baseURL:   baseURL,
		userAgent: userAgent,
		hc:        &http.Client{Timeout: timeout},
	}
}

// Name implements Source.
func (s *MikanSource) Name() string { return "mikan" }

// Pull implements Source. Options.Limit caps the aggregated result; Options.Tag
// is ignored because Mikan has a single useful feed here.
func (s *MikanSource) Pull(ctx context.Context, opts Options) ([]Candidate, error) {
	body, err := s.fetch(ctx)
	if err != nil {
		return nil, err
	}

	var feed mikanRSS
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, fmt.Errorf("mikan: decode RSS: %w", err)
	}
	if len(feed.Channel.Items) == 0 {
		// A valid-but-empty feed is an upstream breakage, not "no news": the
		// Classic feed always carries ~100 episodes. Reporting an error keeps a
		// silently broken parser from looking like an empty day.
		return nil, errors.New("mikan: RSS feed contains no items")
	}

	groups := make(map[string]*mikanGroup)
	order := make([]string, 0, len(feed.Channel.Items))
	for _, item := range feed.Channel.Items {
		rawTitle := strings.TrimSpace(item.Title)
		if rawTitle == "" {
			// Some mirrors leave <title> empty; <guid> carries the same text.
			rawTitle = strings.TrimSpace(item.GUID)
		}
		parsed, ok := mikanParseTitle(rawTitle)
		if !ok {
			continue
		}
		key := mikanGroupKey(parsed.Title)
		if key == "" {
			continue
		}
		g := groups[key]
		if g == nil {
			g = &mikanGroup{origin: parsed.Origin}
			groups[key] = g
			order = append(order, key)
		}
		g.add(parsed, mikanItemTime(item))
	}

	out := make([]mikanResult, 0, len(groups))
	for _, key := range order {
		g := groups[key]
		remark := ""
		if g.episode > 0 {
			remark = fmt.Sprintf("Available through episode %d", g.episode)
		}
		out = append(out, mikanResult{
			candidate: Candidate{
				Title:      g.displayTitle(),
				Year:       g.year,
				MediaType:  MediaAnime,
				Origin:     g.origin,
				ExternalID: mikanExternalID(key),
				Source:     "mikan",
				Remark:     remark,
			},
			latest: g.latest,
		})
	}
	// Newest episode first; title breaks ties so output is deterministic even
	// when the feed carries no pubDate.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].latest.Equal(out[j].latest) {
			return out[i].latest.After(out[j].latest)
		}
		return out[i].candidate.Title < out[j].candidate.Title
	})

	limit := opts.Limit
	if limit <= 0 {
		limit = mikanDefaultLimit
	}
	if len(out) > limit {
		out = out[:limit]
	}
	candidates := make([]Candidate, len(out))
	for i := range out {
		candidates[i] = out[i].candidate
	}
	return candidates, nil
}

// fetch downloads the Classic feed.
func (s *MikanSource) fetch(ctx context.Context) ([]byte, error) {
	rawURL, err := s.feedURL()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("mikan: build request %q: %w", rawURL, err)
	}
	// Every request goes through here, so the browser UA cannot be forgotten.
	req.Header.Set("User-Agent", s.userAgent)
	req.Header.Set("Accept", "application/rss+xml, application/xml, text/xml;q=0.9, */*;q=0.8")

	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mikan: GET %s: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet := mikanErrorSnippet(resp.Body)
		if resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("mikan: GET %s: HTTP 403 (Mikan expects a browser User-Agent): %s", rawURL, snippet)
		}
		return nil, fmt.Errorf("mikan: GET %s: HTTP %d: %s", rawURL, resp.StatusCode, snippet)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, mikanMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("mikan: read %s: %w", rawURL, err)
	}
	if len(body) > mikanMaxResponseBytes {
		return nil, fmt.Errorf("mikan: response exceeds %d bytes", mikanMaxResponseBytes)
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, fmt.Errorf("mikan: GET %s: empty RSS response", rawURL)
	}
	return body, nil
}

// feedURL validates the configured base and appends the Classic path.
func (s *MikanSource) feedURL() (string, error) {
	if s.baseURL == "" {
		return "", errors.New("mikan: set MIKAN_BASE or pass --mikan-base to discover pull")
	}
	u, err := url.Parse(s.baseURL)
	if err != nil {
		return "", fmt.Errorf("mikan: parse base URL %q: %w", s.baseURL, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("mikan: base URL %q is not absolute", s.baseURL)
	}
	u.Path = strings.TrimRight(u.Path, "/") + mikanClassicPath
	u.RawQuery = ""
	return u.String(), nil
}

// mikanErrorSnippet reads a bounded, single-line excerpt of an error body.
func mikanErrorSnippet(r io.Reader) string {
	body, _ := io.ReadAll(io.LimitReader(r, mikanErrorBodyBytes))
	s := strings.Join(strings.Fields(string(body)), " ")
	if s == "" {
		return "(empty body)"
	}
	return s
}

// mikanRSS is the subset of the RSS 2.0 document we decode. The <torrent>
// element lives in Mikan's own namespace; encoding/xml matches it by local
// name, so no namespace declaration is needed here.
type mikanRSS struct {
	XMLName xml.Name     `xml:"rss"`
	Channel mikanChannel `xml:"channel"`
}

type mikanChannel struct {
	Title string      `xml:"title"`
	Items []mikanItem `xml:"item"`
}

type mikanItem struct {
	Title       string       `xml:"title"`
	GUID        string       `xml:"guid"`
	Link        string       `xml:"link"`
	Description string       `xml:"description"`
	PubDate     string       `xml:"pubDate"`
	Torrent     mikanTorrent `xml:"torrent"`
}

type mikanTorrent struct {
	PubDate string `xml:"pubDate"`
}

// mikanItemTime returns the item's publication time, or the zero time when the
// feed omits/mangles it. Only used for ordering, so a zero time is harmless.
func mikanItemTime(item mikanItem) time.Time {
	candidates := []string{item.Torrent.PubDate, item.PubDate}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		"2006-01-02",
	}
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		for _, layout := range layouts {
			if t, err := time.Parse(layout, raw); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// mikanParsed is the result of turning one episode title into a work + episode.
type mikanParsed struct {
	Title   string // work name, cleaned of groups, brackets and episode numbers
	Episode int    // 0 when the title carries no episode number
	Year    int    // 0 when unknown
	Origin  string // JP by default, CN for obvious donghua markers
}

// mikanResult carries sort-only state that must not leak into Candidate.
type mikanResult struct {
	candidate Candidate
	latest    time.Time
}

// mikanGroup aggregates episodes of one work.
type mikanGroup struct {
	episode int
	year    int
	origin  string
	latest  time.Time

	titles     map[string]int // display spelling -> occurrences
	titleOrder []string       // first-seen order, for deterministic ties
}

func (g *mikanGroup) add(p mikanParsed, at time.Time) {
	if g.titles == nil {
		g.titles = make(map[string]int, 2)
	}
	if _, seen := g.titles[p.Title]; !seen {
		g.titleOrder = append(g.titleOrder, p.Title)
	}
	g.titles[p.Title]++
	if p.Episode > g.episode {
		g.episode = p.Episode
	}
	if g.year == 0 && p.Year != 0 {
		g.year = p.Year
	}
	// CN wins over the JP default: a donghua marked 日配版 is still a CN work.
	if p.Origin == "CN" || g.origin == "" {
		g.origin = p.Origin
	}
	if at.After(g.latest) {
		g.latest = at
	}
}

// displayTitle picks the most frequent spelling, breaking ties by first seen.
func (g *mikanGroup) displayTitle() string {
	best := ""
	bestCount := -1
	for _, title := range g.titleOrder {
		if count := g.titles[title]; count > bestCount {
			best, bestCount = title, count
		}
	}
	return best
}

// mikanExternalID is a deterministic work-level id. The RSS has no work id, so
// the normalized title is hashed; the same work always gets the same id, which
// is what registry de-duplication needs.
func mikanExternalID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "mikan-" + hex.EncodeToString(sum[:8])
}

// --- title parsing -------------------------------------------------------

// mikanParseTitle extracts a work name from one episode title. It is
// deliberately tolerant of release-scene noise; it returns false only when no
// usable title survives.
func mikanParseTitle(raw string) (mikanParsed, bool) {
	raw = strings.TrimSpace(mikanSpaceRe.ReplaceAllString(raw, " "))
	if raw == "" {
		return mikanParsed{}, false
	}

	parsed := mikanParsed{
		Episode: mikanExtractEpisode(raw),
		Year:    mikanExtractYear(raw),
		Origin:  mikanOrigin(raw),
	}

	best := ""
	for _, alias := range mikanSplitAliases(raw) {
		cleaned := mikanSanitizeAlias(alias)
		if !mikanUsableTitle(cleaned) {
			continue
		}
		// Prefer Chinese: the feed lists "中文 / 日本語 / English" in varying
		// orders, and the Chinese alias is the one that aggregates across
		// fansub groups. The first Chinese alias wins, preserving the group's
		// primary spelling.
		if best == "" || (!mikanHasCJK(best) && mikanHasCJK(cleaned)) {
			best = cleaned
		}
	}
	if best == "" {
		return mikanParsed{}, false
	}
	// Some groups only mark the season in a secondary alias, e.g.
	// "... / Kikansha ... (检索：第二季)". Preserve it when the chosen alias
	// carries no season of its own. Season 1 is left implicit to keep names
	// clean; different seasons after the first are different works.
	if !mikanSeasonMarkerRe.MatchString(best) && mikanNormalizeSeasons(best) == best {
		if season := mikanExtractSeason(raw); season >= 2 {
			best = strings.TrimSpace(best + " " + mikanSeasonSuffix(season))
		}
	}
	parsed.Title = best
	return parsed, true
}

// mikanSplitAliases splits "中文 / 日本語 / English" into aliases. It handles
// slashes with spaces, a slash right after a closing bracket, and a bare slash
// only when it separates a CJK name from a Latin one (so "Fate/stay night"
// stays intact, while "寄宿学校篇/Kuroshitsuji" splits).
func mikanSplitAliases(s string) []string {
	s = mikanSlashAfterBracketRe.ReplaceAllString(s, "$1 / ")
	s = mikanDotAliasRe.ReplaceAllString(s, "$1 / $2")
	s = mikanCJKLatinSlashRe.ReplaceAllString(s, "$1 / $2")
	s = mikanLatinCJKSlashRe.ReplaceAllString(s, "$1 / $2")
	parts := mikanAliasSepRe.Split(s, -1)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// mikanSanitizeAlias removes group names, release tags, episode numbers and
// separator debris from one alias.
func mikanSanitizeAlias(alias string) string {
	s := strings.TrimSpace(alias)

	// Leading brackets: fansub group names, plus occasional tags like [TV版].
	// A bracket holding the title itself is unwrapped instead of dropped.
	for i := 0; i < 4; i++ {
		content, rest, ok := mikanSplitLeadingBracket(s)
		if !ok {
			break
		}
		if strings.TrimSpace(rest) == "" && mikanGroupKeywordRe.MatchString(content) {
			return "" // a group-only alias carries no work name
		}
		if !mikanLeadingBracketIsGroup(content, rest) {
			s = content + " " + strings.TrimSpace(rest)
			break
		}
		s = strings.TrimSpace(rest)
	}
	s = strings.TrimLeft(s, " /|")

	// Trailing release tags. A trailing bracket holding a season marker is
	// turned into a proper suffix instead of being discarded outright (some
	// groups only mark the season in a trailing parenthesis).
	var seasonHint string
	s, seasonHint = mikanTrimTailBrackets(s)

	s = mikanRemoveReleaseNoise(s)
	s = mikanTrimTitleEdges(s)
	s = mikanSpaceRe.ReplaceAllString(s, " ")

	if seasonHint != "" && !mikanSeasonMarkerRe.MatchString(s) {
		s = strings.TrimSpace(s + " " + seasonHint)
	}
	return strings.TrimSpace(s)
}

// mikanSplitLeadingBracket peels one leading [...] / 【...】 / （...） / (...).
func mikanSplitLeadingBracket(s string) (content, rest string, ok bool) {
	rs := []rune(s)
	if len(rs) < 2 {
		return "", s, false
	}
	closer, ok := mikanBracketPairs[rs[0]]
	if !ok {
		return "", s, false
	}
	for i := 1; i < len(rs); i++ {
		if rs[i] == closer {
			return string(rs[1:i]), string(rs[i+1:]), true
		}
	}
	return "", s, false
}

// mikanLeadingBracketIsGroup decides whether a leading bracket is release noise
// or part of the title.
func mikanLeadingBracketIsGroup(content, rest string) bool {
	c := strings.TrimSpace(content)
	if c == "" {
		return true
	}
	if strings.TrimSpace(rest) == "" {
		// A bracket-only alias must be the title; dropping it would leave
		// nothing behind. Group-only aliases are rejected by the caller.
		return false
	}
	if mikanGroupKeywordRe.MatchString(c) {
		return true
	}
	if mikanSeasonMarkerRe.MatchString(c) {
		return false
	}
	if len([]rune(c)) > 24 {
		return false
	}
	if strings.ContainsAny(c, "！？。：!?:") {
		return false
	}
	if !mikanHasLetter(c) {
		return false
	}
	// "[葬送的芙莉莲] 第二季" is a title bracket followed by a season, not a
	// group bracket followed by a title. Groups are never followed only by a
	// season.
	if mikanStartsWithSeason(strings.TrimSpace(rest)) {
		return false
	}
	// [Group] followed by whitespace or another bracket is the common shape;
	// [Title] normally runs straight into the rest of the name.
	return strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\t") ||
		strings.HasPrefix(rest, "[") || strings.HasPrefix(rest, "【") ||
		strings.HasPrefix(rest, "（") || strings.HasPrefix(rest, "(") ||
		strings.HasPrefix(rest, "{")
}

// mikanStartsWithSeason reports whether s begins with a season marker.
func mikanStartsWithSeason(s string) bool {
	marker := mikanSeasonMarkerRe.FindString(s)
	return marker != "" && strings.HasPrefix(s, marker)
}

// mikanTrimTailBrackets removes trailing [...]/(...)/{...} blocks. It returns
// the last season marker found inside one of them, if any.
func mikanTrimTailBrackets(s string) (string, string) {
	seasonHint := ""
	for {
		s = mikanTrimTitleEdges(s)
		rs := []rune(s)
		if len(rs) < 2 {
			return s, seasonHint
		}
		closer := rs[len(rs)-1]
		opener, ok := mikanReverseBracketPairs[closer]
		if !ok {
			return s, seasonHint
		}
		idx := mikanMatchingOpen(rs, opener, closer)
		if idx <= 0 {
			// Unbalanced, or the bracket wraps the entire remaining title:
			// keep it rather than deleting the title.
			return s, seasonHint
		}
		content := string(rs[idx+1 : len(rs)-1])
		if hint := mikanSeasonHint(content); hint != "" {
			seasonHint = hint
		}
		s = string(rs[:idx])
	}
}

// mikanMatchingOpen finds the index of the opener matching the closer at the
// end of rs, honouring nesting of the same bracket kind.
func mikanMatchingOpen(rs []rune, opener, closer rune) int {
	depth := 0
	for i := len(rs) - 1; i >= 0; i-- {
		switch rs[i] {
		case closer:
			depth++
		case opener:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// mikanSeasonHint returns the season marker inside a bracket's content.
func mikanSeasonHint(content string) string {
	m := mikanSeasonMarkerRe.FindString(content)
	return strings.TrimSpace(m)
}

// mikanRemoveReleaseNoise removes episode numbers and batch markers from an
// alias. Season markers are intentionally untouched.
func mikanRemoveReleaseNoise(s string) string {
	s = mikanEpSxxExxRe.ReplaceAllString(s, " ")
	s = mikanEpCNRangeRe.ReplaceAllString(s, " ")
	s = mikanEpCNRe.ReplaceAllString(s, " ")
	s = mikanEpVolRe.ReplaceAllString(s, " ")

	// Number-only brackets. A four-digit value in the year range is a year,
	// not an episode, so leave it for tail trimming.
	s = mikanEpBracketRe.ReplaceAllStringFunc(s, func(match string) string {
		if _, ok := mikanBracketEpisode(match); ok {
			return " "
		}
		return match
	})

	// "- 03", "– 12", "- 03v2" — only when separated by whitespace (or a CJK
	// character), so "U-17" is not treated as episode 17.
	s = mikanEpTailRe.ReplaceAllString(s, "${1}${3}")
	s = mikanBatchPipeRe.ReplaceAllString(s, " ")
	s = mikanEpRangeTailRe.ReplaceAllString(s, "${1}")
	s = mikanQualityJunkRe.ReplaceAllString(s, "")
	s = mikanEpEndRe.ReplaceAllString(s, " ")
	s = mikanEpBareTailRe.ReplaceAllStringFunc(s, func(match string) string {
		if _, ok := mikanBareEpisode(match); ok {
			return " "
		}
		return match
	})

	s = mikanSpaceRe.ReplaceAllString(s, " ")
	return s
}

// mikanUsableTitle rejects empty, purely numeric/tag strings and lone season
// markers, so they never become a Candidate.
func mikanUsableTitle(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if len([]rune(s)) < 2 {
		return false
	}
	if !mikanHasLetter(s) {
		return false
	}
	// Chinese-only release tags ("简繁内封", "无修版") are not work names.
	if mikanTagOnlyRe.MatchString(s) {
		return false
	}
	if mikanQualityOnlyRe.MatchString(s) {
		return false
	}
	// Strip season markers; if nothing is left, the alias was just "S02" or
	// "第二季".
	rest := mikanSeasonMarkerRe.ReplaceAllString(s, "")
	rest = mikanEpSxxExxRe.ReplaceAllString(rest, "")
	rest = mikanEpCNRangeRe.ReplaceAllString(rest, "")
	rest = mikanEpCNRe.ReplaceAllString(rest, "")
	rest = mikanTrimTitleEdges(rest)
	rest = strings.Trim(rest, " ()（）[]【】{}")
	if strings.TrimSpace(rest) == "" {
		return false
	}
	return true
}

// mikanExtractEpisode returns the highest episode number in the title, or 0.
// Taking the max makes a batch range such as [01-11] report its last episode.
//
// It scans both the raw title and a copy with trailing []/() blocks removed:
// "某番 03 [1080P][简繁内封]" is a bare episode that only looks bare after the
// release tags are gone, while "[03][1080P]" is found by the raw bracket pass.
func mikanExtractEpisode(raw string) int {
	best := mikanExtractEpisodeFrom(raw)
	if stripped, _ := mikanTrimTailBrackets(raw); stripped != raw {
		if n := mikanExtractEpisodeFrom(stripped); n > best {
			best = n
		}
	}
	return best
}

func mikanExtractEpisodeFrom(raw string) int {
	best := 0
	take := func(n int) {
		if n > best {
			best = n
		}
	}

	for _, m := range mikanEpSxxExxRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			take(n)
		}
	}
	for _, m := range mikanEpCNRangeRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[2]); err == nil {
			take(n)
		}
	}
	for _, m := range mikanEpCNRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			take(n)
		}
	}
	for _, m := range mikanEpVolRe.FindAllStringSubmatch(raw, -1) {
		last := m[1]
		if m[2] != "" {
			last = m[2]
		}
		if n, err := strconv.Atoi(last); err == nil {
			take(n)
		}
	}
	for _, match := range mikanEpBracketRe.FindAllString(raw, -1) {
		if n, ok := mikanBracketEpisode(match); ok {
			take(n)
		}
	}
	for _, m := range mikanBatchPipeRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[2]); err == nil {
			take(n)
		}
	}
	for _, m := range mikanEpRangeTailRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[3]); err == nil {
			take(n)
		}
	}
	for _, m := range mikanEpTailRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[2]); err == nil {
			take(n)
		}
	}
	for _, match := range mikanEpBareTailRe.FindAllString(raw, -1) {
		if n, ok := mikanBareEpisode(match); ok {
			take(n)
		}
	}
	return best
}

// mikanBracketEpisode interprets a number-only bracket. Four-digit years are
// rejected: "(2026)" is a year, not episode 2026.
func mikanBracketEpisode(match string) (int, bool) {
	m := mikanEpBracketRe.FindStringSubmatch(match)
	if m == nil {
		return 0, false
	}
	value := m[1]
	if m[2] != "" {
		value = m[2]
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, false
	}
	if m[2] == "" && n >= 1900 && n <= 2100 {
		return 0, false
	}
	return n, true
}

// mikanBareEpisode interprets a bare trailing number, rejecting years.
func mikanBareEpisode(match string) (int, bool) {
	m := mikanEpBareTailRe.FindStringSubmatch(match)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	if n >= 1900 && n <= 2100 {
		return 0, false
	}
	return n, true
}

// mikanExtractSeason returns the highest season number >= 2 found anywhere in
// the raw title, or 0. It is used only to re-attach a season that the chosen
// alias omitted.
func mikanExtractSeason(raw string) int {
	best := 0
	take := func(n int) {
		if n >= 2 && n > best {
			best = n
		}
	}
	for _, m := range mikanSeasonJPRe.FindAllStringSubmatch(raw, -1) {
		if n, ok := mikanParseNumber(m[1]); ok {
			take(n)
		}
	}
	for _, m := range mikanSeasonSxxExxRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			take(n)
		}
	}
	for _, m := range mikanSeasonOrdinalRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			take(n)
		}
	}
	for _, m := range mikanSeasonENRe.FindAllStringSubmatch(raw, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			take(n)
		}
	}
	return best
}

// mikanSeasonSuffix renders a season number in the same style as the feed's
// Chinese titles (第三季).
func mikanSeasonSuffix(n int) string {
	return "第" + mikanChineseNumeral(n) + "季"
}

// mikanChineseNumeral renders 1-99 as a Chinese numeral.
func mikanChineseNumeral(n int) string {
	digits := []string{"", "一", "二", "三", "四", "五", "六", "七", "八", "九"}
	switch {
	case n <= 0 || n >= 100:
		return strconv.Itoa(n)
	case n < 10:
		return digits[n]
	case n == 10:
		return "十"
	case n < 20:
		return "十" + digits[n%10]
	case n%10 == 0:
		return digits[n/10] + "十"
	default:
		return digits[n/10] + "十" + digits[n%10]
	}
}

// mikanExtractYear finds a plausible broadcast year in the title.
func mikanExtractYear(raw string) int {
	for _, m := range mikanYearRe.FindAllStringSubmatch(raw, -1) {
		year, err := strconv.Atoi(m[1])
		if err != nil || year < 1950 || year > 2100 {
			continue
		}
		return year
	}
	return 0
}

// mikanOrigin defaults to JP and flags obvious Chinese-origin markers. Mikan
// does not expose origin metadata; this is a best-effort hint, not a promise.
func mikanOrigin(raw string) string {
	for _, marker := range []string{"国创", "国漫", "国产", "日配版"} {
		if strings.Contains(raw, marker) {
			return "CN"
		}
	}
	return "JP"
}

// mikanGroupKey normalizes a display title into the aggregation key. It keeps
// season numbers (different seasons are different works), unifies 第二季 /
// Season 2 / S2 / " 2" into 第N季, and drops all punctuation and spacing.
func mikanGroupKey(title string) string {
	s := mikanNormalizeSeasons(title)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		r = mikanFoldWidth(r)
		r = unicode.ToLower(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// mikanNormalizeSeasons rewrites every season marker into 第N季.
func mikanNormalizeSeasons(s string) string {
	s = mikanSeasonOrdinalRe.ReplaceAllString(s, "第${1}季")
	s = mikanSeasonENRe.ReplaceAllString(s, "第${1}季")
	s = mikanSeasonJPRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := mikanSeasonJPRe.FindStringSubmatch(m)
		if sub == nil {
			return m
		}
		if n, ok := mikanParseNumber(sub[1]); ok {
			return fmt.Sprintf("第%d季", n)
		}
		return m
	})
	s = mikanSeasonRomanRe.ReplaceAllStringFunc(s, func(m string) string {
		roman := strings.ToUpper(strings.TrimSpace(m))
		switch roman {
		case "II":
			return " 第2季"
		case "III":
			return " 第3季"
		case "IV":
			return " 第4季"
		case "V":
			return " 第5季"
		case "VI":
			return " 第6季"
		}
		return m
	})
	s = mikanTrailingSeasonCJKRe.ReplaceAllString(s, "${1}第${2}季")
	s = mikanTrailingSeasonLatinRe.ReplaceAllString(s, "${1}第${2}季")
	return s
}

// mikanParseNumber parses a decimal number or a Chinese numeral 1-99.
func mikanParseNumber(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n, n > 0
	}
	digits := map[rune]int{
		'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	rs := []rune(s)
	if len(rs) == 1 {
		n, ok := digits[rs[0]]
		return n, ok && n > 0
	}
	// Handle 十, 十X, X十, X十Y.
	tens, ones := 0, 0
	tensIdx := -1
	for i, r := range rs {
		if r == '十' {
			if tensIdx >= 0 {
				return 0, false
			}
			tensIdx = i
			continue
		}
		n, ok := digits[r]
		if !ok {
			return 0, false
		}
		if tensIdx < 0 {
			if tens != 0 {
				return 0, false
			}
			tens = n
		} else {
			ones = n
		}
	}
	if tensIdx < 0 {
		return 0, false
	}
	if tens == 0 {
		tens = 1
	}
	n := tens*10 + ones
	return n, n > 0
}

// mikanFoldWidth maps full-width ASCII (and the ideographic space) to the
// half-width equivalents used in the aggregation key.
func mikanFoldWidth(r rune) rune {
	switch {
	case r == '\u3000':
		return ' '
	case r >= '\uff01' && r <= '\uff5e':
		return r - 0xfee0
	default:
		return r
	}
}

// mikanTrimTitleEdges removes separator debris left behind by the passes above.
func mikanTrimTitleEdges(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, " \t\r\n-–—－~～|/\\、,，;；:")
	return strings.TrimSpace(s)
}

func mikanHasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			return true
		}
	}
	return false
}

func mikanHasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// mikanBracketPairs and mikanReverseBracketPairs are the bracket kinds release
// names use.
var mikanBracketPairs = map[rune]rune{
	'[': ']', '【': '】', '（': '）', '(': ')', '{': '}',
}

var mikanReverseBracketPairs = map[rune]rune{
	']': '[', '】': '【', '）': '（', ')': '(', '}': '{',
}

var (
	// Collapse runs of whitespace (including NBSP / ideographic space).
	mikanSpaceRe = regexp.MustCompile(`[ \t\r\n\x{00a0}\x{3000}]+`)

	// "中文 / English" aliases; a full-width slash only counts when spaced,
	// because [简／繁] uses it inside a tag.
	mikanAliasSepRe = regexp.MustCompile(`\s+/\s+|\s+／\s+`)

	mikanSlashAfterBracketRe = regexp.MustCompile(`([\]】）)])\s*/\s*`)

	// "三国志动画电影1-2.Sangokushi" is a CJK/Latin alias pair written with a
	// dot. Only split on a dot followed by an uppercase Latin word so version
	// numbers and file extensions survive.
	mikanDotAliasRe = regexp.MustCompile(`([\p{Han}\p{Hiragana}\p{Katakana}0-9])\s*\.\s*([A-Z])`)

	// A bare slash between CJK and Latin is an alias separator; between two
	// Latin words it may be a real slash (Fate/stay night).
	mikanCJKLatinSlashRe = regexp.MustCompile(`([\p{Han}\p{Hiragana}\p{Katakana}])\s*/\s*([A-Za-z0-9])`)
	mikanLatinCJKSlashRe = regexp.MustCompile(`([A-Za-z0-9])\s*/\s*([\p{Han}\p{Hiragana}\p{Katakana}])`)

	// Fansub group / release-team markers.
	mikanGroupKeywordRe = regexp.MustCompile(`(?i)字幕|汉化|翻譯|翻译|译制|压制|制作|工作组|工作室|发布|连载|组|社|raw|sub|acg|house|tvb|tv版`)

	// Episode markers.
	mikanEpSxxExxRe     = regexp.MustCompile(`(?i)\bS[0-9]{1,2}E([0-9]{1,4})(?:v[0-9]+)?\b`)
	mikanSeasonSxxExxRe = regexp.MustCompile(`(?i)\bS([0-9]{1,2})E[0-9]{1,4}`)
	mikanEpCNRangeRe    = regexp.MustCompile(`第\s*([0-9]{1,4})\s*[-~～]\s*([0-9]{1,4})\s*[话話集回]`)
	mikanEpCNRe         = regexp.MustCompile(`第\s*([0-9]{1,4})\s*[话話集回]`)
	mikanEpVolRe        = regexp.MustCompile(`(?i)\bvol\.?\s*([0-9]{1,4})(?:\s*[-~～]\s*([0-9]{1,4}))?`)
	mikanEpBracketRe    = regexp.MustCompile(`[\[\(【（]\s*([0-9]{1,4})(?:\s*[-~～]\s*([0-9]{1,4}))?\s*(?:v[0-9]+)?\s*(?:END|完)?\s*[\]\)】）]`)

	// "- 03" / "- 03v2" / "– 12 -", with the separator's neighbours captured
	// for replacement. A whitespace or CJK before the dash is required so
	// "U-17" survives.
	mikanEpTailRe = regexp.MustCompile(`(^|[\s\p{Han}])(?:[-–—－~～])\s*([0-9]{1,4})(?:v[0-9]+)?(?:\s*[-–—－]\s*)?($|[\s\[\(【（{])`)

	// "| 01-11" batch ranges, also when followed by "+SPx1" or release tags.
	mikanBatchPipeRe = regexp.MustCompile(`\s*\|\s*([0-9]{1,4})\s*[-~～]\s*([0-9]{1,4})(?:\+SP[0-9]*)?`)

	// A trailing episode range: "三国志动画电影1-2", "第01-11".
	mikanEpRangeTailRe = regexp.MustCompile(`(^|[\s.\p{Han}])([0-9]{1,3})\s*[-~～]\s*([0-9]{1,3})\s*$`)

	// Unbracketed release tags at the end, e.g. "... S02E04 1080p 日英双语".
	mikanQualityJunkRe = regexp.MustCompile(`(?i)\s+(?:1080p?|720p?|2160p?|480p|web-?dl|webrip|bdrip|bluray|hdtv|x26[45]|hevc|avc|aac|flac)\b.*$`)
	mikanQualityOnlyRe = regexp.MustCompile(`(?i)^(?:(?:web(?:-?dl|rip)?|bd(?:-?rip)?|blu-?ray|1080p|720p|2160p|480p|x26[45]|hevc|avc|aac|flac|opus|mkv|mp4|hdr|10bit|8bit|remux|hdtv|sub|chs|cht|jpn|end)(?:[\s._+/\-]+|$))+$`)

	// "第09话 END" leaves a dangling END after the episode is removed.
	mikanEpEndRe = regexp.MustCompile(`(?i)\s+(?:end|完|完结)\s*$`)

	// A bare trailing number: 03 (leading zero) or 49 (two digits), but not a
	// single-digit season suffix such as "... 2".
	mikanEpBareTailRe = regexp.MustCompile(`(?:^|\s)(0[0-9]{1,3}|[1-9][0-9]{1,3})(?:v[0-9]+)?\s*$`)

	// Season markers, used both to preserve them and to refuse a title that is
	// nothing but a season.
	mikanSeasonOrdinalRe       = regexp.MustCompile(`(?i)\b([0-9]{1,2})(?:st|nd|rd|th)\s+season\b`)
	mikanSeasonENRe            = regexp.MustCompile(`(?i)\b(?:season|s)\s*0*([0-9]{1,2})\b`)
	mikanSeasonJPRe            = regexp.MustCompile(`第\s*([0-9]{1,3}|[零〇一二两三四五六七八九十]{1,3})\s*[季期]`)
	mikanSeasonRomanRe         = regexp.MustCompile(`(?i)\s+(III|II|IV|VI|V)\s*$`)
	mikanTrailingSeasonCJKRe   = regexp.MustCompile(`([\p{Han}」』）)!！?？])\s*([1-9])\s*$`)
	mikanTrailingSeasonLatinRe = regexp.MustCompile(`([A-Za-z])\s+([1-9])\s*$`)

	mikanSeasonMarkerRe = regexp.MustCompile(`(?i)` +
		`第\s*(?:[0-9]{1,3}|[零〇一二两三四五六七八九十]{1,3})\s*[季期]` +
		`|(?:season\s*[0-9]{1,2})` +
		`|(?:S[0-9]{1,2})` +
		`|[0-9]{1,2}(?:st|nd|rd|th)\s+season`)

	// A title made only of release-tag words, e.g. "简繁内封" or "无修版".
	mikanTagOnlyRe = regexp.MustCompile(`(?i)^(?:简|繁|日|英|配|双语|内封|内嵌|字幕|无修|版|合集|全集|完|附|sp|sps)+$`)

	// Broadcast year: 1950-2099. Values below 1950 are resolutions/timecodes.
	mikanYearRe = regexp.MustCompile(`(?:^|[^0-9])((?:19[5-9][0-9])|(?:20[0-9]{2}))(?:[^0-9]|$)`)
)

var _ Source = (*MikanSource)(nil)
