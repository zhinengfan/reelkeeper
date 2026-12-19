package bt

import "testing"

func TestMatchesSeasonReleaseTitle(t *testing.T) {
	titles := []string{"Test Show", "Alternate Name", "测试剧"}
	for _, name := range []string{
		"Test Show S01 Complete", "Test.Show.S01E08-E12.1080p.WEB-DL",
		"[Tracker] Alternate.Name.2024.1080p.WEB-DL.Season 1",
		"[Test Show] Season.01", "测试剧第1季 全12集", "测试剧S01E01E02",
		"Test Show Season 1 S01E08-S01E12", "测试剧 第1季 第01-12集", "Test Show S01",
		"测试剧第1季第01集", "Test Show 01x08-01x12",
	} {
		if !MatchesSeasonReleaseTitle(name, titles, 1) {
			t.Errorf("rejected %q", name)
		}
	}
	for _, name := range []string{
		"Test Show Complete", "Test Show E01-E12", "Test Show S02", "Test Show S01-S02", "Test Show S01-02",
		"Test Show S01E08-S02E12", "Test Show S01 Season 2", "Test Show S01 第2季", "Test Show Season 1-2",
		"Test Show S01 02x12", "Test Show S01S02", "Test Show S01E1200", "测试剧第1-2季", "测试剧第1季第2季",
		"Test Show Origins S01", "The Test Show Season 1", "Test Show [Origins] S01",
		"Test Show 1080p Origins S01", "Test.Show.S01E08Origins", "Test Shows S01",
		"测试剧前传第1季", "测试剧 第1季 前传 第1集", "[Test Show] Origins S01", "S01 Test Show",
	} {
		if MatchesSeasonReleaseTitle(name, titles, 1) {
			t.Errorf("accepted %q", name)
		}
	}
}
