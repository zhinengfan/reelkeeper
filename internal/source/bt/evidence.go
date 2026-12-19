package bt

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// This file turns a release name / indexer metadata into the identity evidence
// internal/select needs (the BT relevance hard filter):
//
//   - year   — a delimited four-digit year in the release name;
//   - season — the seasons the release says it covers (S01, S01-S02, 第2季);
//   - type   — the indexer's newznab category (5000s = TV, 2000s = movies).
//
// Every value here is deliberately "absent when unsure": a release name that
// says nothing about the year/season/type yields the zero value, and the engine
// treats that as missing evidence, not as a conflict. Guessing would push the
// same wrong release through the gate with made-up facts.

// maxReleaseYear / minReleaseYear bound what may be read as a year. Anything
// else in a release name is a resolution (2160p), a codec or a title number.
const (
	minReleaseYear = 1900
	maxReleaseYear = 2099
)

// reSeasonRange matches S01-S02 / S01-02 (the usual shape of a two-season pack).
var reSeasonRange = regexp.MustCompile(`(?i)(^|[^a-z0-9])s([0-9]+)[ ._-]*[-~至到][ ._-]*s?([0-9]+)(?:e[0-9]|[^a-z0-9]|$)`)

// reChineseSeasonRange matches 第1-2季 / 1-2季.
var reChineseSeasonRange = regexp.MustCompile(`第?\s*([0-9]+)\s*[-~至到]\s*([0-9]+)\s*季`)

// A single season marker supports at most two digits, so expansion is bounded
// by the same limit and never truncates a valid range.
const maxReleaseSeason = 99

// ParseReleaseYear returns the year a release name states, or 0 when it states
// none. trustedTitles are the names already accepted as the same work: a
// four-digit number inside one of them ("1923", "2012") is part of the title,
// not a release year.
func ParseReleaseYear(title string, trustedTitles []string) int {
	normalized := make([]string, 0, len(trustedTitles))
	for _, trusted := range trustedTitles {
		if name := selector.Normalize(trusted); name != "" {
			normalized = append(normalized, name)
		}
	}
	for index := 0; index+4 <= len(title); index++ {
		digits := title[index : index+4]
		if !isFourDigits(digits) {
			continue
		}
		// The number must stand on its own: no ASCII alnum immediately before or
		// after it. That keeps "2160p", "10800p" and "1920x1080" out, while
		// "2019.", "2019年" and "[2019]" count.
		if index > 0 && isASCIIAlnum(title[index-1]) {
			continue
		}
		if index+4 < len(title) && isASCIIAlnum(title[index+4]) {
			continue
		}
		year, err := strconv.Atoi(digits)
		if err != nil || year < minReleaseYear || year > maxReleaseYear {
			index += 3
			continue
		}
		if yearIsPartOfTitle(digits, normalized) {
			index += 3
			continue
		}
		return year
	}
	return 0
}

// isFourDigits reports whether raw is exactly four ASCII digits.
func isFourDigits(raw string) bool {
	if len(raw) != 4 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
}

// isASCIIAlnum reports whether b is an ASCII letter or digit. Bytes of a
// multi-byte UTF-8 rune are >= 0x80 and count as separators, which is what makes
// "2024年" and "剧2024" readable.
func isASCIIAlnum(b byte) bool {
	switch {
	case b >= '0' && b <= '9':
		return true
	case b >= 'a' && b <= 'z':
		return true
	case b >= 'A' && b <= 'Z':
		return true
	default:
		return false
	}
}

// yearIsPartOfTitle reports whether the digits occur inside a trusted title.
func yearIsPartOfTitle(digits string, normalizedTitles []string) bool {
	for _, name := range normalizedTitles {
		if strings.Contains(name, digits) {
			return true
		}
	}
	return false
}

// SeasonsForTitle returns the seasons a release name says it covers, sorted and
// unique. An empty result means "the name does not say" — the engine treats it
// as missing evidence, never as a conflict.
func SeasonsForTitle(title string) []int {
	seasons := make(map[int]struct{}, 2)
	foundRange := false
	addRange := func(first, last string) {
		foundRange = true
		start, end := atoiSafe(first), atoiSafe(last)
		if len(first) > 2 || len(last) > 2 || start <= 0 || end > maxReleaseSeason {
			return
		}
		for season := start; season <= end; season++ {
			seasons[season] = struct{}{}
		}
	}
	for _, match := range reSeasonRange.FindAllStringSubmatch(title, -1) {
		addRange(match[2], match[3])
	}
	for _, match := range reChineseSeasonRange.FindAllStringSubmatch(title, -1) {
		addRange(match[1], match[2])
	}
	// A single marker (S01E01, 第2季, Season 3) is not a range; parseEpisode is
	// the one place that knows every spelling it supports.
	if !foundRange {
		if info := parseEpisode(title); info.HasSeason && info.Season > 0 {
			seasons[info.Season] = struct{}{}
		}
	}
	if len(seasons) == 0 {
		return nil
	}
	ordered := make([]int, 0, len(seasons))
	for season := range seasons {
		ordered = append(ordered, season)
	}
	sort.Ints(ordered)
	return ordered
}

// MediaTypeForCategories maps newznab category ids onto the engine's media type.
// Only unambiguous evidence counts: a release with no category, or with both TV
// and movie categories, reports "" (unknown).
func MediaTypeForCategories(categories []int) string {
	tv, movie := false, false
	for _, id := range categories {
		switch {
		case id >= 5000 && id < 6000:
			tv = true
		case id >= 2000 && id < 3000:
			movie = true
		}
	}
	switch {
	case tv && !movie:
		return "tv"
	case movie && !tv:
		return "movie"
	default:
		return ""
	}
}

func atoiSafe(raw string) int {
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return value
}
