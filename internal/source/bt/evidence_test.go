package bt

import (
	"reflect"
	"testing"
)

// TestParseReleaseYear pins the year evidence. Everything here is "read it only
// when the release name really states it": the search path must not invent a
// year, because a wrong year eliminates a correct release.
func TestParseReleaseYear(t *testing.T) {
	tests := []struct {
		title   string
		trusted []string
		want    int
		why     string
	}{
		{"The.Untamed.2019.S01.1080p.WEB-DL", nil, 2019, "delimited year"},
		{"[银色子弹字幕组] 某剧 2024 [1080p]", nil, 2024, "year in brackets"},
		{"某剧.2024年.S01", nil, 2024, "Chinese 年 suffix"},
		{"Show.2160p.WEB-DL", nil, 0, "resolution is not a year"},
		{"Show.1920x1080.WEB-DL", nil, 0, "resolution pair is not a year"},
		{"Show.1080p.2024", nil, 2024, "the later delimited year still counts"},
		{"Show.S01E01", nil, 0, "no year stated"},
		{"1984.S01.1080p", nil, 1984, "a numeric title is readable as a year…"},
		{"1984.S01.1080p", []string{"1984"}, 0, "…unless the trusted title contains it"},
		{"1923.2022.1080p", []string{"1923"}, 2022, "the title number is skipped, the release year is used"},
	}
	for _, tc := range tests {
		if got := ParseReleaseYear(tc.title, tc.trusted); got != tc.want {
			t.Errorf("ParseReleaseYear(%q, %v) = %d, want %d (%s)",
				tc.title, tc.trusted, got, tc.want, tc.why)
		}
	}
}

// TestSeasonsForTitle pins the season evidence: a range covers every season it
// names, a single marker covers one, and "nothing said" stays nil so the engine
// can tell it apart from a conflict.
func TestSeasonsForTitle(t *testing.T) {
	tests := []struct {
		title string
		want  []int
	}{
		{"某剧.S01E01.1080p", []int{1}},
		{"某剧.S02.1080p.WEB-DL", []int{2}},
		{"某剧.S02-1080p.WEB-DL", []int{2}},
		{"某剧.S01-S02.1080p", []int{1, 2}},
		{"某剧.S21E01.1080p", []int{21}},
		{"某剧.S19-S21.1080p", []int{19, 20, 21}},
		{"某剧.S01-02.COMPLETE", []int{1, 2}},
		{"某剧 第2季 1080p", []int{2}},
		{"某剧 第1-3季 合集", []int{1, 2, 3}},
		{"某剧 Season 3 1080p", []int{3}},
		{"某剧.1080p.WEB-DL", nil},
		{"某剧 全16集", nil},
		{"某剧.S99-S120", nil}, // clamped: hostile range
	}
	for _, tc := range tests {
		got := SeasonsForTitle(tc.title)
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SeasonsForTitle(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}
}

// TestMediaTypeForCategories is the type evidence: only unambiguous newznab
// categories count.
func TestMediaTypeForCategories(t *testing.T) {
	tests := []struct {
		categories []int
		want       string
	}{
		{nil, ""},
		{[]int{5000}, "tv"},
		{[]int{5070}, "tv"}, // TV/Anime
		{[]int{2000}, "movie"},
		{[]int{2040}, "movie"}, // Movies/HD
		{[]int{5000, 2000}, ""},
		{[]int{8000}, ""}, // unknown space: no evidence
	}
	for _, tc := range tests {
		if got := MediaTypeForCategories(tc.categories); got != tc.want {
			t.Errorf("MediaTypeForCategories(%v) = %q, want %q", tc.categories, got, tc.want)
		}
	}
}

// TestCandidateForCarriesEvidence keeps the adapter→engine contract visible: the
// three identity dimensions are filled from the release, and each is absent
// (zero value) when the release does not say.
func TestCandidateForCarriesEvidence(t *testing.T) {
	release := Release{
		Title:     "The.Untamed.2019.S01.1080p.WEB-DL",
		MediaType: "tv",
	}
	candidate := CandidateFor("bt", release, []string{"陈情令", "The Untamed"})
	if candidate.Year != 2019 {
		t.Errorf("Year = %d, want 2019", candidate.Year)
	}
	if !reflect.DeepEqual(candidate.Seasons, []int{1}) {
		t.Errorf("Seasons = %v, want [1]", candidate.Seasons)
	}
	if candidate.MediaType != "tv" {
		t.Errorf("MediaType = %q, want tv", candidate.MediaType)
	}

	bare := CandidateFor("bt", Release{Title: "某剧.1080p.WEB-DL"}, nil)
	if bare.Year != 0 || bare.Seasons != nil || bare.MediaType != "" {
		t.Errorf("bare candidate = %+v, want zero evidence", bare)
	}
}
