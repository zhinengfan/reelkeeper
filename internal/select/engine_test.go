package selector

import (
	"errors"
	"strings"
	"testing"
)

// sampleDarkGlory has two exact-title entries with different year/area/class, plus the
// spin-offs. It is the fixture every "selection must not mix across series" test starts from.
func sampleDarkGlory() []Candidate {
	return []Candidate{
		{Site: "demoalpha", ID: 145126, Title: "黑暗荣耀", Year: 2024, Area: "中国大陆", Class: "现代都市", Remarks: "第41-66集完结"},
		{Site: "demoalpha", ID: 144339, Title: "黑暗荣耀之女佣归来", Year: 2024, Area: "中国大陆", Class: "反转爽剧", Remarks: "第61-80集完结"},
		{Site: "demoalpha", ID: 7747, Title: "黑暗荣耀", Year: 2022, Area: "韩国", Class: "韩剧", Remarks: "第08集",
			Actor: "宋慧乔,李到晛,林智妍"},
		{Site: "demoalpha", ID: 5560, Title: "黑暗荣耀 第二季", Year: 2023, Area: "韩国", Class: "韩剧", Remarks: "第8集",
			Actor: "宋慧乔,李到晛,郑成日"},
	}
}

// TestPickYearFilterIsSymmetric: the year decides,
// and it is symmetric instead of preferring one side.
func TestPickYearFilterIsSymmetric(t *testing.T) {
	candidates := sampleDarkGlory()

	decision, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, nil)
	if err != nil {
		t.Fatalf("2022: %v", err)
	}
	if got := decision.Candidate.ID; got != 7747 {
		t.Errorf("2022 picked vod=%d (%d %s), want 7747", got, decision.Candidate.Year, decision.Candidate.Area)
	}
	if decision.Score != 140 {
		t.Errorf("2022 score = %d, want 140 (100 exact + 30 韩剧 + 10 actor)", decision.Score)
	}
	for _, want := range []string{"exact title 100", "category match 30 (韩剧)", "cast listed 10"} {
		if !strings.Contains(decision.ReasonText(), want) {
			t.Errorf("2022 reason %q missing %q", decision.ReasonText(), want)
		}
	}

	decision, err = Pick(candidates, Query{Title: "黑暗荣耀", Year: 2024}, nil)
	if err != nil {
		t.Fatalf("2024: %v", err)
	}
	if got := decision.Candidate.ID; got != 145126 {
		t.Errorf("2024 picked vod=%d (%d %s), want 145126", got, decision.Candidate.Year, decision.Candidate.Area)
	}
	if decision.Score != 105 {
		t.Errorf("2024 score = %d, want 105 (100 exact + 5 完结)", decision.Score)
	}
}

// TestPickWithoutYearRefusesSameName: two exact-title
// entries and no year is an ambiguity, even though metadata points differ. The
// score gap (140 vs 105) must not silently decide which show was meant.
func TestPickWithoutYearRefusesSameName(t *testing.T) {
	_, err := Pick(sampleDarkGlory(), Query{Title: "黑暗荣耀"}, nil)
	if !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("error = %v, want ErrAmbiguous", err)
	}
	message := err.Error()
	for _, want := range []string{"145126", "7747", "2024", "2022", "中国大陆", "韩国", "现代都市", "韩剧", "exact title", "no automatic selection"} {
		if !strings.Contains(message, want) {
			t.Errorf("ambiguity error is missing %q:\n%s", want, message)
		}
	}
	if strings.Contains(message, "5560") || strings.Contains(message, "144339") {
		t.Errorf("ambiguity table should list only the winning title tier:\n%s", message)
	}
	if !strings.Contains(message, "require_unique") {
		t.Errorf("hint should name the knob:\n%s", message)
	}
}

// TestContainsIsWeakSignal is the pitfall from 2026-10-24: containment must not
// be decisive. "狂飙" has no exact entry on demoalpha; the documentary
// "纳斯卡：全速狂飙 第二季" merely contains it, and a 2026 short drama contains
// it too. 20 + 10 + 5 stays below the 60 gate.
func TestContainsIsWeakSignal(t *testing.T) {
	candidates := []Candidate{
		{Site: "demoalpha", ID: 76137, Title: "纳斯卡：全速狂飙 第二季", Year: 2025, Area: "美国", Class: "记录片", Remarks: "第5集完结"},
		{Site: "demoalpha", ID: 115045, Title: "开局暴打村霸，狂飙1988", Year: 2026, Area: "中国大陆", Class: "穿越年代",
			Actor: "孙钰哲,郭佑", Remarks: "全集完结"},
	}

	_, err := Pick(candidates, Query{Title: "狂飙"}, nil)
	if !errors.Is(err, ErrBelowThreshold) {
		t.Fatalf("error = %v, want ErrBelowThreshold", err)
	}
	message := err.Error()
	for _, want := range []string{"best score 35 below minimum 60", "76137", "115045", "115045", "title contains 20", "min_score", "rejected"} {
		if !strings.Contains(message, want) {
			t.Errorf("below-threshold error is missing %q:\n%s", want, message)
		}
	}
}

// TestPrefixOutranksContains keeps the three title tiers ordered: a prefix hit
// is a stronger signal than a containment hit, even though it is not exact.
func TestPrefixOutranksContains(t *testing.T) {
	candidates := []Candidate{
		{Site: "demoalpha", ID: 1, Title: "玄彬爱的迫降花絮", Year: 2019, Area: "韩国", Class: "韩剧", Actor: "A", Remarks: "完结"},
		{Site: "demoalpha", ID: 2, Title: "爱的迫降未删减版", Year: 2019, Area: "韩国", Class: "韩剧"},
	}
	decision, err := Pick(candidates, Query{Title: "爱的迫降", Year: 2019}, nil)
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if decision.Candidate.ID != 2 {
		t.Errorf("picked vod=%d, want 2 (prefix beats contains)", decision.Candidate.ID)
	}
	if !strings.Contains(decision.ReasonText(), "title prefix 50") {
		t.Errorf("reason = %q, want 标题前缀 50", decision.ReasonText())
	}
}

// TestYearFilterThatDropsEverythingNamesTheYears is 's real
// shape: every demoalpha hit for 狂飙 is a 2025/2026 short drama, so a 2023 query
// must fail loudly with the years (not silently pick a 2026 entry).
func TestYearFilterThatDropsEverythingNamesTheYears(t *testing.T) {
	candidates := []Candidate{
		{Site: "demoalpha", ID: 76137, Title: "纳斯卡：全速狂飙 第二季", Year: 2025, Area: "美国", Class: "纪录片"},
		{Site: "demoalpha", ID: 113849, Title: "狂飙之浴血玫瑰", Year: 2026, Area: "中国大陆", Class: "现代都市", Actor: "龚若兰"},
	}
	_, err := Pick(candidates, Query{Title: "狂飙", Year: 2023}, nil)
	if !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("error = %v, want ErrAllFiltered", err)
	}
	message := err.Error()
	for _, want := range []string{"candidates filtered out", "2025", "2026", "target 2023", "76137", "113849", "year_tolerance"} {
		if !strings.Contains(message, want) {
			t.Errorf("all-filtered error is missing %q:\n%s", want, message)
		}
	}
	if strings.Contains(message, "best score") {
		t.Errorf("all-filtered error must not pretend a score was reached:\n%s", message)
	}
}

// TestSeasonMismatchIsFiltered keeps the season-mismatch bug dead: a 2023 second season is
// within the 2022±1 window and would score 60 (contains 20 + 韩剧 30 + actor 10),
// which is exactly the gate. It must be eliminated by the season rule instead.
func TestSeasonMismatchIsFiltered(t *testing.T) {
	candidates := []Candidate{
		{Site: "demoalpha", ID: 5560, Title: "黑暗荣耀 第二季", Year: 2023, Area: "韩国", Class: "韩剧",
			Actor: "宋慧乔,李到晛", Remarks: "第8集"},
	}
	_, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, nil)
	if !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("error = %v, want ErrAllFiltered", err)
	}
	message := err.Error()
	if !strings.Contains(message, "different season") {
		t.Errorf("error should say the season differs:\n%s", message)
	}
	if !strings.Contains(message, "5560") {
		t.Errorf("error should name the rejected vod:\n%s", message)
	}

	// Asking for the second season explicitly still works.
	decision, err := Pick(candidates, Query{Title: "黑暗荣耀 第二季", Year: 2023}, nil)
	if err != nil {
		t.Fatalf("explicit season query: %v", err)
	}
	if decision.Candidate.ID != 5560 {
		t.Errorf("picked vod=%d, want 5560", decision.Candidate.ID)
	}
}

// TestExactTitleBeatsContains is the aggregation win: the wrong site answers
// first with a spin-off, the right site has the exact entry.
func TestExactTitleBeatsContains(t *testing.T) {
	candidates := []Candidate{
		{Site: "site1", ID: 1, Title: "黑暗荣耀之女佣归来", Year: 2024, Area: "中国大陆", Class: "现代都市", Actor: "A"},
		{Site: "site2", ID: 7747, Title: "黑暗荣耀", Year: 2022, Area: "韩国", Class: "韩剧", Actor: "宋慧乔"},
	}
	decision, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, nil)
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if decision.Candidate.Site != "site2" || decision.Candidate.ID != 7747 {
		t.Errorf("picked %s|%d, want site2|7747", decision.Candidate.Site, decision.Candidate.ID)
	}
	if decision.Sites != 2 || decision.Total != 2 {
		t.Errorf("sites=%d total=%d, want 2/2", decision.Sites, decision.Total)
	}
}

// TestCrossSiteDuplicateNeedsASiteBonus documents the two-site reality: the same
// show on two sites is a tie; site_bonus (or require_unique: false) is the knob.
func TestCrossSiteDuplicateNeedsASiteBonus(t *testing.T) {
	candidates := []Candidate{
		{Site: "a", ID: 1, Title: "黑暗荣耀", Year: 2022, Area: "韩国", Class: "韩剧", Actor: "宋慧乔"},
		{Site: "b", ID: 2, Title: "黑暗荣耀", Year: 2022, Area: "韩国", Class: "韩剧", Actor: "宋慧乔"},
	}

	_, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, nil)
	if !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("error = %v, want ErrAmbiguous", err)
	}
	if !strings.Contains(err.Error(), "candidates tied") || !strings.Contains(err.Error(), "score=140") {
		t.Errorf("ambiguity error should say the scores tie:\n%s", err)
	}

	rules := DefaultRules()
	rules.Scoring.SiteBonus = map[string]int{"b": 5}
	decision, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, rules)
	if err != nil {
		t.Fatalf("with site_bonus: %v", err)
	}
	if decision.Candidate.Site != "b" || decision.Score != 145 {
		t.Errorf("picked %s score=%d, want b/145", decision.Candidate.Site, decision.Score)
	}
	if !strings.Contains(decision.ReasonText(), "site bonus 5 (b)") {
		t.Errorf("reason = %q, want the site bonus named", decision.ReasonText())
	}

	rules = DefaultRules()
	rules.RequireUnique = false
	if _, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, rules); err != nil {
		t.Fatalf("require_unique=false: %v", err)
	}
}

func TestTypeBlacklistDropsEvenAnExactTitle(t *testing.T) {
	candidates := []Candidate{
		{Site: "demoalpha", ID: 9, Title: "黑暗荣耀", Year: 2022, Area: "中国大陆", Class: "反转爽剧", Actor: "A", Remarks: "完结"},
	}
	_, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, nil)
	if !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("error = %v, want ErrAllFiltered", err)
	}
	for _, want := range []string{"type_blacklist", "反转爽剧"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\n%s", want, err)
		}
	}
}

func TestAreaWhitelistAndAreaMatch(t *testing.T) {
	candidates := []Candidate{
		{Site: "demoalpha", ID: 7747, Title: "黑暗荣耀", Year: 2022, Area: "韩国", Class: "韩剧"},
		{Site: "demoalpha", ID: 145126, Title: "黑暗荣耀", Year: 2022, Area: "中国大陆", Class: "现代都市"},
	}

	rules := DefaultRules()
	rules.Filters.AreaWhitelist = []string{"韩国"}
	decision, err := Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022}, rules)
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if decision.Candidate.ID != 7747 {
		t.Errorf("picked vod=%d, want 7747 (the Korean one)", decision.Candidate.ID)
	}

	// area_match adds points when the query knows the area (rk auto does), and a
	// raw ISO code is a recognized region (AreaCode): "KR" matches 韩国 and, since
	// 2022±1 keeps both entries in the window, only the region conflict removes
	// the 2024 mainland entry — so the pick is unambiguous instead of ambiguous.
	decision, err = Pick(candidates, Query{Title: "黑暗荣耀", Year: 2022, Area: "KR"}, nil)
	if err != nil {
		t.Fatalf("Pick with area KR: %v", err)
	}
	if decision.Candidate.ID != 7747 {
		t.Fatalf("picked vod=%d, want 7747; the mainland entry must lose on region evidence", decision.Candidate.ID)
	}

	decision, err = Pick([]Candidate{candidates[0]}, Query{Title: "黑暗荣耀", Year: 2022, Area: "韩国"}, nil)
	if err != nil {
		t.Fatalf("Pick with area: %v", err)
	}
	if decision.Score != 155 {
		t.Errorf("score = %d, want 155 (100 exact + 30 韩剧 + 25 韩国)", decision.Score)
	}
	if !strings.Contains(decision.ReasonText(), "region match 25 (韩国)") {
		t.Errorf("reason = %q, want the area hit", decision.ReasonText())
	}
}

func TestUnknownYearIsNotAMismatch(t *testing.T) {
	candidates := []Candidate{
		{Site: "demoalpha", ID: 42, Title: "命运石之门", Year: 0, Area: "日本", Class: "日剧"},
	}
	decision, err := Pick(candidates, Query{Title: "命运石之门", Year: 2012}, nil)
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if decision.Candidate.ID != 42 {
		t.Errorf("picked vod=%d, want 42", decision.Candidate.ID)
	}
}

func TestNoCandidatesAndEmptyQuery(t *testing.T) {
	if _, err := Pick(nil, Query{Title: "狂飙"}, nil); !errors.Is(err, ErrNoCandidates) {
		t.Fatalf("nil candidates: %v, want ErrNoCandidates", err)
	}
	if _, err := Pick(sampleDarkGlory(), Query{Title: "  "}, nil); !errors.Is(err, ErrEmptyQuery) {
		t.Fatalf("blank query: %v, want ErrEmptyQuery", err)
	}
}

// TestDefaultRulesAreUnchanged pins the built-in CMS defaults (the original
// numbers) and keeps them self-consistent: title_contains alone must never
// pass the min_score gate. It reads no YAML on purpose -- the shipped example
// files are compared against these defaults by internal/config's
// TestSelectionExamplesMatchDefaults.
func TestDefaultRulesAreUnchanged(t *testing.T) {
	rules := DefaultRules()
	if rules.Filters.YearTolerance != 1 || rules.MinScore != 60 || !rules.RequireUnique {
		t.Errorf("defaults = %+v, want tolerance 1 / min 60 / unique", rules)
	}
	if rules.Scoring.TitleContains != 20 || rules.Scoring.TitleExact != 100 {
		t.Errorf("title weights = %+v, want 100/20", rules.Scoring)
	}
	if rules.Scoring.TitleContains >= rules.MinScore {
		t.Errorf("title_contains %d must stay below min_score %d (weak signal)",
			rules.Scoring.TitleContains, rules.MinScore)
	}
	if err := rules.Validate(); err != nil {
		t.Errorf("default rules invalid: %v", err)
	}
}

func TestRulesValidate(t *testing.T) {
	rules := DefaultRules()
	rules.Scoring.TitleExact = -1
	if err := rules.Validate(); err == nil {
		t.Error("negative weight accepted")
	}
	rules = DefaultRules()
	rules.Filters.YearTolerance = -1
	if err := rules.Validate(); err == nil {
		t.Error("negative year_tolerance accepted")
	}
	rules = DefaultRules()
	rules.Filters.TypeBlacklist = append(rules.Filters.TypeBlacklist, "韩剧")
	if err := rules.Validate(); err == nil {
		t.Error("a type in both whitelist and blacklist was accepted")
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"爱的迫降 (2019)":     "爱的迫降",
		"  Squid   Game ": "squidgame",
		"顶楼·第二季":          "顶楼第二季",
		"黑暗荣耀":            "黑暗荣耀",
		"黑暗荣耀 2022":       "黑暗荣耀",
		"狂飙1998":          "狂飙1998", // the year is part of the title, not a release suffix
		"狂飙 1998":         "狂飙",
		"２０２２ 黑暗荣耀":       "2022黑暗荣耀",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
	if Normalize("黑暗荣耀 第二季") == Normalize("黑暗荣耀") {
		t.Error("Normalize must keep season markers apart")
	}
}

func TestParseYear(t *testing.T) {
	cases := map[string]int{
		"2022":       2022,
		"2022-10-05": 2022,
		"2022年":      2022,
		"":           0,
		"未知":         0,
		"0":          0,
	}
	for raw, want := range cases {
		if got := ParseYear(raw); got != want {
			t.Errorf("ParseYear(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestAreaForOrigin(t *testing.T) {
	if got := AreaForOrigin("kr"); got != "韩国" {
		t.Errorf("AreaForOrigin(kr) = %q, want 韩国", got)
	}
	if got := AreaForOrigin("ZZ"); got != "" {
		t.Errorf("AreaForOrigin(ZZ) = %q, want empty", got)
	}
	if !areaMatches("中国香港", "香港") {
		t.Error("中国香港 should match 香港")
	}
}

func TestTitleTier(t *testing.T) {
	cases := []struct {
		wanted, title string
		want          int
	}{
		{"黑暗荣耀", "黑暗荣耀", TierExact},
		{"黑暗荣耀", "黑暗荣耀 (2022)", TierExact},
		{"黑暗荣耀", "黑暗荣耀 第二季", TierContains},
		{"狂飙", "狂飙之浴血玫瑰", TierPrefix},
		{"狂飙", "纳斯卡：全速狂飙 第二季", TierContains},
		{"狂飙", "爱的迫降", TierNone},
	}
	for _, tc := range cases {
		if got := titleTier(Normalize(tc.wanted), Normalize(tc.title)); got != tc.want {
			t.Errorf("titleTier(%q, %q) = %d, want %d", tc.wanted, tc.title, got, tc.want)
		}
	}
}

func TestRequireTitleRejectsTruncatedName(t *testing.T) {
	q := Query{Title: "黑暗荣耀", Area: "韩国"}
	rows := []Candidate{{Title: "荣耀", Class: "韩剧", Area: "韩国"}}
	if d, err := Pick(rows, q, nil); !errors.Is(err, ErrAllFiltered) {
		t.Errorf("CMS Pick = %v, %v; want ErrAllFiltered", d, err)
	}
	if ranked, err := Rank(rows, q, DefaultRulesFor(KindPan)); !errors.Is(err, ErrAllFiltered) {
		t.Errorf("pan Rank = %v, %v; want ErrAllFiltered", ranked, err)
	}
}
