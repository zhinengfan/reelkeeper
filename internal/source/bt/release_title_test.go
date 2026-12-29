package bt

import "testing"

func TestEpisodeReleaseWorkTitle(t *testing.T) {
	for _, tc := range []struct {
		release string
		match   bool
	}{
		{"Test Show S01E01 1080p WEB-DL", true},
		{"Test.Show.2024.1080p.WEB-DL.x265.S01E01-GROUP", true},
		{"[Tracker] Alternate.Name.01x01.1080p.WEBRip", true},
		{"[Test Show] E01 1080p", true},
		{"Test Show S02.EP03.1080p", true},
		{"测试剧S01E01.1080p.WEB-DL", true},
		{"测试剧 第1季 第01集 1080p", true},
		{"[Group] Test Show - 01 [WebRip 1080p HEVC-10bit AAC]", true},
		{"[Group][测试剧][Alternate Name][02v2][WebRip][1080P]", true},
		{"[Group] Test Show Origins - 01 [1080p]", false},
		{"[Group][测试剧前传][01][1080p]", false},
		{"[Group] Test Show - 2024 [1080p]", false},
		{"[Group] Test Show [1080p] [10bit]", false},
		{"Test Show Origins S01E01 1080p WEB-DL", false},
		{"Test.Show.2024.Origins.S01E01.1080p", false},
		{"Test.Show.1080p.Origins.S01E01", false},
		{"Test.Show.S01E01Origins 1080p", false},
		{"测试剧 第1季 前传 第01集 1080p", false},
		{"Test Show [Origins] S01E01 1080p", false},
		{"[Test Show] Origins S01E01 1080p", false},
		{"The Test Show S01E01 1080p", false},
		{"测试剧前传 S01E01 1080p", false},
	} {
		t.Run(tc.release, func(t *testing.T) {
			titles := []string{"Test Show", "Alternate Name", "测试剧"}
			if got := MatchesEpisodeReleaseTitle(tc.release, titles); got != tc.match {
				t.Fatalf("matches trusted work = %v, want %v", got, tc.match)
			}
		})
	}
}
