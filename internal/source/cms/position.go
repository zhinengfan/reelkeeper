package cms

import (
	"regexp"
	"strings"
)

// EpisodeTarget carries the season, episode and known broadcast date.
type EpisodeTarget struct {
	Season  int
	Episode int
	// AirDate is the air date the target episode is known to have, as
	// "YYYYMMDD" or "YYYY-MM-DD". Empty means unknown.
	//
	// The date coordinate is what fills this in: with a known air date a line
	// whose entries are named 20250105 / 第20250105期 can be located exactly.
	// callers leave it empty, and a date-named line then fails explicitly
	// instead of falling back to position.
	AirDate string
}

// LineOrder is one line's ordering contract: its entries are consecutive
// episodes from Start to End, in CMS order, with **no gaps and no missing head**
// (the count must equal the declared size).
type LineOrder struct {
	Start int
	End   int
	// Source names the evidence. Only "label_span" exists today: the line label
	// itself declares the span ("主线 第01-16集" / "全16集" / "S02E01-16").
	Source string
}

// Line order evidence sources.
const (
	OrderSourceLabelSpan = "label_span"
)

var (
	// "第01-16集" / "01-16集" / "1~16期" / "第01—16话" in a *line label*.
	labelSpanPattern = regexp.MustCompile(`第?\s*([0-9]{1,4})\s*[-~～—]\s*([0-9]{1,4})\s*(?:集|话|話|回|期)`)
	// "S02E01-16" / "E01-E16" / "S02E01-E16" in a line label. Parsed on its own so
	// "1080P-60fps" (no E) is not mistaken for a span.
	labelSxxExxSpanPattern = regexp.MustCompile(`(?i)(?:s[0-9]{1,2})?e([0-9]{1,4})\s*[-~～—]\s*e?([0-9]{1,4})\b`)
	// "全16集" / "共16集" in a line label: the line holds all 16 episodes.
	//
	// "更新至16集" / "更新到16期" is deliberately NOT here. It is a progress marker
	// about the work ("the site is up to 16"), not a statement about this line's
	// order: a line carrying only the newest three entries also satisfies it, and
	// then index 1 is episode 14, not episode 1.
	labelTotalPattern = regexp.MustCompile(`(?:全|共)\s*([0-9]{1,4})\s*(?:集|话|話|回|期)`)
)

// OrderContract reports whether a line declares a *usable* episode ordering,
// i.e. whether position inside the line can be read as an episode number.
//
// Two independent facts are needed and neither substitutes for the other:
//
//  1. **Coverage** — the line label must declare the span the entries fill, with
//     the entry count equal to the span size. A span "第01-16集" over ten entries
//     proves nothing about those ten (they may be 1..10, or the newest ten
//     7..16), and "全16集" / "更新至16集" in vod_remarks describe the work, not
//     the line, so a site returning only the newest three satisfies them.
//  2. **Direction and continuity** — which entry is the first episode. A list of
//     N anonymous addresses can be listed ascending, descending, or with holes
//     and the count is identical in all three cases. Equal counts prove only the
//     coverage, never the direction: the 2026-11-24 review counterexample is a
//     line labelled "第01-03集" whose three anonymous addresses are ordered
//     3/2/1, where index 0 is episode 3.
//
// Without per-entry evidence (a number or a date in the entry name) direction is
// vacuous only when a *single* entry is covered by a single-episode span: there
// is nothing to order. That is the only shape this function authorizes today:
//
//	label "主线 第05-05集" + one anonymous entry      → entry 0 = episode 5
//	label "主线 全1集"      + one anonymous entry      → entry 0 = episode 1
//	label "主线 第01-03集" + three anonymous entries   → refused (direction unknown)
//
// Everything else returns false and the caller refuses with unproven_position.
// Entries that declare their own number never need this contract (the number is
// the coordinate), and a known season still works normally.
//
// **Not evidence, deliberately:** URL naming. A descending list whose addresses
// happen to end in 3/2/1 proves nothing about the content (signed URLs, shared
// paths, hashes), so the fix for the counterexample is refusal, not "guess
// ascending from the URLs".
//
// **Source/adapter contract:** a source that documents "this line is episodes
// 1..N in order" (an adapter-level ordering guarantee) would be a second source
// of direction. No adapter in this project provides one today and adds no
// configuration for it, so a multi-entry line with unreadable names has no order
// source at all. Production already runs playback.positional_fallback: false.
func OrderContract(line Line) (LineOrder, bool) {
	// Direction/continuity: only a single entry has nothing to order. Every
	// multi-entry list needs per-entry evidence, which this contract does not have.
	if len(line.Episodes) != 1 {
		return LineOrder{}, false
	}
	order, ok := orderFromLabel(line.Name)
	if !ok {
		return LineOrder{}, false
	}
	// The span must be exactly the one episode this entry carries (第05-05集 /
	// 全1集). A wider span ("第01-16集" over one entry) is a different claim.
	if order.Start != order.End {
		return LineOrder{}, false
	}
	if !orderExact(order, len(line.Episodes)) {
		return LineOrder{}, false
	}
	return order, true
}

// orderFromLabel reads a declared span or total out of a line label.
func orderFromLabel(label string) (LineOrder, bool) {
	label = strings.TrimSpace(fullWidthDigits.Replace(label))
	if label == "" {
		return LineOrder{}, false
	}
	for _, pattern := range []*regexp.Regexp{labelSpanPattern, labelSxxExxSpanPattern} {
		match := pattern.FindStringSubmatch(label)
		if match == nil {
			continue
		}
		start, startOK := episodeNumber(match[1])
		end, endOK := episodeNumber(match[2])
		if !startOK || !endOK || end < start {
			return LineOrder{}, false
		}
		return LineOrder{Start: start, End: end, Source: OrderSourceLabelSpan}, true
	}
	if match := labelTotalPattern.FindStringSubmatch(label); match != nil {
		if end, ok := episodeNumber(match[1]); ok {
			return LineOrder{Start: 1, End: end, Source: OrderSourceLabelSpan}, true
		}
	}
	return LineOrder{}, false
}

// orderExact reports whether the entries fill the declared span exactly. Anything
// else is a hole or a missing head, and neither can be located by position.
func orderExact(order LineOrder, entries int) bool {
	if order.Start < 1 || order.End < order.Start {
		return false
	}
	return entries == order.End-order.Start+1
}
