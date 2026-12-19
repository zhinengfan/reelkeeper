package selector

import (
	"slices"
	"strings"
	"unicode"
)

// Region canonicalization.
//
// CMS vod_area is free text: "韩国" / "KR" / "Korea" / "韩剧" all appear in the
// wild, co-productions write "韩国 / 中国香港", and some sites leave it empty.
// Comparing raw strings either misses real conflicts ("韩国" vs "Korea") or
// invents them ("港台" vs "中国香港").
//
// Two questions are answered here, and they need different precision:
//
//   - AreaCode: "what region does this label name first?" — one code or "". It is
//     the scoring/discovery answer (area_match bonus, internal/discover's
//     CMSOriginFromArea), where a wrong guess only costs or gains points.
//   - areaCodes: "which regions does this label actually name?" — the set of
//     distinct codes. It is what the *hard* conflict rule uses, because a hard
//     elimination must rest on an unambiguous single region: a co-production
//     label that includes the target region must not be eliminated, and a label
//     that cannot be reduced to one region is missing evidence.
//
// This table is the single region vocabulary for the platform (AreaForOrigin,
// both answers above, and internal/discover). It is not a country database: a
// label it cannot place stays unknown, never a conflict.
func AreaCode(raw string) string {
	area := strings.ToUpper(strings.TrimSpace(raw))
	if area == "" {
		return ""
	}
	// A bare ISO code is accepted as-is (registry origin, operator input).
	if code := normalizeAreaCode(area); originAreas[code] != "" {
		return code
	}
	// Table order is the priority: Hong Kong / Taiwan (which also contain
	// 「中国」) and China's mainland before the generic spellings.
	for _, pattern := range areaPatterns {
		if findAreaNeedle(area, pattern) >= 0 {
			return pattern.code
		}
	}
	return ""
}

// areaPattern is one recognized spelling of a region.
type areaPattern struct {
	needle string // matched against the upper-cased label
	code   string
	// token requires ASCII word boundaries. Only short codes need it: bare "UK"
	// would otherwise match "Ukraine" and claim it as the United Kingdom.
	token bool
}

// areaPatterns is the region vocabulary. Compound spellings ("中国香港") precede
// the parts they contain so one label resolves to one region.
var areaPatterns = []areaPattern{
	{"中国香港", "HK", false}, {"香港", "HK", false},
	{"HONG KONG", "HK", false}, {"HONGKONG", "HK", false},
	{"中国台湾", "TW", false}, {"中国台灣", "TW", false},
	{"台湾", "TW", false}, {"台灣", "TW", false}, {"TAIWAN", "TW", false},
	{"韩国", "KR", false}, {"韩剧", "KR", false}, {"韩", "KR", false},
	{"SOUTH KOREA", "KR", false}, {"KOREA", "KR", false},
	{"日本", "JP", false}, {"JAPAN", "JP", false},
	{"中国大陆", "CN", false}, {"中国", "CN", false}, {"大陆", "CN", false}, {"内地", "CN", false}, {"国产", "CN", false},
	{"CHINA", "CN", false}, {"MAINLAND CHINA", "CN", false}, {"MAINLAND", "CN", false},
	{"美国", "US", false}, {"USA", "US", false},
	{"UNITED STATES OF AMERICA", "US", false}, {"UNITED STATES", "US", false}, {"AMERICA", "US", false},
	{"英国", "GB", false}, {"UK", "GB", true}, {"UNITED KINGDOM", "GB", false},
	{"法国", "FR", false}, {"FRANCE", "FR", false},
	{"德国", "DE", false}, {"GERMANY", "DE", false},
	{"泰国", "TH", false}, {"THAILAND", "TH", false},
	{"印度", "IN", false}, {"INDIA", "IN", false},
	{"西班牙", "ES", false}, {"SPAIN", "ES", false},
	{"意大利", "IT", false}, {"ITALY", "IT", false},
}

// AreaForOrigin supplies the CMS query region for a registry country code.
func AreaForOrigin(code string) string {
	return originAreas[normalizeAreaCode(strings.ToUpper(strings.TrimSpace(code)))]
}

var originAreas = map[string]string{
	"CN": "中国大陆", "KR": "韩国", "US": "美国", "JP": "日本", "HK": "中国香港", "TW": "中国台湾",
	"TH": "泰国", "GB": "英国", "FR": "法国", "IN": "印度", "DE": "德国", "ES": "西班牙", "IT": "意大利",
}

// findAreaNeedle returns the index of the first acceptable occurrence of the
// pattern in the upper-cased label, or -1.
func findAreaNeedle(area string, pattern areaPattern) int {
	if !pattern.token {
		return strings.Index(area, pattern.needle)
	}
	for offset := 0; offset < len(area); {
		index := strings.Index(area[offset:], pattern.needle)
		if index < 0 {
			return -1
		}
		index += offset
		if !asciiLetterBefore(area, index) && !asciiLetterAt(area, index+len(pattern.needle)) {
			return index
		}
		offset = index + len(pattern.needle)
	}
	return -1
}

// asciiLetterBefore reports whether the byte before index is an ASCII letter.
func asciiLetterBefore(text string, index int) bool {
	return index > 0 && isASCIILetter(text[index-1])
}

// asciiLetterAt reports whether the byte at index is an ASCII letter.
func asciiLetterAt(text string, index int) bool {
	return index >= 0 && index < len(text) && isASCIILetter(text[index])
}

// isASCIILetter reports whether b is A-Z or a-z.
func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// areaCodes requires a complete region label before using it as hard evidence.
// A recognizable substring (印度 in 印度尼西亚) is insufficient. An unknown
// member of a co-production also prevents a single-region conclusion.
func areaCodes(raw string) []string {
	parts := strings.FieldsFunc(strings.ToUpper(raw), func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSymbol(r)
	})
	var codes []string
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		code := explicitAreaCode(name)
		if code == "" {
			return nil
		}
		if !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	return codes
}

func explicitAreaCode(name string) string {
	code := normalizeAreaCode(name)
	if originAreas[code] != "" {
		return code
	}
	for _, pattern := range areaPatterns {
		if name == pattern.needle {
			return pattern.code
		}
	}
	return ""
}

// normalizeAreaCode folds the UK alias onto GB so "UK" and "GB" compare equal.
func normalizeAreaCode(code string) string {
	if code == "UK" {
		return "GB"
	}
	return code
}

// regionConflict is the hard-filter rule: it fires only when both sides name
// exactly one region and those regions differ.
//
// It deliberately does not fire when either side is unknown or multi-region:
//   - "韩国 / 中国香港" (a co-production) contains the target KR, so eliminating it
//     would drop a correct entry — a label with several regions is not evidence
//     of a different single region;
//   - an unknown label ("港台", "Ukraine") is missing evidence, never a conflict.
//
// The single-region case is what the field report pinned down: 「黑暗荣耀」 2022 韩国 vs 2024
// 中国大陆 are both single-region labels and do conflict.
func regionConflict(wanted, have string) bool {
	left, right := areaCodes(wanted), areaCodes(have)
	if len(left) != 1 || len(right) != 1 {
		return false
	}
	return left[0] != right[0]
}

// regionText renders a region for an elimination reason, falling back to the raw
// label when it is not recognized.
func regionText(raw string) string {
	raw = strings.TrimSpace(raw)
	if code := AreaCode(raw); code != "" {
		return raw + "(" + code + ")"
	}
	return raw
}
