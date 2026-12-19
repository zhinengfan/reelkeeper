package cms

import "testing"

// TestParseEpisodeNameDates pins the date coordinate (position-fallback
// safety, date coordinates).
//
// The production samples are 2026-11-23 report §2.5: 我家的熊孩子 / Running Man /
// 认识的哥哥 list their episodes as 20250105 / 20230827期. Those names used to
// carry no coordinate at all, which made playback fall back to array position —
// and position 1 is the newest episode, not S01E01. A date is now a coordinate
// of its own: never an episode number, never a position.
func TestParseEpisodeNameDates(t *testing.T) {
	cases := []struct {
		name     string
		want     EpisodeName
		wantDate bool
	}{
		// Compact YYYYMMDD, with and without the 期/第 wrappers real variety shows use.
		{"20250105", EpisodeName{Kind: EpisodeKindDate, Date: "20250105"}, true},
		{"20230827期", EpisodeName{Kind: EpisodeKindDate, Date: "20230827"}, true},
		{"第20250105期", EpisodeName{Kind: EpisodeKindDate, Date: "20250105"}, true},
		{"第20241229期 高清", EpisodeName{Kind: EpisodeKindDate, Date: "20241229"}, true},
		{"2026-01-04", EpisodeName{Kind: EpisodeKindDate, Date: "20260104"}, true},
		{"2026.01.04 高清", EpisodeName{Kind: EpisodeKindDate, Date: "20260104"}, true},
		// A date and an explicit 第1期 label: the label is the coordinate.
		{"2026.01.04 第1期", EpisodeName{Kind: EpisodeKindNumbered, Number: 1, Date: "20260104"}, false},
		{"2026/01/04", EpisodeName{Kind: EpisodeKindDate, Date: "20260104"}, true},
		{"2026年1月4日", EpisodeName{Kind: EpisodeKindDate, Date: "20260104"}, true},
		// A date-only name keeps its season declaration: otherwise a
		// date match could answer another season's entry.
		{"第二季 第20250105期", EpisodeName{Season: 2, Kind: EpisodeKindDate, Date: "20250105"}, true},
		{"第3部 20250105", EpisodeName{Season: 3, Kind: EpisodeKindDate, Date: "20250105"}, true},
		{"Season 2 第20250105期", EpisodeName{Season: 2, Kind: EpisodeKindDate, Date: "20250105"}, true},
		// A bare "S02" prefix is still not a season inside an episode name (only
		// a whole-string S02 counts), so it stays a date without season.
		{"S02 20250105", EpisodeName{Season: 2, Kind: EpisodeKindDate, Date: "20250105"}, true},
		{"第2025-01-05期", EpisodeName{Kind: EpisodeKindDate, Date: "20250105"}, true},
		// An explicit label next to a date keeps the label as the coordinate and
		// records the date alongside it.
		{"第09集 20250105", EpisodeName{Kind: EpisodeKindNumbered, Number: 9, Date: "20250105"}, false},
		{"S01E09 20250105", EpisodeName{Kind: EpisodeKindSxxExx, Season: 1, Number: 9, Date: "20250105"}, false},

		// Not dates: impossible calendar values, short runs, and years that are
		// plain episode numbers.
		{"20251332", EpisodeName{Kind: EpisodeKindNone}, false},
		{"20250230", EpisodeName{Kind: EpisodeKindNone}, false},
		// A four-digit name is still a bare episode number (the parser is
		// additive); it is simply not a date.
		{"2025", EpisodeName{Kind: EpisodeKindBare, Number: 2025}, false},
		// A bare YYMMDD run is a date, not "nothing". The
		// month/day shape is what separates it from an ordinary number, and the
		// century pivot makes 151010 the 2015-10-10 broadcast.
		{"151010", EpisodeName{Kind: EpisodeKindDate, Date: "20151010"}, true},
		{"250105", EpisodeName{Kind: EpisodeKindDate, Date: "20250105"}, true},
		{"991231", EpisodeName{Kind: EpisodeKindDate, Date: "19991231"}, true},
		// Not a date: month 13 or day 32, so the six-digit run stays unreadable.
		{"151032", EpisodeName{Kind: EpisodeKindNone}, false},
		{"101399", EpisodeName{Kind: EpisodeKindNone}, false},
		// "E449.151010" is the 无限挑战 sample: the site's own E-number plus the
		// broadcast date. Both are recorded; the locator requires them to agree
		// with the target, so a site numbering offset is an explicit conflict.
		{"E449.151010", EpisodeName{Kind: EpisodeKindNumbered, Number: 449, Date: "20151010"}, false},
		{"第750期.250105", EpisodeName{Kind: EpisodeKindNumbered, Number: 750, Date: "20250105"}, false},
	}
	for _, tc := range cases {
		got := ParseEpisodeName(tc.name)
		if got != tc.want {
			t.Errorf("ParseEpisodeName(%q) = %+v, want %+v", tc.name, got, tc.want)
			continue
		}
		if got.DeclaresDate() != tc.wantDate {
			t.Errorf("ParseEpisodeName(%q).DeclaresDate() = %t, want %t", tc.name, got.DeclaresDate(), tc.wantDate)
		}
	}
}

// TestNormalizeAirDate pins the input side: the metadata air date and the
// name date must meet in the same "YYYYMMDD" form, or a date line can never be
// located no matter what TMDB returns.
func TestNormalizeAirDate(t *testing.T) {
	cases := map[string]string{
		"2024-12-29": "20241229",
		"20241229":   "20241229",
		"2024.12.29": "20241229",
		"2024/12/29": "20241229",
	}
	for input, want := range cases {
		got, ok := NormalizeAirDate(input)
		if !ok || got != want {
			t.Errorf("NormalizeAirDate(%q) = (%q, %t), want (%q, true)", input, got, ok, want)
		}
	}
	for _, input := range []string{"", "2024-13-01", "20250230", "unknown"} {
		if got, ok := NormalizeAirDate(input); ok {
			t.Errorf("NormalizeAirDate(%q) = %q, want it rejected", input, got)
		}
	}
}

// TestOrderContract pins the only shape that may authorize an index → episode
// mapping.
//
// Rework narrowed it to a label span with an exact count; the follow-up review
// closed the remaining hole: equal counts prove **coverage**, never **direction or
// continuity**. A line labelled "第01-03集" with three anonymous addresses can be
// listed 1,2,3 or 3,2,1 (and with holes in between), so index 0 may be episode 3.
// Direction is vacuous only for a single entry covered by a single-episode span.
func TestOrderContract(t *testing.T) {
	named := func(names ...string) Line {
		episodes := make([]Episode, 0, len(names))
		for _, name := range names {
			episodes = append(episodes, Episode{Name: name, URL: "u"})
		}
		return Line{Name: "主线", Episodes: episodes}
	}
	anonymous := func(count int) Line {
		episodes := make([]Episode, 0, count)
		for i := 0; i < count; i++ {
			episodes = append(episodes, Episode{URL: "u"})
		}
		return Line{Name: "主线", Episodes: episodes}
	}
	withLabel := func(label string, count int) Line {
		line := anonymous(count)
		line.Name = label
		return line
	}

	cases := []struct {
		name   string
		line   Line
		want   LineOrder
		wantOK bool
	}{
		// The only provable shape: one entry, one declared episode.
		{"single entry, single-episode span", withLabel("主线 第05-05集", 1), LineOrder{Start: 5, End: 5, Source: OrderSourceLabelSpan}, true},
		{"single entry, 全1集", withLabel("主线 全1集", 1), LineOrder{Start: 1, End: 1, Source: OrderSourceLabelSpan}, true},
		{"single entry, 共1集", withLabel("主线 共1集", 1), LineOrder{Start: 1, End: 1, Source: OrderSourceLabelSpan}, true},

		// Equal counts prove coverage only: direction/continuity unknown.
		{"three entries, span 01-03", withLabel("主线 第01-03集", 3), LineOrder{}, false},
		{"three entries, 全3集", withLabel("主线 全3集", 3), LineOrder{}, false},
		{"three entries, sxxexx span", withLabel("S02E01-03", 3), LineOrder{}, false},
		{"sixteen entries, span 01-16", withLabel("主线 第01-16集", 16), LineOrder{}, false},
		{"three named entries, span 01-03", Line{Name: "主线 第01-03集", Episodes: named("上", "中", "下").Episodes},
			LineOrder{}, false},
		{"sixteen entries, 全16集", withLabel("主线 全16集", 16), LineOrder{}, false},

		// A single entry under a wider span is a different claim.
		{"single entry, wide span", withLabel("主线 第01-16集", 1), LineOrder{}, false},
		{"single entry, no span", withLabel("主线", 1), LineOrder{}, false},
		{"single entry, 更新至1集", withLabel("主线 更新至1集", 1), LineOrder{}, false},
		{"single entry, contradictory", withLabel("主线 第03-01集", 1), LineOrder{}, false},
		// Short lists are not prefixes.
		{"short span", withLabel("主线 第01-16集", 10), LineOrder{}, false},
		{"short total", withLabel("主线 全16集", 10), LineOrder{}, false},
		// Contradictions.
		{"span contradicts entries", withLabel("主线 第01-03集", 20), LineOrder{}, false},
		// A progress marker is not an order declaration.
		{"updating label", withLabel("主线 更新至16集", 16), LineOrder{}, false},
		// No declaration.
		{"no declaration", named("上", "中", "下"), LineOrder{}, false},
		{"no declaration anonymous", anonymous(10), LineOrder{}, false},
		// A quality suffix is not a span.
		{"quality label", withLabel("主线 1080P-60fps", 3), LineOrder{}, false},
	}
	for _, tc := range cases {
		got, ok := OrderContract(tc.line)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("%s: OrderContract = (%+v, %t), want (%+v, %t)", tc.name, got, ok, tc.want, tc.wantOK)
		}
	}
}
