package cms

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Episode name parsing.
//
// A CMS line does not declare which entry is episode N: the coordinate exists
// only in the free-text episode name ("第09集", "EP09", "S01E09", "09", or in
// many cases nothing at all). The old playback path used the array position
// (lines[ep-1]), which is exactly what breaks when a line starts at episode 8,
// skips an episode, or reorders entries. Playback therefore locates an episode
// by the number the name declares, and only falls back to position when the
// whole line carries no numbers (see internal/play locateEpisode).
//
// The parser is deliberately narrow: a name it cannot read is reported as
// KindNone, never guessed. Ranges ("第01-16集") are reported as KindRange
// because a season pack behind one entry would play from its first episode no
// matter which episode was requested.

// Episode name kinds returned by ParseEpisodeName.
const (
	// EpisodeKindNone means the name carries no episode coordinate.
	EpisodeKindNone = "none"
	// EpisodeKindDate means the name declared an air date instead of an episode
	// number (20250105 / 2025-01-05 / 第20250105期). A date is a coordinate of its
	// own: it is never read as an episode number, and it is not a position
	// either. Mapping it onto (season, episode) needs the target episode's air
	// date — the date-coordinate task owns that data (see EpisodeTarget).
	EpisodeKindDate = "date"
	// EpisodeKindSxxExx means the name declared season and episode, e.g. S01E09.
	EpisodeKindSxxExx = "sxxexx"
	// EpisodeKindNumbered means the name declared an episode number, e.g. 第09集 / EP09.
	EpisodeKindNumbered = "numbered"
	// EpisodeKindBare means the name is just the number, e.g. "09".
	EpisodeKindBare = "bare"
	// EpisodeKindRange means the name declares a span of episodes.
	EpisodeKindRange = "range"
)

// EpisodeName is one parsed episode name.
type EpisodeName struct {
	// Season is the season the name declared (0 = not declared).
	Season int
	// Number is the declared episode number (0 when Kind is not a number).
	Number int
	// Kind is one of the EpisodeKind* constants.
	Kind string
	// Date is the air date the name declared, normalized to "YYYYMMDD". Empty
	// when the name declared none. A name that carries both an explicit episode
	// label and a date (第09集 20250105) keeps the label as Kind/Number and
	// records the date here; the date is auxiliary evidence, never the coordinate.
	Date string
}

// DeclaresNumber reports whether the name pinned an episode number.
func (e EpisodeName) DeclaresNumber() bool {
	return e.Number > 0 && (e.Kind == EpisodeKindNumbered || e.Kind == EpisodeKindBare || e.Kind == EpisodeKindSxxExx)
}

// DeclaresDate reports whether the name is a date coordinate (KindDate). A
// numbered name that also carries a date is not a date coordinate: the label
// already pinned the episode.
func (e EpisodeName) DeclaresDate() bool {
	return e.Kind == EpisodeKindDate && e.Date != ""
}

var (
	// S01E09 / S01.E09 / s1e9 / S01E09E10 (the last one is a range and is
	// caught by the range check before this pattern applies).
	sxxexxPattern = regexp.MustCompile(`(?i)s\s*(\d{1,2})\s*[._\-\s]?\s*e\s*(\d+)`)
	// 第09集 / 第9话 / 第九回 / 第3期 / 第09
	numberedPattern = regexp.MustCompile(`第\s*([0-9]+|[一二三四五六七八九十]{1,4})\s*(?:集|话|話|回|期)?`)
	// EP09 / E09 / EP.9
	epPrefixPattern = regexp.MustCompile(`(?i)\b(?:ep|e)\s*[._\-]?\s*(\d{1,4})\b`)
	// Season markers inside an *episode name*: 第二季 / 第3部 and the English
	// "Season 2", plus a name that is nothing but S02. "PartN" is deliberately not
	// here: "上 Part1 / 下 Part2" are split episodes, not seasons, so line
	// labels use ParseSeasonMarker instead.
	//
	// They are recorded as Season and never as Number; a name that carries only a
	// marker declares no episode.
	episodeSeasonPatterns = []*regexp.Regexp{
		regexp.MustCompile(`第\s*([0-9]{1,2}|[一二三四五六七八九十]{1,2})\s*[季部]`),
		regexp.MustCompile(`(?i)\bseason\s*(\d{1,2})\b`),
		regexp.MustCompile(`(?i)^s(\d{1,2})$`),
	}
	// Season markers in a *line label* (vod_play_from): 第二季 / 第3部, Season 2,
	// Part1 ("第一部"), or an S0N token anywhere in the label. A line label is not an
	// episode, so these are scanned over the whole string — a range ("第二季
	// 01-16集") or a quality suffix ("S02 1080P") must not hide the season
	// at all.
	lineSeasonPatterns = []*regexp.Regexp{
		regexp.MustCompile(`第\s*([0-9]{1,2}|[一二三四五六七八九十]{1,2})\s*[季部]`),
		regexp.MustCompile(`(?i)\b(?:season|part)\s*(\d{1,2})\b`),
		// S0N / S2 as a token: not preceded by a letter/digit and not followed by a
		// digit, so "S02E01-16" yields 2 while "ms2" and "S02E" (no boundary) do not
		// accidentally read a different number.
		regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s\s*(\d{1,2})(?:[^0-9]|$)`),
	}
	// 09集 / 9话 at the start or after a separator, without 第.
	suffixNumberPattern = regexp.MustCompile(`(?:^|[\s._\-【\[(（])([0-9]{1,4})\s*(?:集|话|話|回|期)`)
	// A pure number, optionally with one of the usual decorations.
	bareNumberPattern = regexp.MustCompile(`^[0-9]{1,4}$`)
	// Air dates, the coordinate variety-show sites use instead of an episode number:
	// 20250105 / 第20250105期 / 20230827期, and the dashed 2025-01-05 /
	// 2025.01.05 / 2025/01/05 / 2025年1月5日 spellings. The boundaries keep a
	// date out of a longer digit run (a vod id is not a date).
	compactDatePattern = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)[0-9]{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12][0-9]|3[01]))(?:[^0-9]|$)`)
	dashedDatePattern  = regexp.MustCompile(`(?:^|[^0-9])(((?:19|20)[0-9]{2})[-._/年](0?[1-9]|1[0-2])[-._/月](0?[1-9]|[12][0-9]|3[01])日?)(?:[^0-9]|$)`)
	// YYMMDD, the short form variety sites put next to their own episode number:
	// 无限挑战 `E449.151010` (2015-10-10) and `第750期.250105` style names. The
	// month/day shape keeps an ordinary six-digit number out of this path, and the
	// boundaries keep it out of a longer digit run. Century: 00-68 → 20xx,
	// 69-99 → 19xx (shows are recent, so 151010 is 2015).
	shortDatePattern = regexp.MustCompile(`(?:^|[^0-9])([0-9]{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12][0-9]|3[01]))(?:[^0-9]|$)`)
	// Range forms: 第01-16集, 01-16集, E01-E16, S01E01-E16, and the season-pack
	// spellings 全16集 / 共16集. A single URL behind a span is not episode N; it
	// starts wherever the pack starts.
	rangePatterns = []*regexp.Regexp{
		regexp.MustCompile(`第\s*[0-9]{1,4}\s*[-~～—]\s*[0-9]{1,4}`),
		regexp.MustCompile(`[0-9]{1,4}\s*(?:[集话話回期]\s*)?[-~～—]\s*(?:第\s*)?[0-9]{1,4}\s*[集话話回期]`),
		regexp.MustCompile(`(?i)ep?[0-9]{1,4}\s*[-~～—]\s*(?:(?:s[0-9]{1,2})?ep?)?[0-9]{1,4}\b`),
		regexp.MustCompile(`(?i)\bs[0-9]{1,2}e[0-9]{1,4}e[0-9]{1,4}\b`),
		regexp.MustCompile(`(?:全|共)\s*[0-9]{1,4}\s*(?:集|话|話|回|期)`),
	}
)

// ParseEpisodeName reads the episode coordinate out of one CMS episode name.
//
// Covered forms (case-insensitive, full-width digits normalized first):
//
//	S01E09 / s1e9          → Season 1, Number 9, KindSxxExx
//	第09集 / 第九话 / 第9期 → Number 9, KindNumbered
//	EP09 / E09             → Number 9, KindNumbered
//	09集 / 09话            → Number 9, KindNumbered
//	09 / 9                 → Number 9, KindBare
//	第01-16集 / E01-E16    → KindRange (a span, not a coordinate)
//	第二季 / 第3部 / Season 2 / S02 → Season only, KindNone
//	Part1 in an episode name → KindNone (a split episode, not a season)
//	正片 / 高清 / anything else → KindNone
//
// A name that carries several different numbers ("第09集 预告") resolves to the
// first explicit marker; a range anywhere in the name wins over a single number,
// because the entry then stands for more than one episode.
func ParseEpisodeName(raw string) EpisodeName {
	text := strings.TrimSpace(raw)
	if text == "" {
		return EpisodeName{Kind: EpisodeKindNone}
	}
	text = fullWidthDigits.Replace(text)

	// A date must be read before the episode-number patterns: the 第20250105期
	// spelling used to be read as "episode 2025" by the old 第N pattern,
	// which is a made-up coordinate. An explicit label elsewhere in the same name
	// (第09集 20250105) still wins; the date is then recorded alongside it.
	if date, rest, ok := extractDate(text); ok {
		marker := parseEpisodeCoordinates(rest)
		if marker.Kind == EpisodeKindRange {
			return marker
		}
		if marker.DeclaresNumber() {
			marker.Date = date
			return marker
		}
		// A date is the coordinate, but the name may still declare a season
		// ("第二季 第20250105期" / "S02 20250105"). Dropping it made a date match
		// bypass season evidence: a season-2 entry could answer a season-1
		// request just because its broadcast date was the one asked for.
		return EpisodeName{Season: marker.Season, Kind: EpisodeKindDate, Date: date}
	}
	return parseEpisodeCoordinates(text)
}

// parseEpisodeCoordinates reads the episode/season coordinates out of a name
// whose date, if any, has already been cut out.
func parseEpisodeCoordinates(text string) EpisodeName {
	text = strings.TrimSpace(text)
	// A 第N季/第N部 marker is a season coordinate. It must be read before the
	// 第N集 pattern (which makes the suffix optional), otherwise "第二季" became
	// episode 2 and "第二季 第05集" collapsed the whole line onto one number.
	declaredSeason := seasonFromPatterns(text, episodeSeasonPatterns)
	if hasEpisodeRange(text) {
		if match := sxxexxPattern.FindStringSubmatch(text); match != nil && declaredSeason == 0 {
			declaredSeason, _ = strconv.Atoi(match[1])
		}
		return EpisodeName{Season: declaredSeason, Kind: EpisodeKindRange}
	}
	if match := sxxexxPattern.FindStringSubmatch(text); match != nil {
		if season, err := strconv.Atoi(match[1]); err == nil {
			if number, ok := episodeNumber(match[2]); ok {
				return EpisodeName{Season: season, Number: number, Kind: EpisodeKindSxxExx}
			}
		}
	}
	// Skip 第N matches that are followed by 季/部 (the marker itself).
	for _, loc := range numberedPattern.FindAllStringSubmatchIndex(text, -1) {
		if followedBySeasonSuffix(text[loc[1]:]) {
			continue
		}
		if number, ok := episodeNumber(text[loc[2]:loc[3]]); ok {
			if declaredSeason > 0 {
				return EpisodeName{Season: declaredSeason, Number: number, Kind: EpisodeKindNumbered}
			}
			return EpisodeName{Number: number, Kind: EpisodeKindNumbered}
		}
	}
	if match := epPrefixPattern.FindStringSubmatch(text); match != nil {
		if number, ok := episodeNumber(match[1]); ok {
			return EpisodeName{Season: declaredSeason, Number: number, Kind: EpisodeKindNumbered}
		}
	}
	if match := suffixNumberPattern.FindStringSubmatch(text); match != nil {
		if number, ok := episodeNumber(match[1]); ok {
			return EpisodeName{Season: declaredSeason, Number: number, Kind: EpisodeKindNumbered}
		}
	}
	if bareNumberPattern.MatchString(text) {
		if number, ok := episodeNumber(text); ok {
			return EpisodeName{Number: number, Kind: EpisodeKindBare}
		}
	}
	if declaredSeason > 0 {
		// A season marker alone: a season coordinate, no episode coordinate.
		return EpisodeName{Season: declaredSeason, Kind: EpisodeKindNone}
	}
	return EpisodeName{Kind: EpisodeKindNone}
}

// extractDate finds an air date in an episode name and returns it normalized to
// "YYYYMMDD" plus the name with the date removed (so a label next to the date is
// still parsed). ok is false when the name carries no valid date: an
// impossible 20251399 is not a date, it is an unreadable name.
func extractDate(text string) (date, rest string, ok bool) {
	if match := compactDatePattern.FindStringSubmatchIndex(text); match != nil {
		// Group 1 is the date itself; the surrounding groups are the boundary
		// characters, which stay in place.
		if normalized, valid := normalizeDate(text[match[2]:match[3]]); valid {
			return normalized, text[:match[2]] + " " + text[match[3]:], true
		}
	}
	if match := shortDatePattern.FindStringSubmatchIndex(text); match != nil {
		if normalized, valid := normalizeShortDate(text[match[2]:match[3]]); valid {
			return normalized, text[:match[2]] + " " + text[match[3]:], true
		}
	}
	if match := dashedDatePattern.FindStringSubmatchIndex(text); match != nil {
		// Groups 2/3/4 are year, month and day, which the separators (and the
		// 年月日 spellings) split apart. The whole date is group 1.
		year, month, day := text[match[4]:match[5]], text[match[6]:match[7]], text[match[8]:match[9]]
		if normalized, valid := normalizeDateParts(year, month, day); valid {
			return normalized, text[:match[2]] + " " + text[match[3]:], true
		}
	}
	return "", text, false
}

// normalizeDateParts validates a split date (2026, 1, 4) and returns "YYYYMMDD".
// time.Parse is the calendar check: 20250230 is not a date.
func normalizeDateParts(year, month, day string) (string, bool) {
	pad := func(raw string, width int) (string, bool) {
		value, err := strconv.Atoi(raw)
		if err != nil {
			return "", false
		}
		text := strconv.Itoa(value)
		for len(text) < width {
			text = "0" + text
		}
		return text, true
	}
	y, okY := pad(year, 4)
	m, okM := pad(month, 2)
	d, okD := pad(day, 2)
	if !okY || !okM || !okD {
		return "", false
	}
	return normalizeDate(y + m + d)
}

// NormalizeAirDate reads a metadata air date ("2024-04-07", "20240407") into
// the "YYYYMMDD" form ParseEpisodeName reports. It is the entry point: the
// date-coordinate task resolves TMDB's air_date here and hands the result to
// EpisodeTarget.AirDate, which is what lets a date-named line be located.
func NormalizeAirDate(raw string) (string, bool) {
	text := strings.TrimSpace(fullWidthDigits.Replace(raw))
	if text == "" {
		return "", false
	}
	for _, layout := range []string{"2006-01-02", "20060102", "2006.01.02", "2006/01/02"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed.Format("20060102"), true
		}
	}
	return "", false
}

// normalizeShortDate turns a YYMMDD run into YYYYMMDD with a POSIX-style
// century pivot (00-68 → 20xx, 69-99 → 19xx). The calendar check is the same
// time.Parse used everywhere else: 151032 is not a date.
func normalizeShortDate(raw string) (string, bool) {
	if len(raw) != 6 {
		return "", false
	}
	yy, err := strconv.Atoi(raw[:2])
	if err != nil {
		return "", false
	}
	century := 2000
	if yy >= 69 {
		century = 1900
	}
	return normalizeDate(strconv.Itoa(century+yy) + raw[2:])
}

// normalizeDate validates an eight-digit date and returns it unchanged.
func normalizeDate(raw string) (string, bool) {
	digits := make([]rune, 0, 8)
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			digits = append(digits, r)
		}
	}
	if len(digits) != 8 {
		return "", false
	}
	compact := string(digits)
	if _, err := time.Parse("20060102", compact); err != nil {
		return "", false
	}
	return compact, true
}

// ParseSeasonMarker reads the season a *line label* declares, e.g. "第二季",
// "S02 1080P", "Season 2 01-16集", "线路 S2" or "Part1" (第一部). It returns 0 when
// the label carries no season.
//
// It exists because a line label is not an episode name: the episode parser stops
// at a range ("第二季 01-16集" → KindRange, no season) and only accepted a whole-
// string S02, so a line that named its season together with a range or a quality
// suffix lost the evidence and could answer another season.
// Parsing the two separately keeps "上 Part1 / 下 Part2" split episodes from being
// read as seasons.
func ParseSeasonMarker(raw string) int {
	text := fullWidthDigits.Replace(strings.TrimSpace(raw))
	if text == "" {
		return 0
	}
	return seasonFromPatterns(text, lineSeasonPatterns)
}

// seasonFromPatterns returns the first season a pattern list declares in text.
func seasonFromPatterns(text string, patterns []*regexp.Regexp) int {
	for _, pattern := range patterns {
		match := pattern.FindStringSubmatch(text)
		if match == nil {
			continue
		}
		if season, ok := episodeNumber(match[1]); ok {
			return season
		}
	}
	return 0
}

// followedBySeasonSuffix reports whether the text right after a 第N match starts
// with 季/部. It is how "第2季" is kept out of the episode-number path without a
// regexp lookahead (Go's regexp does not support one).
func followedBySeasonSuffix(rest string) bool {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return false
	}
	switch []rune(rest)[0] {
	case '季', '部':
		return true
	default:
		return false
	}
}

// hasEpisodeRange reports whether the name declares a span of episodes.
func hasEpisodeRange(text string) bool {
	for _, pattern := range rangePatterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}

// episodeNumber parses an ASCII or Chinese numeral into an episode number. It
// reuses the same Chinese-numeral reader as the remarks parser so "第九集" and
// "第9集" cannot disagree.
func episodeNumber(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if value, err := strconv.Atoi(raw); err == nil {
		if value <= 0 || value > 9999 {
			return 0, false
		}
		return value, true
	}
	value, ok := chineseNumber(raw)
	if !ok || value <= 0 || value > 9999 {
		return 0, false
	}
	return value, true
}
