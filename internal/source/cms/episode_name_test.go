package cms

import "testing"

// TestParseEpisodeName pins the only episode-coordinate parser in the project
// Playback must never fall back to array position for a name this
// parser can read, and must never read a number out of a name it cannot.
func TestParseEpisodeName(t *testing.T) {
	cases := []struct {
		name       string
		want       EpisodeName
		wantNumber bool
	}{
		// Declared numbers: every spelling playback accepts.
		{"第09集", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"第9集", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"第九集", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"第十二话", EpisodeName{Number: 12, Kind: EpisodeKindNumbered}, true},
		{"第3期", EpisodeName{Number: 3, Kind: EpisodeKindNumbered}, true},
		{"第１６集", EpisodeName{Number: 16, Kind: EpisodeKindNumbered}, true},
		{"EP09", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"ep.9", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"E09", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"09集", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"第09集 高清", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
		{"S01E09", EpisodeName{Season: 1, Number: 9, Kind: EpisodeKindSxxExx}, true},
		{"s1e9", EpisodeName{Season: 1, Number: 9, Kind: EpisodeKindSxxExx}, true},
		{"S02.E03", EpisodeName{Season: 2, Number: 3, Kind: EpisodeKindSxxExx}, true},
		{"09", EpisodeName{Number: 9, Kind: EpisodeKindBare}, true},
		{"  16  ", EpisodeName{Number: 16, Kind: EpisodeKindBare}, true},

		// Season markers are not episode numbers: 第N季/第N部 is a
		// season coordinate, and a name that only carries it declares no episode.
		{"第二季", EpisodeName{Season: 2, Kind: EpisodeKindNone}, false},
		{"第3季", EpisodeName{Season: 3, Kind: EpisodeKindNone}, false},
		{"第2部", EpisodeName{Season: 2, Kind: EpisodeKindNone}, false},
		{"第二季 第05集", EpisodeName{Season: 2, Number: 5, Kind: EpisodeKindNumbered}, true},
		{"第二季 第5话", EpisodeName{Season: 2, Number: 5, Kind: EpisodeKindNumbered}, true},
		{"第3季 预告", EpisodeName{Season: 3, Kind: EpisodeKindNone}, false},
		{"第二季 05集", EpisodeName{Season: 2, Number: 5, Kind: EpisodeKindNumbered}, true},
		// English season spellings, which the title normalizer already treats as
		// season markers (episode names such as "Season 2" / "S02").
		{"Season 2", EpisodeName{Season: 2, Kind: EpisodeKindNone}, false},
		{"Season 2 第05集", EpisodeName{Season: 2, Number: 5, Kind: EpisodeKindNumbered}, true},
		{"S02", EpisodeName{Season: 2, Kind: EpisodeKindNone}, false},
		// PartN is a *line label* season ("第一部") but a split episode in an
		// episode name ("上 Part1 / 下 Part2"), so the episode parser leaves it
		// alone.
		{"Part1", EpisodeName{Kind: EpisodeKindNone}, false},
		{"上 Part1", EpisodeName{Kind: EpisodeKindNone}, false},
		{"第02集 Part2", EpisodeName{Number: 2, Kind: EpisodeKindNumbered}, true},
		// A bare "s2" is only a season marker when it is the whole name; as a
		// prefix ("s2 第03集") it is left alone rather than guessed.
		{"s2 第03集", EpisodeName{Number: 3, Kind: EpisodeKindNumbered}, true},
		{"S02E01", EpisodeName{Season: 2, Number: 1, Kind: EpisodeKindSxxExx}, true},

		// Spans: a single URL behind a span is not the requested episode.
		{"第01-16集", EpisodeName{Kind: EpisodeKindRange}, false},
		{"01-16集", EpisodeName{Kind: EpisodeKindRange}, false},
		{"1~16集", EpisodeName{Kind: EpisodeKindRange}, false},
		{"E01-E16", EpisodeName{Kind: EpisodeKindRange}, false},
		{"S01E01-E16", EpisodeName{Season: 1, Kind: EpisodeKindRange}, false},
		{"S01E01E02", EpisodeName{Season: 1, Kind: EpisodeKindRange}, false},
		{"全16集", EpisodeName{Kind: EpisodeKindRange}, false},
		{"共12集", EpisodeName{Kind: EpisodeKindRange}, false},

		{"S01E01-E03 2025-01-05", EpisodeName{Season: 1, Kind: EpisodeKindRange}, false},
		{"第01集-第03集", EpisodeName{Kind: EpisodeKindRange}, false},
		{"S01E01-S01E03", EpisodeName{Season: 1, Kind: EpisodeKindRange}, false},
		{"EP01-EP03", EpisodeName{Kind: EpisodeKindRange}, false},
		{"S01E12345", EpisodeName{Kind: EpisodeKindNone}, false},
		{"第20250230期", EpisodeName{Kind: EpisodeKindNone}, false},
		// No coordinate at all: playback must not invent one.
		{"", EpisodeName{Kind: EpisodeKindNone}, false},
		{"正片", EpisodeName{Kind: EpisodeKindNone}, false},
		{"高清", EpisodeName{Kind: EpisodeKindNone}, false},
		{"预告", EpisodeName{Kind: EpisodeKindNone}, false},
		{"BD1080P", EpisodeName{Kind: EpisodeKindNone}, false},
		{"第09集 1080P-60fps", EpisodeName{Number: 9, Kind: EpisodeKindNumbered}, true},
	}
	for _, tc := range cases {
		got := ParseEpisodeName(tc.name)
		if got != tc.want {
			t.Errorf("ParseEpisodeName(%q) = %+v, want %+v", tc.name, got, tc.want)
			continue
		}
		if got.DeclaresNumber() != tc.wantNumber {
			t.Errorf("ParseEpisodeName(%q).DeclaresNumber() = %t, want %t", tc.name, got.DeclaresNumber(), tc.wantNumber)
		}
	}
}

// TestParseSeasonMarker pins the line-label season scanner: a
// CMS line label often combines the season with a range or a quality suffix, and
// the episode parser would lose it there.
func TestParseSeasonMarker(t *testing.T) {
	cases := map[string]int{
		// Explicit Chinese / English spellings.
		"第二季":      2,
		"第2季":      2,
		"第二部":      2,
		"Season 2": 2,
		"season2":  2,
		"S02":      2,
		"S2":       2,
		"S12":      12,
		"Part1":    1,
		"part 2":   2,
		// Suffixes and ranges must not hide the season (the shapes).
		"第二季 全集":          2,
		"S2 高清":           2,
		"S02 1080P":       2,
		"S02 高码率":         2,
		"线路 S2":           2,
		"第二季 01-16集":      2,
		"S02E01-16":       2,
		"第2季 1-16集":       2,
		"Season 2 01-16集": 2,
		"S2E01-E12":       2,
		// No season evidence: ranges and quality labels alone.
		"":          0,
		"主线":        0,
		"高清":        0,
		"1080P":     0,
		"01-16集":    0,
		"第01集":      0,
		"m3u8":      0,
		"ms2":       0,
		"主线 01-16集": 0,
	}
	for label, want := range cases {
		if got := ParseSeasonMarker(label); got != want {
			t.Errorf("ParseSeasonMarker(%q) = %d, want %d", label, got, want)
		}
	}
}
