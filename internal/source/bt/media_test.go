package bt

import (
	"testing"
)

func TestParseEpisode(t *testing.T) {
	cases := []struct {
		text       string
		season     int
		episode    int
		hasSeason  bool
		hasEpisode bool
	}{
		{"Show.S01E01.1080p", 1, 1, true, true},
		{"show.s1e2", 1, 2, true, true},
		{"Show.S01.E02.WEB-DL", 1, 2, true, true},
		{"Show.S01E10E11", 1, 10, true, true},
		{"Show.S01E01-E02", 1, 1, true, true},
		{"Show.01x07.1080p", 1, 7, true, true},
		{"Show.EP05.1080p", 0, 5, false, true},
		{"Show.E05.1080p", 0, 5, false, true},
		{"[Team] Sample Show - 01 [WebRip 1080p HEVC-10bit AAC]", 0, 1, false, true},
		{"[Team][示例][Sample Show][02v2][WebRip][1080P]", 0, 2, false, true},
		{"Sample Show S02 - 07v2 [1080p]", 2, 7, true, true},
		{"Sample Show - 2024 [1080p]", 0, 0, false, false},
		{"Sample Show [2024] [1080] [720p] [10bit] [v2]", 0, 0, false, false},
		{"Sample Show - 720 [WebRip]", 0, 0, false, false},
		{"Sample Show - 01.5 [1080p]", 0, 0, false, false},
		{"Sample Show - 12bit [1080p]", 0, 0, false, false},
		{"Sample Show - 01v2Extras [1080p]", 0, 0, false, false},
		{"Sample Show [01 [1080p]", 0, 0, false, false},
		{"爱的迫降.第03集.1080p", 0, 3, false, true},
		{"爱的迫降 第 4 集", 0, 4, false, true},
		{"Show.Season 2.1080p", 2, 0, true, false},
		{"Show.S03.1080p", 3, 0, true, false},
		{"某剧 第2季", 2, 0, true, false},
		{"Making.Of.The.Show", 0, 0, false, false},
		{"Show.2024.2160p.WEB-DL", 0, 0, false, false},
		{"1080p", 0, 0, false, false},
	}
	for _, tc := range cases {
		got := parseEpisode(tc.text)
		if got.Season != tc.season || got.Episode != tc.episode ||
			got.HasSeason != tc.hasSeason || got.HasEpisode != tc.hasEpisode {
			t.Errorf("parseEpisode(%q) = %+v, want season=%d episode=%d hasSeason=%v hasEpisode=%v",
				tc.text, got, tc.season, tc.episode, tc.hasSeason, tc.hasEpisode)
		}
	}
}

func TestParseEpisodeFileName(t *testing.T) {
	cases := []struct {
		name       string
		episode    int
		hasEpisode bool
	}{
		{"Show.S01E01.1080p", 1, true},
		{"05", 5, true},
		{"12", 12, true},
		{"1080", 0, false}, // four digits: a resolution, not an episode
		{"2024", 0, false},
		{"第02集", 2, true},
		{"commentary", 0, false},
	}
	for _, tc := range cases {
		got := parseEpisodeFileName(tc.name)
		if got.HasEpisode != tc.hasEpisode || got.Episode != tc.episode {
			t.Errorf("parseEpisodeFileName(%q) = %+v, want episode=%d hasEpisode=%v",
				tc.name, got, tc.episode, tc.hasEpisode)
		}
	}
}

func TestQualitySuffix(t *testing.T) {
	cases := map[string]string{
		"Show.2160p.WEB-DL": ".4K",
		"Show.4K.HDR":       ".4K",
		"Show.UHD.BluRay":   ".4K",
		"Show.1080p.WEB":    ".1080p",
		"Show.1080i.TV":     ".1080p",
		"Show.720p":         ".720p",
		"Show.576p":         ".576p",
		"Show.480p":         ".480p",
		"Show.10800p":       "", // no token boundary
		"Show.WEB-DL":       "",
		"":                  "",
	}
	for text, want := range cases {
		if got := qualitySuffix(text); got != want {
			t.Errorf("qualitySuffix(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestSampleAndVideoDetection(t *testing.T) {
	videos := []string{"a.mp4", "b.MKV", "c.avi", "d.ts", "e.rmvb"}
	for _, name := range videos {
		if !IsVideoPath(name) {
			t.Errorf("IsVideoPath(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"a.srt", "b.nfo", "c.jpg", "d.ass", "e.txt"} {
		if IsVideoPath(name) {
			t.Errorf("IsVideoPath(%q) = true, want false", name)
		}
	}

	for _, name := range []string{
		"Show/Sample/sample.mkv",
		"Show/Extras/featurette.mp4",
		"Show/trailer.mp4",
		"Show/预告.mp4",
		"Show/花絮01.mkv",
	} {
		if !isSampleFile(name) {
			t.Errorf("isSampleFile(%q) = false, want true", name)
		}
	}
	if isSampleFile("Show/S01E01.mkv") {
		t.Error("isSampleFile flagged the main feature")
	}
}

func TestReleaseEpisodeCountRangeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		title string
		count int
	}{
		{"Test Show S01E01-1080p", 1},
		{"Test Show S01E01-720p", 1},
		{"Test Show S01E01-03", 3},
		{"Test Show S01E01-E03v2 1080p", 3},
		{"Test Show S01E01v2-E03 1080p", 3},
		{"Test Show S01E01v2-03v12", 3},
		{"Test Show S01E01v2E02v3E04v2", 4},
		{"Test Show S01E01-E02-E04v2", 4},
		{"Test Show 1x01v2-1x03v2", 3},
		{"Test Show EP01v2-EP03v2", 3},
		{"剧 第01v2-02至04v2集", 4},
		{"Test Show S01E01v2", 1},
		{"Test Show S01E01v2-720p", 1},
		{"Show.S01 E  01-E02.1080p", 2},
		{"Show.S01 E  01-1080p", 1},
		{"Test Show S01E01-E03.1080p", 3},
		{"Test Show S01E01E03", 3},
		{"Test Show S01E01-S01E03", 3},
		{"Test Show S01E09-S02E01", 2},
		{"Test Show 1x01-1x03", 3},
		{"Test Show E01-E03", 3},
		{"Test Show EP01-03", 3},
		{"Test Show 1x01-03", 3},
	} {
		if got := ReleaseEpisodeCount(tc.title); got != tc.count {
			t.Errorf("ReleaseEpisodeCount(%q) = %d, want %d", tc.title, got, tc.count)
		}
	}
}

func TestHasEpisodeRange(t *testing.T) {
	for _, tc := range []struct {
		title string
		want  bool
	}{
		{"Show.S01 E  01-E02.1080p", true},
		{"Show.S01 E  01-1080p", false},
		{"Show.S01E01-E03v2.mkv", true},
		{"Show.S01E01v2E02v2E03.mkv", true},
		{"Show.S01E01-E01.mkv", true},
		{"Show.S01E03-E01.mkv", true},
		{"剧 第03至01集", true},
		{"剧 第01-01集", true},
		{"Show.S01E01v2-1080p.mkv", false},
		{"Show.S01E01-720p.mkv", false},
		{"剧 全16集", false},
		{"剧 第03集", false},
	} {
		if got := HasEpisodeRange(tc.title); got != tc.want {
			t.Errorf("HasEpisodeRange(%q) = %t, want %t", tc.title, got, tc.want)
		}
	}
}

func TestReleaseCoordinatesSeparateSeason(t *testing.T) {
	for _, title := range []string{"测试剧 第2季 第03集", "Test Show Season 2 E03", "Test Show S02.EP03"} {
		season, episode, ok := ReleaseCoordinates(title)
		if !ok || season != 2 || episode != 3 {
			t.Errorf("ReleaseCoordinates(%q) = (%d,%d,%t), want (2,3,true)", title, season, episode, ok)
		}
	}
}
