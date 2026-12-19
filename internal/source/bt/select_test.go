package bt

import (
	"testing"
)

// gb builds a byte count from GB so the size thresholds in the tests read
// like the policy fields.
func gb(value float64) int64 {
	return int64(value * float64(gigabyte))
}

func release(title string, seeders int, sizeGB float64) Release {
	return Release{
		Title:   title,
		Seeders: seeders,
		Size:    gb(sizeGB),
		Indexer: "indexer",
	}
}

func TestSelectFiltersBySeeders(t *testing.T) {
	rels := []Release{
		release("Show.S01E01.1080p", 0, 2),
		release("Show.S01E01.1080p-GOOD", 5, 2),
	}
	best, rest := Select(rels, SelectPolicy{MinSeeders: 1})
	if best == nil {
		t.Fatal("Select returned nil, want the seeded release")
	}
	if best.Title != "Show.S01E01.1080p-GOOD" {
		t.Fatalf("best = %q, want the release with seeders", best.Title)
	}
	if len(rest) != 0 {
		t.Fatalf("rest = %d, want 0 (dead release filtered)", len(rest))
	}
}

func TestSelectFiltersByMaxSize(t *testing.T) {
	rels := []Release{
		release("Show.S01E01.2160p.REMUX", 50, 80),
		release("Show.S01E01.1080p", 5, 3),
	}
	best, rest := Select(rels, SelectPolicy{MaxSizeGB: 30})
	if best == nil || best.Title != "Show.S01E01.1080p" {
		t.Fatalf("best = %+v, want the 3GB release", best)
	}
	if len(rest) != 0 {
		t.Fatalf("rest = %d, want 0 (80GB release filtered)", len(rest))
	}
}

func TestSelectMinimumSizeScalesWithEpisodes(t *testing.T) {
	// 16 episodes × 0.3 GB = 4.8 GB minimum. A 2 GB "complete pack" is
	// truncated or fake and must not outrank a real single episode.
	rels := []Release{
		release("Show.2024.第01-16集.1080p", 100, 2),
		release("Show.S01E01.1080p", 5, 2),
	}
	best, rest := Select(rels, SelectPolicy{})
	if best == nil {
		t.Fatal("Select returned nil")
	}
	if best.Title != "Show.S01E01.1080p" {
		t.Fatalf("best = %q, want the single episode; the 2GB pack is below 16×0.3GB", best.Title)
	}
	if len(rest) != 0 {
		t.Fatalf("rest = %d, want 0", len(rest))
	}

	// A 6 GB pack passes the per-episode floor and has more seeders, so it
	// wins against the single episode.
	rels[0].Size = gb(6)
	best, _ = Select(rels, SelectPolicy{})
	if best == nil || best.Title != "Show.2024.第01-16集.1080p" {
		t.Fatalf("best = %+v, want the 6GB pack", best)
	}
}

func TestSelectPreferTagsBeatSeeders(t *testing.T) {
	rels := []Release{
		release("Show.S01E01.1080p.WEB-DL", 500, 3),
		release("Show.S01E01.1080p.HDR.中字", 2, 3),
	}
	best, rest := Select(rels, SelectPolicy{PreferTags: []string{"HDR", "中字"}})
	if best == nil || best.Title != "Show.S01E01.1080p.HDR.中字" {
		t.Fatalf("best = %+v, want the two-tag release", best)
	}
	if len(rest) != 1 || rest[0].Title != "Show.S01E01.1080p.WEB-DL" {
		t.Fatalf("rest = %+v, want the 500-seeder release as fallback", rest)
	}
}

func TestSelectMoreSeedersWinsWhenTagsTie(t *testing.T) {
	rels := []Release{
		release("Show.S01E01.1080p", 3, 2),
		release("Show.S01E01.1080p", 40, 5),
	}
	best, _ := Select(rels, SelectPolicy{})
	if best == nil || best.Seeders != 40 {
		t.Fatalf("best = %+v, want 40 seeders", best)
	}
}

func TestSelectSmallerSizeWinsWhenScoreTies(t *testing.T) {
	rels := []Release{
		release("Show.S01E01.1080p", 10, 8),
		release("Show.S01E01.1080p", 10, 3),
	}
	best, _ := Select(rels, SelectPolicy{})
	if best == nil || best.Size != gb(3) {
		t.Fatalf("best = %+v, want the 3GB release", best)
	}
}

func TestSelectCapsIndexerSeederEstimates(t *testing.T) {
	// Both are above seederCap, so the lying 5000-seeder release does not get
	// an automatic win; the smaller release wins the tie.
	rels := []Release{
		release("Show.S01E01.1080p.BLOATED", 5000, 20),
		release("Show.S01E01.1080p", 200, 3),
	}
	best, _ := Select(rels, SelectPolicy{})
	if best == nil || best.Title != "Show.S01E01.1080p" {
		t.Fatalf("best = %+v, want the 3GB release after the seeder cap", best)
	}
}

func TestSelectReturnsRankedAlternatives(t *testing.T) {
	rels := []Release{
		release("Show.S01E01.2160p", 10, 10),
		release("Show.S01E01.1080p", 30, 3),
		release("Show.S01E01.720p", 2, 1),
		release("Show.S01E01.1080p.中字", 1, 3),
	}
	best, rest := Select(rels, SelectPolicy{PreferTags: []string{"中字"}})
	if best == nil || best.Title != "Show.S01E01.1080p.中字" {
		t.Fatalf("best = %+v", best)
	}
	if len(rest) != 3 {
		t.Fatalf("rest = %d, want all 3 alternatives for fallback", len(rest))
	}
	want := []string{
		"Show.S01E01.1080p", // 30 seeders
		"Show.S01E01.2160p", // 10 seeders
		"Show.S01E01.720p",  // 2 seeders
	}
	for i, title := range want {
		if rest[i].Title != title {
			t.Errorf("rest[%d] = %q, want %q", i, rest[i].Title, title)
		}
	}
}

func TestSelectDeterministicTieBreak(t *testing.T) {
	// Identical score, size and seeders: title then indexer give a total order,
	// so two runs must agree and a fallback list is stable.
	first := Release{Title: "B.Show.S01E01.1080p", Seeders: 5, Size: gb(2), Indexer: "z"}
	second := Release{Title: "A.Show.S01E01.1080p", Seeders: 5, Size: gb(2), Indexer: "a"}

	best, rest := Select([]Release{first, second}, SelectPolicy{})
	if best == nil || best.Title != "A.Show.S01E01.1080p" {
		t.Fatalf("best = %+v, want alphabetical tie-break", best)
	}
	if len(rest) != 1 || rest[0].Title != "B.Show.S01E01.1080p" {
		t.Fatalf("rest = %+v", rest)
	}
}

func TestSelectNoUsableRelease(t *testing.T) {
	best, rest := Select([]Release{
		release("Show.S01E01.1080p", 0, 2),
		release("Show.S01E01.1080p", 5, 500),
	}, SelectPolicy{})
	if best != nil || rest != nil {
		t.Fatalf("Select = %+v, %+v; want nil, nil", best, rest)
	}

	best, rest = Select(nil, SelectPolicy{})
	if best != nil || rest != nil {
		t.Fatalf("Select(nil) = %+v, %+v; want nil, nil", best, rest)
	}
}

func TestSelectZeroPolicyUsesDefaults(t *testing.T) {
	if got := (SelectPolicy{}).withDefaults(); got.MinSeeders != DefaultMinSeeders || got.MaxSizeGB != DefaultMaxSizeGB {
		t.Fatalf("withDefaults = %+v", got)
	}
	// A 0-seeder release must still be rejected by the zero-value policy.
	best, _ := Select([]Release{release("Show.S01E01.1080p", 0, 2)}, SelectPolicy{})
	if best != nil {
		t.Fatalf("zero-value policy selected a dead release: %+v", best)
	}
}

func TestInferEpisodeCount(t *testing.T) {
	cases := []struct {
		title string
		want  int
	}{
		{"Show.S01E01-E16.1080p", 16},
		{"Show.S01E01E16.1080p", 16},
		{"Show.S01E01-08.1080p", 8},
		{"Show.第01-16集.1080p", 16},
		{"Show.全12集.1080p", 12},
		{"Show.12集全.1080p", 12},
		{"Show.S01E01.1080p", 1},
		{"Show.2024.1080p", 1},
		{"第1-999集", 200}, // clamped: a hostile title must not explode the minimum
	}
	for _, tc := range cases {
		if got := inferEpisodeCount(tc.title); got != tc.want {
			t.Errorf("inferEpisodeCount(%q) = %d, want %d", tc.title, got, tc.want)
		}
	}
}
