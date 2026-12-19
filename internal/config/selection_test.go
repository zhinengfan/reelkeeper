package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// TestLoadSelectionExample: the shipped example parses and its
// numbers are the engine's built-in defaults, so "no file" and "this file" agree.
func TestLoadSelectionExample(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "selection.cms.example.yaml")
	rules, err := LoadSelection(path)
	if err != nil {
		t.Fatalf("LoadSelection(%s): %v", path, err)
	}
	defaults := selector.DefaultRules()
	if rules.MinScore != defaults.MinScore || rules.Filters.YearTolerance != defaults.Filters.YearTolerance {
		t.Errorf("example = min_score %d / tolerance %d, want %d / %d",
			rules.MinScore, rules.Filters.YearTolerance, defaults.MinScore, defaults.Filters.YearTolerance)
	}
	if !rules.RequireUnique {
		t.Error("example must ship require_unique: true")
	}
	if rules.Scoring.TitleContains >= rules.MinScore {
		t.Errorf("example title_contains %d must stay below min_score %d", rules.Scoring.TitleContains, rules.MinScore)
	}
	if len(rules.Filters.TypeBlacklist) == 0 {
		t.Error("example must ship a non-empty type_blacklist")
	}
}

// TestLoadSelectionPartialOverride proves a partial file only changes what it
// names: decoding starts from the defaults, not from a zero struct.
func TestLoadSelectionPartialOverride(t *testing.T) {
	path := writeConfig(t, "selection.cms.yaml", `min_score: 80
scoring:
  title_contains: 5
filters:
  type_blacklist: []
`)
	rules, err := LoadSelection(path)
	if err != nil {
		t.Fatalf("LoadSelection: %v", err)
	}
	if rules.MinScore != 80 {
		t.Errorf("min_score = %d, want 80", rules.MinScore)
	}
	if rules.Scoring.TitleContains != 5 {
		t.Errorf("title_contains = %d, want 5", rules.Scoring.TitleContains)
	}
	// Untouched keys keep their defaults.
	if rules.Scoring.TitleExact != 100 || rules.Scoring.TypeMatch != 30 {
		t.Errorf("scoring = %+v, want the other weights from the defaults", rules.Scoring)
	}
	if rules.Filters.YearTolerance != 1 {
		t.Errorf("year_tolerance = %d, want the default 1", rules.Filters.YearTolerance)
	}
	if !rules.RequireUnique {
		t.Error("require_unique defaulted to false; it must default to true")
	}
	// An explicit empty list clears the default blacklist.
	if len(rules.Filters.TypeBlacklist) != 0 {
		t.Errorf("type_blacklist = %v, want explicitly empty", rules.Filters.TypeBlacklist)
	}
}

func TestLoadSelectionRequireUniqueFalse(t *testing.T) {
	path := writeConfig(t, "selection.cms.yaml", "require_unique: false\n")
	rules, err := LoadSelection(path)
	if err != nil {
		t.Fatalf("LoadSelection: %v", err)
	}
	if rules.RequireUnique {
		t.Error("require_unique: false was ignored")
	}
}

// TestLoadSelectionMissingFallsBackToDefaults is §5.4: no selection.cms.yaml is
// a valid deployment, and it must behave exactly like the built-in defaults.
func TestLoadSelectionMissingFallsBackToDefaults(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadSelection(filepath.Join(dir, SelectionFile)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadSelection(missing) error = %v, want ErrNotFound", err)
	}
	rules, err := LoadSelectionOrDefault(dir)
	if err != nil {
		t.Fatalf("LoadSelectionOrDefault: %v", err)
	}
	defaults := selector.DefaultRules()
	if rules.MinScore != defaults.MinScore || rules.Scoring.TitleExact != defaults.Scoring.TitleExact {
		t.Errorf("fallback rules = %+v, want the built-in defaults", rules)
	}
}

// TestLoadSelectionRejectsBadRules keeps a typo loud: a negative weight or a
// category on both lists must not silently change how films are picked.
func TestLoadSelectionRejectsBadRules(t *testing.T) {
	cases := map[string]string{
		"negative weight": "scoring:\n  title_exact: -1\n",
		"negative gate":   "min_score: -5\n",
		"negative year":   "filters:\n  year_tolerance: -1\n",
		"whitelist/blacklist overlap": "type_whitelist: [\"韩剧\"]\n" +
			"filters:\n  type_blacklist: [\"韩剧\"]\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, "selection.cms.yaml", body)
			if _, err := LoadSelection(path); err == nil {
				t.Fatalf("LoadSelection accepted invalid rules:\n%s", body)
			}
		})
	}
}

// TestLoadSelectionExpandsEnv keeps the ${VAR} behavior shared with the other
// four documents (site_bonus keys are operator-controlled strings).
func TestLoadSelectionExpandsEnv(t *testing.T) {
	t.Setenv("RK_BONUS_SITE", "demoalpha")
	path := writeConfig(t, "selection.cms.yaml", `scoring:
  site_bonus:
    ${RK_BONUS_SITE}: 7
`)
	rules, err := LoadSelection(path)
	if err != nil {
		t.Fatalf("LoadSelection: %v", err)
	}
	if rules.Scoring.SiteBonus["demoalpha"] != 7 {
		t.Errorf("site_bonus = %v, want the expanded demoalpha: 7", rules.Scoring.SiteBonus)
	}
}

// TestSelectionFileLivesInTheDataDir pins the name `rk auto` / `rk episode
// fetch` look for (they only ever build this path).
func TestSelectionFileLivesInTheDataDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, SelectionFile), []byte("min_score: 70\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	rules, err := LoadSelectionOrDefault(dir)
	if err != nil {
		t.Fatalf("LoadSelectionOrDefault: %v", err)
	}
	if rules.MinScore != 70 {
		t.Errorf("min_score = %d, want 70 (read from %s)", rules.MinScore, SelectionFile)
	}
}

// TestSelectionExamplesMatchDefaults is the test promised in
// internal/select/rules.go: the three example files (configs/selection.{cms,bt,pan}.example.yaml)
// must describe the same rules as the code's built-in defaults — copying an example to
// selection.<kind>.yaml and having no such file at all must select identical results.
//
// It walks the same production load path (LoadSelectionFor): decoding starts from that
// kind's defaults, then layers on the keys the file writes; "keys the file does not write"
// = defaults, exactly the semantics the runtime sees.
// The comparison is full per-field (rulesDiff): thresholds, weights, bounds, rule counts,
// note wording — any drift anywhere is caught, not a spot-check of a few fields.
func TestSelectionExamplesMatchDefaults(t *testing.T) {
	for _, kind := range []string{selector.KindCMS, selector.KindBT, selector.KindPan} {
		t.Run(kind, func(t *testing.T) {
			path := selectionExamplePath(kind)
			loaded, err := LoadSelectionFor(path, kind)
			if err != nil {
				t.Fatalf("LoadSelectionFor(%s): %v", path, err)
			}
			// Kind is yaml:"-": a file cannot write it; only the loader sets it per kind.
			if loaded.Kind != kind {
				t.Errorf("loaded kind = %q, want %q", loaded.Kind, kind)
			}
			want := selector.DefaultRulesFor(kind)
			if diffs := rulesDiff(loaded, want); len(diffs) > 0 {
				t.Errorf("%s 与 %s 的内置默认值不一致：\n  %s", path, kind, strings.Join(diffs, "\n  "))
			}
		})
	}
}

// TestSelectionExamplesDoNotDependOnLoaderFallback is the other half of the test
// above: the example files must write the rules out themselves, not rely on loader fallbacks.
//
// The loader starts from defaults, so a number deleted from a file (say min_score) is
// invisible to the test above — the file still loads, behavior still equals the defaults,
// but the number is simply gone from the example the operator reads (the point of the
// example files is "every weight is visible without reading Go").
// This test decodes the file into a zero-value struct: whatever the file writes is what it
// declares, then compares against the defaults; any key whose default is non-zero and is
// missing = failure (keys whose default is already zero matter written or not, so they are
// out of scope).
func TestSelectionExamplesDoNotDependOnLoaderFallback(t *testing.T) {
	for _, kind := range []string{selector.KindCMS, selector.KindBT, selector.KindPan} {
		t.Run(kind, func(t *testing.T) {
			path := selectionExamplePath(kind)
			var declared selector.Rules
			if err := loadYAML(path, &declared); err != nil {
				t.Fatalf("load %s: %v", path, err)
			}
			want := selector.DefaultRulesFor(kind)
			// Kind is not compared: yaml:"-", the file has no such key.
			if diffs := rulesDiff(&declared, want); len(diffs) > 0 {
				t.Errorf("%s 没有写全 %s 的默认规则（缺一个键 = 靠加载器兜底 = 示例不再自解释）：\n  %s",
					path, kind, strings.Join(diffs, "\n  "))
			}
		})
	}
}

// selectionExamplePath is the example file path for a kind. The file name carries the
// kind, so "which file goes with which kind" is pinned together: renaming the file = test
// failure (it cannot silently rot).
func selectionExamplePath(kind string) string {
	return filepath.Join("..", "..", "configs", "selection."+kind+".example.yaml")
}

// rulesDiff compares two rule sets field by field and returns every difference (empty slice = identical).
//
// The comparison rules are fixed so the test is deterministic:
//
//   - Numbers compared one by one: thresholds (min_score), weights, bounds (gte/lte/max), score.
//   - Lists compared in order (the example files have a fixed order); nil and the empty list
//     are equivalent — both mean "no entry here", code writing nil and YAML writing [] are the same.
//   - Maps compared by content (key set + each key's value), ignoring iteration order.
//   - *bool compares the effective value: nil = true (the engine's Filters.requireTitle() /
//     seasonStrict() defaults, see internal/select/rules.go); non-nil takes the pointed value.
//   - AttrRule compares only the declared fields; the compiled regexes inside AttrRule
//     (re / notRe) are Validate's cache, not part of the rule itself.
//
// reflect.DeepEqual cannot be used here: [] in the example files decodes to an empty slice
// while the code defaults are nil slices, and AttrRule's compiled regexes are non-empty only
// on the loader-validated side.
//
// Kind is not compared here: it is yaml:"-", unwritable in a file, set by the loader per kind.
func rulesDiff(got, want *selector.Rules) []string {
	var diffs []string
	add := func(path string, gotValue, wantValue any) {
		diffs = append(diffs, fmt.Sprintf("%s: got %v, want %v", path, gotValue, wantValue))
	}
	if got.Filters.YearTolerance != want.Filters.YearTolerance {
		add("filters.year_tolerance", got.Filters.YearTolerance, want.Filters.YearTolerance)
	}
	if !stringListEqual(got.Filters.AreaWhitelist, want.Filters.AreaWhitelist) {
		add("filters.area_whitelist", got.Filters.AreaWhitelist, want.Filters.AreaWhitelist)
	}
	if !stringListEqual(got.Filters.TypeBlacklist, want.Filters.TypeBlacklist) {
		add("filters.type_blacklist", got.Filters.TypeBlacklist, want.Filters.TypeBlacklist)
	}
	if boolEffective(got.Filters.RequireTitle) != boolEffective(want.Filters.RequireTitle) {
		add("filters.require_title", boolEffective(got.Filters.RequireTitle), boolEffective(want.Filters.RequireTitle))
	}
	if boolEffective(got.Filters.SeasonStrict) != boolEffective(want.Filters.SeasonStrict) {
		add("filters.season_strict", boolEffective(got.Filters.SeasonStrict), boolEffective(want.Filters.SeasonStrict))
	}
	if boolEffective(got.Filters.AreaConflict) != boolEffective(want.Filters.AreaConflict) {
		add("filters.area_conflict", boolEffective(got.Filters.AreaConflict), boolEffective(want.Filters.AreaConflict))
	}
	// require_alias treats nil as false (not true), so boolEffective cannot be used.
	if boolSet(got.Filters.RequireAlias) != boolSet(want.Filters.RequireAlias) {
		add("filters.require_alias", boolSet(got.Filters.RequireAlias), boolSet(want.Filters.RequireAlias))
	}
	diffs = append(diffs, attrRulesDiff("filters.attrs", got.Filters.Attrs, want.Filters.Attrs)...)
	if got.Scoring.TitleExact != want.Scoring.TitleExact {
		add("scoring.title_exact", got.Scoring.TitleExact, want.Scoring.TitleExact)
	}
	if got.Scoring.TitlePrefix != want.Scoring.TitlePrefix {
		add("scoring.title_prefix", got.Scoring.TitlePrefix, want.Scoring.TitlePrefix)
	}
	if got.Scoring.TitleContains != want.Scoring.TitleContains {
		add("scoring.title_contains", got.Scoring.TitleContains, want.Scoring.TitleContains)
	}
	if got.Scoring.TypeMatch != want.Scoring.TypeMatch {
		add("scoring.type_match", got.Scoring.TypeMatch, want.Scoring.TypeMatch)
	}
	if got.Scoring.AreaMatch != want.Scoring.AreaMatch {
		add("scoring.area_match", got.Scoring.AreaMatch, want.Scoring.AreaMatch)
	}
	if got.Scoring.HasActor != want.Scoring.HasActor {
		add("scoring.has_actor", got.Scoring.HasActor, want.Scoring.HasActor)
	}
	if got.Scoring.RemarksComplete != want.Scoring.RemarksComplete {
		add("scoring.remarks_complete", got.Scoring.RemarksComplete, want.Scoring.RemarksComplete)
	}
	if !intMapEqual(got.Scoring.SiteBonus, want.Scoring.SiteBonus) {
		add("scoring.site_bonus", got.Scoring.SiteBonus, want.Scoring.SiteBonus)
	}
	diffs = append(diffs, attrRulesDiff("scoring.attrs", got.Scoring.Attrs, want.Scoring.Attrs)...)
	if !stringListEqual(got.TypeWhitelist, want.TypeWhitelist) {
		add("type_whitelist", got.TypeWhitelist, want.TypeWhitelist)
	}
	if got.MinScore != want.MinScore {
		add("min_score", got.MinScore, want.MinScore)
	}
	if got.RequireUnique != want.RequireUnique {
		add("require_unique", got.RequireUnique, want.RequireUnique)
	}
	return diffs
}

// attrRulesDiff compares two attrs rule lists: rule count plus every declared field of each rule.
func attrRulesDiff(path string, got, want []selector.AttrRule) []string {
	var diffs []string
	if len(got) != len(want) {
		diffs = append(diffs, fmt.Sprintf("%s: got %d rules, want %d", path, len(got), len(want)))
	}
	common := len(got)
	if len(want) < common {
		common = len(want)
	}
	for i := 0; i < common; i++ {
		gotRule, wantRule := got[i], want[i]
		where := fmt.Sprintf("%s[%d]", path, i)
		if gotRule.Field != wantRule.Field {
			diffs = append(diffs, fmt.Sprintf("%s.field: got %q, want %q", where, gotRule.Field, wantRule.Field))
		}
		if gotRule.Match != wantRule.Match {
			diffs = append(diffs, fmt.Sprintf("%s.match: got %q, want %q", where, gotRule.Match, wantRule.Match))
		}
		if gotRule.NotMatch != wantRule.NotMatch {
			diffs = append(diffs, fmt.Sprintf("%s.not_match: got %q, want %q", where, gotRule.NotMatch, wantRule.NotMatch))
		}
		if !stringListEqual(gotRule.In, wantRule.In) {
			diffs = append(diffs, fmt.Sprintf("%s.in: got %v, want %v", where, gotRule.In, wantRule.In))
		}
		if !stringListEqual(gotRule.NotIn, wantRule.NotIn) {
			diffs = append(diffs, fmt.Sprintf("%s.not_in: got %v, want %v", where, gotRule.NotIn, wantRule.NotIn))
		}
		if !floatEqual(gotRule.Gte, wantRule.Gte) {
			diffs = append(diffs, fmt.Sprintf("%s.gte: got %s, want %s", where, floatText(gotRule.Gte), floatText(wantRule.Gte)))
		}
		if !floatEqual(gotRule.Lte, wantRule.Lte) {
			diffs = append(diffs, fmt.Sprintf("%s.lte: got %s, want %s", where, floatText(gotRule.Lte), floatText(wantRule.Lte)))
		}
		if !floatEqual(gotRule.Max, wantRule.Max) {
			diffs = append(diffs, fmt.Sprintf("%s.max: got %s, want %s", where, floatText(gotRule.Max), floatText(wantRule.Max)))
		}
		if gotRule.Score != wantRule.Score {
			diffs = append(diffs, fmt.Sprintf("%s.score: got %d, want %d", where, gotRule.Score, wantRule.Score))
		}
		if gotRule.Note != wantRule.Note {
			diffs = append(diffs, fmt.Sprintf("%s.note: got %q, want %q", where, gotRule.Note, wantRule.Note))
		}
		if gotRule.Reason != wantRule.Reason {
			diffs = append(diffs, fmt.Sprintf("%s.reason: got %q, want %q", where, gotRule.Reason, wantRule.Reason))
		}
	}
	return diffs
}

// stringListEqual compares two string lists: in order; nil and the empty list are equivalent.
func stringListEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// boolEffective takes the effective value of a *bool: nil = true, matching the engine's
// Filters.requireTitle() / seasonStrict() defaults.
func boolEffective(value *bool) bool {
	return value == nil || *value
}

// boolSet compares written booleans: nil = false (require_alias's default).
func boolSet(value *bool) bool {
	return value != nil && *value
}

// floatEqual compares two numeric bounds: nil = the bound is not written.
func floatEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// floatText prints a numeric bound (nil = unset).
func floatText(value *float64) string {
	if value == nil {
		return "unset"
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}

// intMapEqual compares two maps by content (site_bonus): key set plus each key's value.
func intMapEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		other, ok := b[key]
		if !ok || other != value {
			return false
		}
	}
	return true
}
