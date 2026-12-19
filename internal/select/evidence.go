package selector

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file is the title side of the BT relevance hard-filter gate.
//
// The engine has always scored a "title tier" (exact / prefix / contains) and
// used TierNone as the require_title gate. That is enough when the source was
// *searched by that keyword* (CMS) — a site answer that does not contain the
// keyword is a different entry. It is not enough for BT, where:
//
//   - the release name says "Dark.Glory.S01.1080p" and never repeats the
//     Chinese title (which is why selection.bt.yaml shipped require_title:
//     false, i.e. no title gate at all);
//   - Prowlarr's indexers are mostly English/Japanese site catalogs, so the
//     Chinese query itself returns noise ("谷雨" once returned
//     "APPLES (2026) … 谷雨街后巷 …", another work).
//
// A torrent library therefore needs *trusted names* for the work (the operator's
// --title, the registry's name_zh / name_en from TMDB, an operator-confirmed
// alias) and a check that the release actually names one of them as a unit,
// rather than merely containing the characters somewhere inside a longer word.
// That is `Filters.RequireAlias` + Query.Aliases; the CMS behaviour (a single
// keyword, containment) is untouched.

// titleRef is one trusted name for the work being searched: the raw text (for
// messages) and its Normalize form (for tier computation).
type titleRef struct {
	raw        string
	normalized string
}

// queryTitles returns the trusted names, in query order, without duplicates.
// Query.Title is always first, so a candidate that matches it never depends on
// an alias being present.
func queryTitles(q Query) []titleRef {
	refs := make([]titleRef, 0, len(q.Aliases)+1)
	seen := make(map[string]struct{}, len(q.Aliases)+1)
	for _, raw := range append([]string{q.Title}, q.Aliases...) {
		raw = strings.TrimSpace(raw)
		normalized := Normalize(raw)
		if normalized == "" {
			continue
		}
		key := strings.ToLower(raw)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		refs = append(refs, titleRef{raw: raw, normalized: normalized})
	}
	return refs
}

// matchTitle returns the best title tier over every trusted name, plus the name
// that produced it. With a single name it is exactly titleTier, which is why
// every CMS rule and error line is unchanged.
func matchTitle(refs []titleRef, title string) (int, titleRef) {
	bestTier, bestRef := TierNone, titleRef{}
	for _, ref := range refs {
		tier := titleTier(ref.normalized, title)
		if tier > bestTier {
			bestTier, bestRef = tier, ref
		}
	}
	return bestTier, bestRef
}

// trustedTitlesText lists the trusted names for a failure message. It is capped
// so one alias-heavy title cannot push the candidate table off the screen.
func trustedTitlesText(refs []titleRef) string {
	const maxShown = 3
	names := make([]string, 0, maxShown)
	for i, ref := range refs {
		if i == maxShown {
			names = append(names, "…")
			break
		}
		names = append(names, ref.raw)
	}
	return strings.Join(names, " / ")
}

// delimitedEvidence reports whether candidateTitle names one of the trusted
// titles as a delimited unit, and returns that name.
//
// "Delimited" is the whole point: the match must not be glued into a longer
// word of the same script. "谷雨" is a hit in "谷雨.S01.1080p" and in "【谷雨】"
// but not in "谷雨街后巷" (another work whose name merely starts with the same
// two characters). Latin names work the same way: "The Untamed" matches
// "The.Untamed.2019.S01", not "The.Silent.Stormtrooper".
//
// A recognized technical suffix may touch the name, as in "某剧S01E01".
func delimitedEvidence(candidateTitle string, refs []titleRef) (string, bool) {
	for _, ref := range refs {
		if delimitedMatch(candidateTitle, ref.raw) {
			return ref.raw, true
		}
	}
	return "", false
}

// delimitedMatch applies delimitedEvidence to one trusted name.
func delimitedMatch(candidateTitle, name string) bool {
	pattern := namePattern(name)
	if pattern == "" {
		return false
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		// An uncompilable name cannot prove anything; require_alias then reports
		// "no evidence" instead of crashing a fetch.
		return false
	}
	for _, loc := range compiled.FindAllStringIndex(candidateTitle, -1) {
		suffix := candidateTitle[loc[1]:]
		if !isWordRune(lastRuneBefore(candidateTitle, loc[0])) &&
			(!isWordRune(firstRuneAt(suffix, 0)) || gluedReleaseSuffix.MatchString(suffix)) {
			return true
		}
	}
	return false
}

// namePattern turns a trusted name into a case-insensitive regexp that tolerates
// any separator between its words: "The Untamed" matches "The.Untamed",
// "The_Untamed" and "The Untamed". Separators are consumed only *between* the
// name's own runs, so the pattern never jumps over another letter or digit.
func namePattern(name string) string {
	runs := wordRuns(strings.TrimSpace(name))
	if len(runs) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(runs))
	for _, run := range runs {
		quoted = append(quoted, regexp.QuoteMeta(run))
	}
	return "(?i)" + strings.Join(quoted, `[^\p{L}\p{N}]*`)
}

// wordRuns splits text into runs of letters/digits ("The Untamed.S01" →
// ["The","Untamed","S01"]). Latin, CJK and digits are all word runes: a Chinese
// title is one run, which is what makes "谷雨街后巷" a single word.
func wordRuns(text string) []string {
	runs := make([]string, 0, 4)
	var current strings.Builder
	for _, r := range text {
		if isWordRune(r) {
			current.WriteRune(r)
			continue
		}
		if current.Len() > 0 {
			runs = append(runs, current.String())
			current.Reset()
		}
	}
	if current.Len() > 0 {
		runs = append(runs, current.String())
	}
	return runs
}

// isWordRune reports whether r belongs to a release name's word (letter or
// digit). Everything else is a separator.
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

var gluedReleaseSuffix = regexp.MustCompile(`^(?:S[0-9]{1,2}(?:E[0-9]{1,4})*|EP?[0-9]{1,4}|H26[45]|WEB[ ._-]DL)(?:[^\p{L}\p{N}]|$)`)

// lastRuneBefore returns the rune ending just before byte offset index, or 0.
func lastRuneBefore(text string, index int) rune {
	if index <= 0 || index > len(text) {
		return 0
	}
	r, _ := utf8.DecodeLastRuneInString(text[:index])
	return r
}

// firstRuneAt returns the rune starting at byte offset index, or 0.
func firstRuneAt(text string, index int) rune {
	if index < 0 || index >= len(text) {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(text[index:])
	return r
}

// seasonConflict reports whether the candidate explicitly covers only other
// seasons. A candidate that states no season is *not* a conflict: a release
// name without coordinates is common, and "unknown" is not proof of a
// mismatch.
func seasonConflict(want int, have []int) bool {
	if want <= 0 || len(have) == 0 {
		return false
	}
	for _, season := range have {
		if season == want {
			return false
		}
	}
	return true
}

// seasonListText renders the seasons a candidate states for an error row
// ("S01/S02").
func seasonListText(seasons []int) string {
	parts := make([]string, 0, len(seasons))
	for _, season := range seasons {
		parts = append(parts, fmt.Sprintf("S%02d", season))
	}
	return strings.Join(parts, "/")
}

// mediaTypeText renders tv / movie / an unexpected value for an error row.
func mediaTypeText(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "tv":
		return "series"
	case "movie":
		return "movie"
	default:
		return strconv.Quote(strings.TrimSpace(mediaType))
	}
}

// mediaTypeConflict reports whether the candidate states a different type than
// the query. An unstated type is not a conflict (same reasoning as
// seasonConflict).
func mediaTypeConflict(want, have string) bool {
	want = strings.TrimSpace(want)
	have = strings.TrimSpace(have)
	if want == "" || have == "" {
		return false
	}
	return !strings.EqualFold(want, have)
}
