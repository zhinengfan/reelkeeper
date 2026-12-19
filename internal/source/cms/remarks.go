package cms

import (
	"regexp"
	"strings"
)

// Episode-count parsing of vod_remarks.
//
// A CMS entry does not declare a structured episode count: the only place a site
// says "更新至15集" / "全16集" / "已完结" is the free-text remarks column. That
// string decides whether writing ep=16 is safe. A site that carries 8 episodes
// but advertises a TMDB total of 16 would produce eight dead strm files, which
// is exactly the 404 this check exists to prevent, so the count is parsed from the
// remarks and cross-checked against the play URLs (see MaxEpisodes).
//
// The parser is deliberately additive (it never rejects a string it did not
// learn about): callers treat "not found" as unknown, never as zero episodes.

var (
	// "更新至15集" / "全16集" / "第8集" / "12集全". Taking the largest number
	// followed by 集 is what makes "1-16集" and "共16集，更新至15集" resolve to the
	// season total instead of the last progress marker.
	arabicEpisodeCount = regexp.MustCompile(`([0-9]{1,4})\s*集`)
	// "更新至十六集": some sites spell the number out.
	chineseEpisodeCount = regexp.MustCompile(`([一二三四五六七八九十]{1,4})\s*集`)
	// A season suffix is captured even across whitespace so "共4 季" is excluded.
	arabicTotal = regexp.MustCompile(`(?:全|共)\s*([0-9]{1,4})(?:\s*(季)|[话話期回\s\p{P}]|$)`)
	// Full-width digits are normalized first so １６集 means the same as 16集.
	fullWidthDigits = strings.NewReplacer(
		"０", "0", "１", "1", "２", "2", "３", "3", "４", "4",
		"５", "5", "６", "6", "７", "7", "８", "8", "９", "9",
	)
)

// EpisodeCountFromRemarks extracts the episode count a CMS remarks field
// advertises. The second result reports whether a count was found at all; false
// means "the remarks do not say", and the caller must fall back to another
// signal (play URLs) or to the TMDB total — never to zero.
//
// Covered spellings:
//
//	更新至15集 / 更新到15集 / 更新第15集 / 第15集      → 15
//	全16集 / 共16集 / 完结16集 / 16集全 / 已完结16集    → 16
//	全16 / 共16                                        → 16
//	更新至十六集 / 全十六集                             → 16
//	１６集                                              → 16
//
// Anything without a number ("已完结", "高清", "4K", "1080P") returns (0, false).
func EpisodeCountFromRemarks(remarks string) (int, bool) {
	text := fullWidthDigits.Replace(strings.TrimSpace(remarks))
	if text == "" {
		return 0, false
	}
	best := 0
	for _, match := range arabicEpisodeCount.FindAllStringSubmatch(text, -1) {
		if count := atoiEpisodeCount(match[1]); count > best {
			best = count
		}
	}
	for _, match := range chineseEpisodeCount.FindAllStringSubmatch(text, -1) {
		if count, ok := chineseNumber(match[1]); ok && count > best {
			best = count
		}
	}
	for _, match := range arabicTotal.FindAllStringSubmatch(text, -1) {
		if match[2] == "" {
			best = max(best, atoiEpisodeCount(match[1]))
		}
	}
	if best <= 0 || best > 9999 {
		return 0, false
	}
	return best, true
}

// atoiEpisodeCount parses an ASCII digit run into an episode count. Anything
// outside 1..9999 is zero: "0集" or a year-like "2024" would be nonsense.
func atoiEpisodeCount(raw string) int {
	value := 0
	for _, digit := range raw {
		if digit < '0' || digit > '9' {
			return 0
		}
		value = value*10 + int(digit-'0')
		if value > 9999 {
			return 0
		}
	}
	if value <= 0 {
		return 0
	}
	return value
}

// chineseNumber converts a Chinese numeral up to 99 ("十", "十五", "二十",
// "二十三") into its value. Bigger forms (百/千) and malformed strings are
// rejected, which is fine: a season with more than 99 episodes is not what this
// project materializes.
func chineseNumber(raw string) (int, bool) {
	digits := map[rune]int{
		'一': 1, '二': 2, '三': 3, '四': 4, '五': 5,
		'六': 6, '七': 7, '八': 8, '九': 9,
	}
	runes := []rune(raw)
	if len(runes) == 0 || len(runes) > 3 {
		return 0, false
	}
	ten := -1
	for i, r := range runes {
		if r == '十' {
			ten = i
		}
	}
	if ten < 0 {
		if len(runes) != 1 {
			return 0, false
		}
		value, ok := digits[runes[0]]
		return value, ok
	}
	tens := 1
	ones := 0
	if ten > 0 {
		value, ok := digits[runes[ten-1]]
		if !ok {
			return 0, false
		}
		tens = value
	}
	if ten < len(runes)-1 {
		value, ok := digits[runes[ten+1]]
		if !ok {
			return 0, false
		}
		ones = value
	}
	if ten > 1 || ten < len(runes)-2 {
		return 0, false
	}
	return tens*10 + ones, true
}
