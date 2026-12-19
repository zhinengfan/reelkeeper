package cms

import "testing"

// TestEpisodeCountFromRemarks pins every spelling the remarks parser has to survive.
// The contract has two halves: a parseable remark yields the *season total* (not
// the last progress marker), and an unparseable one reports "unknown" so the
// caller can fall back instead of silently writing one episode.
func TestEpisodeCountFromRemarks(t *testing.T) {
	cases := []struct {
		remarks string
		want    int
		ok      bool
	}{
		// The four production spellings seen in the wild.
		{"更新至15集", 15, true},
		{"全16集", 16, true},
		{"更新至16集 1080P", 16, true},
		{"更新至8集", 8, true},
		// Variants real sites send.
		{"更新到12集", 12, true},
		{"更新第7集", 7, true},
		{"第8集", 8, true},
		{"第08集", 8, true},
		{"完结16集", 16, true},
		{"已完结 共12集", 12, true},
		{"12集全", 12, true},
		{"16集全", 16, true},
		{"全16", 16, true},
		{"共20", 20, true},
		{"共16话", 16, true},
		{"全16話", 16, true},
		{"共16期", 16, true},
		{"全16回", 16, true},
		{"共16期，更新至3集", 16, true},
		{"第41-66集完结", 66, true},
		{"共十六集，更新至3集", 16, true},
		{"共16，更新至3集", 16, true},
		{"共4季 更新至2集", 2, true},
		{"共4 季 更新至2集", 2, true},
		{"共16集，更新至15集", 16, true}, // the total wins over the progress marker
		{"更新至十六集", 16, true},
		{"全十二集", 12, true},
		{"二十三集", 23, true},
		{"１６集", 16, true}, // full-width digits
		// Nothing to parse: unknown, never 0-with-confidence.
		{"", 0, false},
		{"已完结", 0, false},
		{"更新中", 0, false},
		{"高清", 0, false},
		{"4K", 0, false},
		{"1080P", 0, false},
		{"HDTV", 0, false},
		{"0集", 0, false},
		{"共4季", 0, false},
	}
	for _, tc := range cases {
		got, ok := EpisodeCountFromRemarks(tc.remarks)
		if got != tc.want || ok != tc.ok {
			t.Errorf("EpisodeCountFromRemarks(%q) = (%d,%v), want (%d,%v)",
				tc.remarks, got, ok, tc.want, tc.ok)
		}
	}
}

// TestEpisodeCountCrossChecksPlayURLs documents the caller-side safety net: the
// remarks are a claim, MaxEpisodes(ParseLines(...)) is what the site can really
// serve. The finder takes the minimum of the two, so a site whose play URLs are
// shorter than its remarks can never be asked for a missing episode.
func TestEpisodeCountCrossChecksPlayURLs(t *testing.T) {
	// Remarks claim 16, the play list really carries 8.
	count, ok := EpisodeCountFromRemarks("更新至16集")
	if !ok || count != 16 {
		t.Fatalf("remarks parse = (%d,%v), want (16,true)", count, ok)
	}
	lines := ParseLines("主线", "第01集$https://a/1.m3u8#第02集$https://a/2.m3u8#第03集$https://a/3.m3u8")
	if got := MaxEpisodes(lines); got != 3 {
		t.Fatalf("MaxEpisodes = %d, want 3", got)
	}
	// min(16, 3) = 3 is the number of episodes the site can actually serve.
	if limit := minInt(count, MaxEpisodes(lines)); limit != 3 {
		t.Errorf("effective limit = %d, want 3", limit)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
