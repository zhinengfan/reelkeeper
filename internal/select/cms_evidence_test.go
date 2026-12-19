package selector

import (
	"errors"
	"strings"
	"testing"
)

// These tests pin the CMS identity evidence (CMS year vs same-name-different-work)
// that the field report located: demoalpha answered `wd=黑暗荣耀` with a 2024 mainland short
// drama first and the 2022 Korean drama later, both with the exact title, and the
// old picker took the first hit. The fixture below is the sanitized shape of that
// answer (ids and years as reported; class/remarks as reported).
//
// Evidence rules:
//   - title: exact > prefix > contains (only the first two can carry identity);
//   - season: a different season marker is a conflict (season_strict);
//   - region: both sides recognized and different = a conflict (area_conflict);
//   - year: compared against the request's target years (the broadcast years of the
//     requested episodes, when metadata states them) and otherwise against the
//     premiere year: earlier = a conflict, ±tolerance = accepted, later = a
//     conflict unless the later year *is* a target year. Title + region never
//     prove a later period (see TestCMSRemakeIsNotAYearlyEntry).
func darkGloryCandidates() []Candidate {
	return []Candidate{
		{Site: "demoalpha", ID: 145126, Title: "黑暗荣耀", Year: 2024, Area: "中国大陆", Class: "现代都市", Remarks: "第41-66集完结"},
		{Site: "demoalpha", ID: 144339, Title: "黑暗荣耀之女佣归来", Year: 2024, Area: "中国大陆", Class: "反转爽剧"},
		{Site: "demoalpha", ID: 7747, Title: "黑暗荣耀", Year: 2022, Area: "韩国", Class: "韩剧", Actor: "宋慧乔,李到晛"},
		{Site: "demoalpha", ID: 5560, Title: "黑暗荣耀 第二季", Year: 2023, Area: "韩国", Class: "韩剧"},
	}
}

// TestCMSAreaCodeVocabulary is the region vocabulary every layer shares now:
// registry origin → CMS area text (AreaForOrigin) and CMS vod_area → code
// (AreaCode) agree, and a label the table cannot recognize stays unknown instead
// of becoming a conflict.
func TestCMSAreaCodeVocabulary(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"韩国", "KR"}, {"KR", "KR"}, {"Korea", "KR"}, {"韩剧", "KR"},
		{"中国大陆", "CN"}, {"大陆", "CN"}, {"内地", "CN"}, {"中国", "CN"}, {"CN", "CN"},
		{"中国香港", "HK"}, {"香港", "HK"}, {"Hong Kong", "HK"},
		{"中国台湾", "TW"}, {"台灣", "TW"}, {"美国", "US"}, {"USA", "US"}, {"US", "US"},
		{"英国", "GB"}, {"UK", "GB"}, {"日本", "JP"}, {"日番", ""}, {"港台", ""}, {"", ""},
	} {
		if got := AreaCode(tc.raw); got != tc.want {
			t.Errorf("AreaCode(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	// The registry origin → area text mapping must canonicalize back to the same
	// code; otherwise auto/playback and CMS labels would disagree.
	for _, code := range []string{"CN", "KR", "US", "JP", "HK", "TW", "TH", "GB", "FR", "IN"} {
		area := AreaForOrigin(code)
		if area == "" {
			t.Fatalf("AreaForOrigin(%q) is empty", code)
		}
		if got := AreaCode(area); got != normalizeAreaCode(code) {
			t.Errorf("AreaCode(AreaForOrigin(%q)) = %q, want %q", code, got, code)
		}
	}
}

// TestCMSSameNameDifferentWorkRegionConflict is the conflict case: with the
// work's region known, the same-title entry from another region is eliminated, so
// the pick is correct even when the year alone is inconclusive.
func TestCMSSameNameDifferentWorkRegionConflict(t *testing.T) {
	decision, err := Pick(darkGloryCandidates(), Query{Title: "黑暗荣耀", Year: 2022, Area: "韩国"}, DefaultRules())
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if decision.Candidate.ID != 7747 {
		t.Fatalf("picked vod=%d, want 7747 (the 2022 Korean drama)", decision.Candidate.ID)
	}
	if !strings.Contains(decision.ReasonText(), "region match 25") {
		t.Errorf("reasons = %q, want the area hit", decision.ReasonText())
	}
	for _, row := range decision.Rows {
		switch row.Candidate.ID {
		case 145126:
			if !row.Filtered || !strings.Contains(row.FilterReason, "region conflict") {
				t.Errorf("2024 mainland entry = %+v, want eliminated by region conflict", row)
			}
		case 144339:
			if !row.Filtered {
				t.Errorf("the 反转爽剧 spin-off must be filtered, got %+v", row)
			}
		case 5560:
			if !row.Filtered || !strings.Contains(row.FilterReason, "different season") {
				t.Errorf("the second season is a different entry: %+v", row)
			}
		}
	}
}

// TestCMSRegionOnlyDisambiguationWithoutYear: region is enough on its own. The
// same-title pair is ambiguous without evidence; adding the region resolves it
// without needing --year.
func TestCMSRegionOnlyDisambiguationWithoutYear(t *testing.T) {
	rules := DefaultRules()
	if _, err := Pick(darkGloryCandidates(), Query{Title: "黑暗荣耀"}, rules); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("no evidence: err = %v, want ErrAmbiguous (never a silent pick)", err)
	}
	decision, err := Pick(darkGloryCandidates(), Query{Title: "黑暗荣耀", Area: "韩国"}, rules)
	if err != nil {
		t.Fatalf("region-only Pick: %v", err)
	}
	if decision.Candidate.ID != 7747 {
		t.Fatalf("picked vod=%d, want 7747", decision.Candidate.ID)
	}
}

// TestCMSYearEvidenceDirections pins the strength of the year in both
// directions. Earlier than the work is always a conflict; later is a conflict
// unless the same-work evidence proves a continuation.
func TestCMSYearEvidenceDirections(t *testing.T) {
	rules := DefaultRules()
	candidate := func(year int) Candidate {
		return Candidate{Site: "s", ID: 1, Title: "极限挑战", Year: year, Area: "中国大陆", Class: "综艺"}
	}

	// Earlier than the work: no season can air before the work premiered.
	_, err := Pick([]Candidate{candidate(2010)}, Query{Title: "极限挑战", Year: 2015, Area: "中国大陆"}, rules)
	if !errors.Is(err, ErrAllFiltered) || !strings.Contains(err.Error(), "earlier than target") {
		t.Fatalf("earlier year: err = %v, want an earlier-than-work conflict", err)
	}
	// Within tolerance: accepted, old behaviour.
	if _, err := Pick([]Candidate{candidate(2014)}, Query{Title: "极限挑战", Year: 2015, Area: "中国大陆"}, rules); err != nil {
		t.Fatalf("year within tolerance: %v", err)
	}
	// Later than the premiere year with no broadcast-date evidence: conflict, and
	// the reason names the missing evidence instead of quietly continuing.
	_, err = Pick([]Candidate{candidate(2024)}, Query{Title: "极限挑战", Year: 2015}, rules)
	if !errors.Is(err, ErrAllFiltered) || !strings.Contains(err.Error(), "Missing target air year evidence") {
		t.Fatalf("later year without period evidence: err = %v, want an explicit refusal", err)
	}
	// Later with a *different* region: the region rule already eliminates it.
	_, err = Pick([]Candidate{candidate(2024)}, Query{Title: "极限挑战", Year: 2015, Area: "韩国"}, rules)
	if !errors.Is(err, ErrAllFiltered) || !strings.Contains(err.Error(), "region conflict") {
		t.Fatalf("later year with a region conflict: err = %v, want a region conflict", err)
	}
}

// TestCMSLongRunningYearlyEntry is the separate coverage the item asks for:
// a long-running show premiered in 2015 whose site entry is this year's (2024)
// season must be accepted as the same work — the year gap is a continuation, not
// a contradiction — while the decision stays explainable.
func TestCMSLongRunningYearlyEntry(t *testing.T) {
	rules := DefaultRules()
	candidate := Candidate{Site: "s", ID: 9931, Title: "极限挑战", Year: 2024, Area: "中国大陆", Class: "综艺",
		Remarks: "更新至2024-12-31期"}
	// The caller proves the requested episode airs in 2024 (TMDB air date), so the
	// 2024 entry is this season's entry — evidence, not inference.
	query := Query{Title: "极限挑战", Year: 2015, Area: "中国大陆", TargetYears: []int{2024}}
	decision, err := Pick([]Candidate{candidate}, query, rules)
	if err != nil {
		t.Fatalf("yearly entry of a long-running show: %v", err)
	}
	if decision.Candidate.ID != 9931 {
		t.Fatalf("picked vod=%d", decision.Candidate.ID)
	}
	if !strings.Contains(decision.ReasonText(), "matches target air year 2024") {
		t.Errorf("reasons = %q, want the target-year note", decision.ReasonText())
	}

	// Without that evidence the same entry is refused: a later year alone cannot
	// be told apart from a remake.
	if _, err := Pick([]Candidate{candidate},
		Query{Title: "极限挑战", Year: 2015, Area: "中国大陆"}, rules); !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("no period evidence: err = %v, want ErrAllFiltered", err)
	}

	// A target year outside the tolerance window is still a conflict.
	if _, err := Pick([]Candidate{candidate},
		Query{Title: "极限挑战", Year: 2015, Area: "中国大陆", TargetYears: []int{2020}}, rules); !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("wrong target year: err = %v, want ErrAllFiltered", err)
	}
}

// TestCMSRemakeIsNotAYearlyEntry is the review counter-example: a same-name,
// same-region remake has an exact title and an agreeing region, and used to be
// accepted as a "yearly entry" — the wrong film/show was played when it was the
// only candidate. Title + region prove the name, not the period.
func TestCMSRemakeIsNotAYearlyEntry(t *testing.T) {
	rules := DefaultRules()
	for _, tc := range []struct {
		name      string
		candidate Candidate
		query     Query
	}{
		{
			name:      "movie remake, only candidate",
			candidate: Candidate{Site: "s", ID: 9001, Title: "倚天屠龙记", Year: 2019, Area: "中国大陆", Class: "电影", Actor: "x"},
			query:     Query{Title: "倚天屠龙记", Year: 1994, Area: "中国大陆", MediaType: "movie"},
		},
		{
			name:      "tv remake, only candidate",
			candidate: Candidate{Site: "s", ID: 9002, Title: "射雕英雄传", Year: 2017, Area: "中国大陆", Class: "国产剧", Actor: "x"},
			query:     Query{Title: "射雕英雄传", Year: 1983, Area: "中国大陆"},
		},
		{
			name:      "renamed-region-agnostic remake (no area on either side)",
			candidate: Candidate{Site: "s", ID: 9003, Title: "红楼梦", Year: 2010, Class: "国产剧", Actor: "x"},
			query:     Query{Title: "红楼梦", Year: 1987},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := Pick([]Candidate{tc.candidate}, tc.query, rules)
			if err == nil {
				t.Fatalf("remake accepted as a yearly entry: vod=%d (%s %d); it must be refused",
					decision.Candidate.ID, decision.Candidate.Title, decision.Candidate.Year)
			}
			if !errors.Is(err, ErrAllFiltered) {
				t.Fatalf("err = %v, want ErrAllFiltered", err)
			}
			if !strings.Contains(err.Error(), "Missing target air year evidence") {
				t.Errorf("error should name the missing period evidence:\n%s", err)
			}
		})
	}

	// The same remake is still a conflict when the period *is* known.
	remake := Candidate{Site: "s", ID: 9001, Title: "倚天屠龙记", Year: 2019, Area: "中国大陆", Class: "电影", Actor: "x"}
	if _, err := Pick([]Candidate{remake},
		Query{Title: "倚天屠龙记", Year: 1994, Area: "中国大陆", MediaType: "movie", TargetYears: []int{1994}},
		rules); !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("remake with a known period: err = %v, want ErrAllFiltered", err)
	}
}

// TestCMSYearAnchorsAreJudgedSeparately is the second review counter-example: the
// anchor set was treated as one interval, so with a 2015 premiere and a 2024 airing
// year a 2019 same-name same-region entry fell "inside the range" and was accepted
// as an exact year — although neither anchor provides evidence for 2019. Tolerance
// now applies to each anchor on its own, and a year in the gap between anchors is
// refused with its own reason.
func TestCMSYearAnchorsAreJudgedSeparately(t *testing.T) {
	rules := DefaultRules()
	longRunning := func(year int) Candidate {
		return Candidate{Site: "s", ID: 5100 + int64(year-2000), Title: "极限挑战", Year: year,
			Area: "中国大陆", Class: "综艺", Actor: "x"}
	}
	query := Query{Title: "极限挑战", Year: 2015, Area: "中国大陆", TargetYears: []int{2024}}

	// Both anchors stay compatible: the premiere year and the actual airing year.
	for _, year := range []int{2015, 2016, 2024, 2023} {
		if _, err := Pick([]Candidate{longRunning(year)}, query, rules); err != nil {
			t.Errorf("anchor-compatible year %d: %v (premiere 2015 and target 2024 must both pass)", year, err)
		}
	}

	// The gap between the anchors has no evidence: a 2019 same-name same-region
	// entry must be refused, not read as "inside the range".
	_, err := Pick([]Candidate{longRunning(2019)}, query, rules)
	if !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("2019 between anchors 2015/2024: err = %v, want ErrAllFiltered", err)
	}
	if !strings.Contains(err.Error(), "between target years") || !strings.Contains(err.Error(), "outside each") {
		t.Errorf("gap refusal must name the per-anchor rule:\n%s", err)
	}

	// Outside both ends keeps the earlier/later reasons.
	if _, err := Pick([]Candidate{longRunning(2010)}, query, rules); !errors.Is(err, ErrAllFiltered) ||
		!strings.Contains(err.Error(), "earlier than target") {
		t.Fatalf("year before every anchor: err = %v, want the earlier-than reason", err)
	}
	if _, err := Pick([]Candidate{longRunning(2030)}, query, rules); !errors.Is(err, ErrAllFiltered) ||
		!strings.Contains(err.Error(), "later than target") {
		t.Fatalf("year after every anchor: err = %v, want the later-than reason", err)
	}
}

// TestCMSYearToleranceZeroDisablesTheFilter protects the public contract shared by
// all three entries: year_tolerance <= 0 means "do not filter by year at all"
// (configs/selection.*.example.yaml, Filters.YearTolerance). It must not silently
// become an exact match, and pan's default rules depend on it.
func TestCMSYearToleranceZeroDisablesTheFilter(t *testing.T) {
	candidate := Candidate{Site: "s", ID: 77, Title: "某剧", Year: 2019, Area: "中国大陆", Class: "国产剧", Actor: "x"}
	query := Query{Title: "某剧", Year: 2015, Area: "中国大陆", TargetYears: []int{2024}}

	for _, tolerance := range []int{0, -1} {
		rules := DefaultRules()
		rules.Filters.YearTolerance = tolerance
		decision, err := Pick([]Candidate{candidate}, query, rules)
		if err != nil {
			t.Fatalf("year_tolerance=%d must disable the year filter, got %v", tolerance, err)
		}
		if decision.Index != 0 {
			t.Fatalf("year_tolerance=%d decision = %+v", tolerance, decision)
		}
		if strings.Contains(decision.ReasonText(), "target air year") {
			t.Errorf("year_tolerance=%d still explains a year admission: %q", tolerance, decision.ReasonText())
		}
	}

	// A missing candidate year is missing evidence at any tolerance, including the
	// strict default.
	rules := DefaultRules()
	unknown := Candidate{Site: "s", ID: 78, Title: "某剧", Area: "中国大陆", Class: "国产剧", Actor: "x"}
	if _, err := Pick([]Candidate{unknown}, Query{Title: "某剧", Year: 2015, Area: "中国大陆"}, rules); err != nil {
		t.Fatalf("candidate without vod_year must stay eligible: %v", err)
	}
}

// TestCMSRegionConflictNeedsOneUnambiguousRegion pins the hard-filter threshold:
// a hard elimination must rest on an unambiguous single region on both sides.
// A multi-region label (a co-production) that includes the target region must not
// be eliminated, and a label that cannot be reduced to one region is missing
// evidence — only the proven single-region counter-example still conflicts.
func TestCMSRegionConflictNeedsOneUnambiguousRegion(t *testing.T) {
	rules := DefaultRules()
	work := Query{Title: "某剧", Year: 2022, Area: "韩国", MediaType: "tv"}

	tests := []struct {
		name   string
		area   string
		filter bool
		why    string
	}{
		{"single, different region conflicts", "中国大陆", true, "the 015 counter-example"},
		{"single, same region is fine", "韩国", false, ""},
		{"compound label containing the target", "韩国 / 中国香港", false,
			"a co-production is not a different single region"},
		{"compound label without the target", "日本 / 中国香港", false,
			"two recognized regions: the label names no single region"},
		{"unknown label is missing evidence", "港台", false, ""},
		{"bare UK must not swallow Ukraine", "Ukraine", false, ""},
		{"bare UK still means the United Kingdom", "UK", true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			candidate := Candidate{Site: "s", ID: 1, Title: "某剧", Year: 2022, Area: tc.area,
				Class: "韩剧", Actor: "x"}
			decision, err := Pick([]Candidate{candidate}, work, rules)
			if tc.filter {
				if !errors.Is(err, ErrAllFiltered) || !strings.Contains(err.Error(), "region conflict") {
					t.Fatalf("err = %v, want a region conflict (%s)", err, tc.why)
				}
				return
			}
			if err != nil {
				t.Fatalf("label %q must not be hard-filtered (%s): %v", tc.area, tc.why, err)
			}
			if decision.Index != 0 {
				t.Fatalf("decision = %+v", decision)
			}
		})
	}

	// A compound target region is evidence for nothing either: --area may be a
	// co-production label, and it then must not eliminate a single-region entry.
	if _, err := Pick([]Candidate{{Site: "s", ID: 2, Title: "某剧", Year: 2022, Area: "中国大陆", Actor: "x"}},
		Query{Title: "某剧", Year: 2022, Area: "韩国 / 中国香港"}, rules); err != nil {
		t.Fatalf("compound query region must not conflict: %v", err)
	}
}

// TestCMSAreaCodesKeepsTheVocabularySingle documents what the set-based scan adds
// without widening the vocabulary: compound spellings resolve to one region, a
// multi-region label yields several, and unknowns yield none.
func TestCMSAreaCodesKeepsTheVocabularySingle(t *testing.T) {
	tests := []struct {
		raw  string
		want []string
	}{
		{"中国香港", []string{"HK"}},
		{"韩国", []string{"KR"}},
		{"South Korea", []string{"KR"}},
		{"韩国/中国香港", []string{"KR", "HK"}},
		{"中国大陆、香港", []string{"CN", "HK"}},
		{"港台", nil},
		{"Ukraine", nil},
		{"UK", []string{"GB"}},
		{"", nil},
	}
	for _, tc := range tests {
		got := areaCodes(tc.raw)
		if len(got) != len(tc.want) {
			t.Fatalf("areaCodes(%q) = %v, want %v", tc.raw, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("areaCodes(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		}
	}
	// First-match scoring/discovery semantics are unchanged for a compound label.
	if got := AreaCode("韩国 / 中国香港"); got != "HK" {
		t.Fatalf("AreaCode(compound) = %q, want the unchanged first-match answer HK", got)
	}
}

// TestCMSAreaConflictKnob keeps the region check operator-tunable: with it off,
// the engine falls back to the pre-behaviour (region only scores), so the
// same-name pair is ambiguous instead of resolved.
func TestCMSAreaConflictKnob(t *testing.T) {
	// Same year on both sides, so only the region can separate them.
	pair := []Candidate{
		{Site: "s", ID: 7747, Title: "黑暗荣耀", Year: 2022, Area: "韩国", Class: "韩剧", Actor: "x"},
		{Site: "s", ID: 145126, Title: "黑暗荣耀", Year: 2022, Area: "中国大陆", Class: "现代都市", Actor: "x"},
	}
	query := Query{Title: "黑暗荣耀", Year: 2022, Area: "韩国"}
	decision, err := Pick(pair, query, DefaultRules())
	if err != nil {
		t.Fatalf("area_conflict on: %v", err)
	}
	if decision.Candidate.ID != 7747 {
		t.Fatalf("picked vod=%d, want 7747", decision.Candidate.ID)
	}
	off := DefaultRules()
	off.Filters.AreaConflict = boolPtr(false)
	if _, err := Pick(pair, query, off); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("area_conflict=false: err = %v, want ErrAmbiguous", err)
	}
}

// TestCMSMissingEvidenceIsNotAConflict is the "missing evidence ≠ explicit conflict" half: an
// empty or unrecognized vod_area, and an empty query region, must never eliminate
// a candidate.
func TestCMSMissingEvidenceIsNotAConflict(t *testing.T) {
	rules := DefaultRules()
	query := Query{Title: "某剧", Year: 2024, Area: "韩国"}
	for _, tc := range []struct {
		name   string
		area   string
		reason string
	}{
		{"candidate area empty", "", ""},
		{"candidate area unrecognized", "港台", ""},
		{"candidate area agrees", "韩国", ""},
		{"candidate area conflicts", "中国大陆", "region conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := Candidate{Site: "s", ID: 1, Title: "某剧", Year: 2024, Area: tc.area, Class: "韩剧", Actor: "x"}
			decision, err := Pick([]Candidate{candidate}, query, rules)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("missing/agreeing region must not eliminate: %v", err)
				}
				if decision.Index != 0 {
					t.Fatalf("decision = %+v", decision)
				}
				return
			}
			if !errors.Is(err, ErrAllFiltered) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("err = %v, want a %q conflict", err, tc.reason)
			}
		})
	}

	// An unknown query region cannot conflict with anything.
	if _, err := Pick([]Candidate{{Site: "s", ID: 1, Title: "某剧", Year: 2024, Area: "中国大陆", Actor: "x"}},
		Query{Title: "某剧", Year: 2024, Area: "港台"}, rules); err != nil {
		t.Fatalf("unknown query region must not conflict: %v", err)
	}
}

// TestCMSRankSharesTheEvidence guards the auto path's entry point: Rank applies
// exactly the same filters (auto ranks per episode and takes the first row).
func TestCMSRankSharesTheEvidence(t *testing.T) {
	rows, err := Rank(darkGloryCandidates(), Query{Title: "黑暗荣耀", Year: 2022, Area: "韩国"}, DefaultRules())
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if len(rows) != 1 || rows[0].Candidate.ID != 7747 {
		t.Fatalf("rows = %+v, want only the 2022 Korean entry", rows)
	}
}

func TestCMSExplicitRegion(t *testing.T) {
	for _, tc := range []struct {
		origin, area string
		conflict     bool
	}{
		{"KR", "中国大陆/KR", false},
		{"JP", "中国大陆/加拿大", false},
		{"JP", "印度尼西亚", false},
		{"DE", "法国", true}, {"ES", "法国", true}, {"IT", "法国", true},
		{"CN", "South Korea", true}, {"JP", "KR/韩国", true},
	} {
		q := Query{Title: "Show", Area: AreaForOrigin(tc.origin)}
		_, err := Pick([]Candidate{{Title: q.Title, Area: tc.area}}, q, nil)
		if (tc.conflict && !errors.Is(err, ErrAllFiltered)) || (!tc.conflict && err != nil) {
			t.Errorf("origin %s, CMS %s: err = %v, want conflict %v", tc.origin, tc.area, err, tc.conflict)
		}
	}
}

func TestCMSTargetYearExplanation(t *testing.T) {
	q := Query{Title: "Show", TargetYears: []int{2023, 2024}}
	for _, tc := range []struct {
		year int
		note string
	}{
		{2024, "matches target air year 2024"},
		{2025, "within target air year 2024 ±1"},
	} {
		d, err := Pick([]Candidate{{Title: q.Title, Year: tc.year}}, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if text := d.ReasonText(); !strings.Contains(text, tc.note) || strings.Contains(text, "premiere 0") {
			t.Errorf("unexpected year evidence: %s", text)
		}
	}
}
