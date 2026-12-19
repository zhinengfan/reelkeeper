package selector

import (
	"errors"
	"strings"
	"testing"
)

// TestDelimitedMatch is the core of the relevance gate: a release name must
// name a trusted title as a unit. The table is the contract — every "false" row
// is a release that must NOT be downloaded on a guess, and every "true" row is a
// normal release shape that must stay eligible.
func TestDelimitedMatch(t *testing.T) {
	tests := []struct {
		name      string // trusted title
		title     string // release name
		wantMatch bool
		why       string
	}{
		// Chinese titles: containment is not enough, the match must not be glued
		// into a longer Chinese word.
		{"谷雨", "谷雨.S01.1080p.WEB-DL", true, "delimited by dots"},
		{"谷雨", "【谷雨】S01.2160p", true, "delimited by brackets"},
		{"谷雨", "谷雨S01E01.1080p", true, "uppercase release marker after the name"},
		{"谷雨", "谷雨街后巷.2026.S01.2160p", false, "another work whose name starts with the same characters"},
		{"谷雨", "我的谷雨电视剧.2024", false, "preceded by a Chinese character"},
		{"谷雨", "谷雨2.2025.S01", false, "digit suffix = a different entry"},
		{"谷雨 第二季", "谷雨.第二季.S01.1080p", true, "multi-word Chinese name"},
		{"谷雨", "谷雨 第二季.S01", true, "whitespace is a separator"},

		// Latin titles: separator-tolerant matching, no gluing into a longer word.
		{"The Untamed", "The.Untamed.2019.S01.1080p.WEB-DL", true, "dots between the words"},
		{"The Untamed", "The Untamed S01E01", true, "spaces"},
		{"The Untamed", "TheUntamedS01E01.1080p", true, "no separator + uppercase release marker"},
		{"The Untamed", "TheUntamedSPINOFF.S01.1080p", false, "uppercase title continuation"},
		{"Goal", "OWNGOAL.S01.1080p", false, "uppercase title prefix"},
		{"The Untamed", "The.Untamed.S01E01", true, "trailing marker"},
		{"The Untamed", "The.Silent.Stormtrooper.2021", false, "aliasing into a longer word"},
		{"The Untamed", "The.Silent.Sea.2021.S01", false, "a different show"},
		{"The 100", "The.1000.S01.1080p", false, "numeric continuation"},
		{"The 100", "The.100.S03.1080p", true, "exact numeric title"},
		{"1917", "1917.2019.1080p.BluRay", true, "numeric title"},
		{"Spy×Family", "Spy×Family.S01", true, "punctuation inside the title"},

		// Degenerate input never proves anything.
		{"", "Any.Release.1080p", false, "empty name"},
		{"谷雨", "", false, "empty release name"},
	}
	for _, tc := range tests {
		if got := delimitedMatch(tc.title, tc.name); got != tc.wantMatch {
			t.Errorf("delimitedMatch(%q, %q) = %v, want %v (%s)",
				tc.title, tc.name, got, tc.wantMatch, tc.why)
		}
	}
}

// TestQueryTitlesDedupes keeps the trusted list stable: the title comes first
// and a duplicate alias cannot make the engine score the same name twice.
func TestQueryTitlesDedupes(t *testing.T) {
	refs := queryTitles(Query{Title: "陈情令", Aliases: []string{" chen qing ling ", "陈情令", "The Untamed", ""}})
	if len(refs) != 3 {
		t.Fatalf("refs = %+v, want 3 distinct names", refs)
	}
	if refs[0].raw != "陈情令" || refs[0].normalized != "陈情令" {
		t.Fatalf("first ref = %+v, want the query title first", refs[0])
	}
	if refs[2].raw != "The Untamed" {
		t.Fatalf("third ref = %+v, want the alias in order", refs[2])
	}
}

// TestBTRelevanceGate is the engine half: with the shipped
// BT rules an alias is what makes an English-only release eligible, and without
// one the same release is rejected loudly instead of winning on quality points.
func TestBTRelevanceGate(t *testing.T) {
	release := Candidate{
		Site:  "bt",
		Title: "The.Untamed.2019.S01.1080p.WEB-DL.x264-GRP",
		Year:  2019,
		Attrs: map[string]string{
			"resolution": "1080p", "source": "WEB-DL",
			"size_bytes": "3221225472", "gb_per_episode": "3.00",
		},
	}
	rules := DefaultRulesFor(KindBT)

	withAlias := Query{Title: "陈情令", Aliases: []string{"The Untamed"}, Year: 2019, MediaType: "tv"}
	decision, err := Pick([]Candidate{release}, withAlias, rules)
	if err != nil {
		t.Fatalf("Pick with alias: %v", err)
	}
	if decision.Index != 0 {
		t.Fatalf("decision = %+v, want the English release", decision)
	}
	if !strings.Contains(decision.ReasonText(), "The Untamed") {
		t.Fatalf("reason = %q, want it to name the alias that matched", decision.ReasonText())
	}

	withoutAlias := Query{Title: "陈情令", Year: 2019, MediaType: "tv"}
	_, err = Pick([]Candidate{release}, withoutAlias, rules)
	if !errors.Is(err, ErrAllFiltered) {
		t.Fatalf("Pick without alias: err = %v, want ErrAllFiltered", err)
	}
	if !strings.Contains(err.Error(), "no trusted title or alias in release (陈情令)") {
		t.Fatalf("error = %v, want the missing-title-evidence reason", err)
	}
}

// TestBTRelevanceConflictEvidence pins the distinction: an
// explicit conflict eliminates the candidate, missing evidence does not.
func TestBTRelevanceConflictEvidence(t *testing.T) {
	rules := DefaultRulesFor(KindBT)
	query := Query{Title: "某剧", Year: 2024, Season: 1, MediaType: "tv"}
	base := map[string]string{
		"resolution": "1080p", "source": "WEB-DL",
		"size_bytes": "3221225472", "gb_per_episode": "3.00",
	}

	tests := []struct {
		name      string
		candidate Candidate
		want      string // expected filter reason fragment; "" = eligible
	}{
		{
			name: "explicit season conflict",
			candidate: Candidate{Title: "某剧.S02.1080p.WEB-DL", Year: 2024, Seasons: []int{2},
				MediaType: "tv", Attrs: base},
			want: "season conflict (release only includes S02, expected S01)",
		},
		{
			name: "season range covering the target",
			candidate: Candidate{Title: "某剧.S01-S02.1080p.WEB-DL", Year: 2024, Seasons: []int{1, 2},
				MediaType: "tv", Attrs: base},
		},
		{
			name:      "explicit type conflict",
			candidate: Candidate{Title: "某剧.2024.1080p.WEB-DL", Year: 2024, MediaType: "movie", Attrs: base},
			want:      "type conflict (got movie, expected series)",
		},
		{
			name:      "explicit year conflict",
			candidate: Candidate{Title: "某剧.1999.1080p.WEB-DL", Year: 1999, MediaType: "tv", Attrs: base},
			want:      "year 1999 earlier than target 2024 (premiere year) with tolerance ±1",
		},
		{
			name:      "no season, no type, no year: missing evidence is not a conflict",
			candidate: Candidate{Title: "某剧.1080p.WEB-DL", Attrs: base},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := Pick([]Candidate{tc.candidate}, query, rules)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Pick: %v", err)
				}
				if decision.Index != 0 {
					t.Fatalf("decision = %+v", decision)
				}
				return
			}
			if !errors.Is(err, ErrAllFiltered) {
				t.Fatalf("err = %v, want ErrAllFiltered", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestCMSKeepsItsTitleGate guarantees the new rules are additive: CMS still uses
// require_title (keyword containment) and never the alias gate, so a share of
// the characters is enough there — that behaviour is pinned elsewhere too, this
// is the "nothing changed for CMS" half of the change.
func TestCMSKeepsItsTitleGate(t *testing.T) {
	rules := DefaultRulesFor(KindCMS)
	if rules.Filters.requireAlias() {
		t.Fatal("CMS rules enabled require_alias; that would change every existing CMS match")
	}
	candidate := Candidate{Site: "cms", ID: 1, Title: "纳斯卡：全速狂飙 第二季", Class: "美剧", Actor: "某人"}
	if _, err := Pick([]Candidate{candidate}, Query{Title: "狂飙"}, rules); err != nil {
		t.Fatalf("CMS containment no longer passes its own gate: %v", err)
	}
}

func TestBTSeparatorAlias(t *testing.T) {
	q := Query{Title: "SnowDay", Aliases: []string{"Snow Day"}}
	release := Candidate{Title: "Snow.Day.S01E01", Attrs: map[string]string{
		"resolution": "1080p", "size_bytes": "1073741824", "gb_per_episode": "1",
	}}
	if _, err := Pick([]Candidate{release}, q, DefaultRulesFor(KindBT)); err != nil {
		t.Fatal(err)
	}
}

func TestFilteredHintUsesTrustedNames(t *testing.T) {
	_, err := Pick([]Candidate{{Title: "other"}}, Query{Title: "show"}, DefaultRulesFor(KindBT))
	if !errors.Is(err, ErrAllFiltered) || strings.Contains(err.Error(), "--query") {
		t.Errorf("expected filtered error without search-only identity advice, got %v", err)
	}
}
