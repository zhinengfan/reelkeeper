package rules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func ptr[T any](v T) *T { return &v }

func writeRuleFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

const baseRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`

func loadTestEngine(t *testing.T, rulesBody, correctionsBody string) *Engine {
	t.Helper()
	dir := t.TempDir()
	writeRuleFile(t, dir, RulesFile, rulesBody)
	writeRuleFile(t, dir, CorrectionsFile, correctionsBody)
	engine, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return engine
}

// TestRouteFirstMatchWins (ordering half).
func TestRouteFirstMatchWins(t *testing.T) {
	engine := loadTestEngine(t, `routing:
  - when: { origin: KR }
    prefer: [cms]
    min_quality: 1080p
  - when: { origin: KR }
    prefer: [pan]
    min_quality: 2160p
`, "corrections: []\n")

	kr := "KR"
	title := &registry.Title{Origin: &kr}
	decision := engine.RouteFor(title, false, RouteAuto)
	if len(decision.Prefer) != 1 || decision.Prefer[0] != "cms" {
		t.Fatalf("prefer = %v, want [cms] from the first rule", decision.Prefer)
	}
	if decision.MinQuality != "1080p" {
		t.Errorf("min_quality = %q, want 1080p", decision.MinQuality)
	}
	if decision.Action != "stream" {
		t.Errorf("action = %q, want stream default", decision.Action)
	}
}

// TestRouteUnknownWhenIsIgnored (unknown-field half).
func TestRouteUnknownWhenIsIgnored(t *testing.T) {
	engine := loadTestEngine(t, `routing:
  - when: { originn: KR }
    prefer: [cms]
  - when: { origin: KR }
    prefer: [pan]
`, "corrections: []\n")

	kr := "KR"
	decision := engine.RouteFor(&registry.Title{Origin: &kr}, false, RouteAuto)
	if len(decision.Prefer) != 1 || decision.Prefer[0] != "pan" {
		t.Fatalf("prefer = %v, want [pan]: the typo rule must be skipped, not match-all", decision.Prefer)
	}
	warnings := engine.Warnings()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "originn") {
		t.Fatalf("warnings = %v, want one mentioning originn", warnings)
	}
}

func TestRouteTagsAndFavorited(t *testing.T) {
	engine := loadTestEngine(t, `routing:
  - when: { tags: [4K] }
    prefer: [pan, bt]
    min_quality: 2160p
  - when: { favorited: true }
    prefer: [pan]
    action: download
    target_quality: 2160p
`, "corrections: []\n")

	fourK := &registry.Title{Genres: ptr(`["4K","剧情"]`)}
	decision := engine.RouteFor(fourK, false, RouteAuto)
	if decision.MinQuality != "2160p" || decision.Prefer[0] != "pan" {
		t.Errorf("tags route = %+v", decision)
	}

	favorited := engine.RouteFor(&registry.Title{}, true, RouteAuto)
	if favorited.Action != "download" || favorited.TargetQuality != "2160p" {
		t.Errorf("favorited route = %+v", favorited)
	}
}

// TestShouldPruneDisabled. The shipped default must never
// delete anything, even when a matching prune rule exists.
func TestShouldPruneDisabled(t *testing.T) {
	engine := loadTestEngine(t, `lifecycle:
  prune:
    enabled: false
    rules:
      - name: 从未点开
        when: { watched_episodes: 0, older_than_days: 1 }
        action: prune
    applies_to: [artifact_mp4]
`, "corrections: []\n")

	old := time.Now().Add(-100 * 24 * time.Hour).Unix()
	artifact := &registry.Artifact{Kind: ptr("mp4"), WrittenAt: &old, TMDBID: ptr(int64(1))}
	if engine.ShouldPrune(artifact, nil) {
		t.Fatal("ShouldPrune = true with enabled: false, want false")
	}
}

func TestShouldPruneEnabledAndKeepRules(t *testing.T) {
	engine := loadTestEngine(t, `lifecycle:
  prune:
    enabled: true
    rules:
      - name: 收藏永不删
        when: { favorited: true }
        action: keep
      - name: 从未点开
        when: { watched_episodes: 0, older_than_days: 90 }
        action: prune
    applies_to: [artifact_mp4]
`, "corrections: []\n")

	old := time.Now().Add(-100 * 24 * time.Hour).Unix()
	artifact := &registry.Artifact{Kind: ptr("mp4"), WrittenAt: &old, TMDBID: ptr(int64(1))}
	if !engine.ShouldPrune(artifact, nil) {
		t.Fatal("ShouldPrune = false for a matching prune rule")
	}
	if engine.ShouldPrune(artifact, &registry.UserState{Favorited: ptr(true)}) {
		t.Fatal("favorited artifact was pruned; keep rule must win")
	}
	// strm is never eligible, even with a matching rule.
	strm := &registry.Artifact{Kind: ptr("strm"), WrittenAt: &old}
	if engine.ShouldPrune(strm, nil) {
		t.Fatal("strm artifact was pruned; only artifact_mp4 is eligible")
	}
}

func TestShouldPruneStateLookup(t *testing.T) {
	engine := loadTestEngine(t, `lifecycle:
  prune:
    enabled: true
    rules:
      - name: 弃剧
        when: { state: Dropped, older_than_days: 60 }
        action: prune
    applies_to: [artifact_mp4]
`, "corrections: []\n")

	old := time.Now().Add(-100 * 24 * time.Hour).Unix()
	artifact := &registry.Artifact{Kind: ptr("mp4"), WrittenAt: &old, TMDBID: ptr(int64(42))}
	if engine.ShouldPrune(artifact, nil) {
		t.Fatal("state condition matched without a state lookup")
	}
	engine.SetStateLookup(func(tmdbID int64) (registry.State, bool) {
		return registry.StateDropped, tmdbID == 42
	})
	if !engine.ShouldPrune(artifact, nil) {
		t.Fatal("state condition did not match Dropped")
	}
}

func TestLookupCorrectionYear(t *testing.T) {
	engine := loadTestEngine(t, baseRules, `corrections:
  - pattern: "^信号$"
    year: 2016
    tmdb_id: 65432
    added_by: ai
    added_at: "2026-10-23"
`)
	if _, ok := engine.LookupCorrection("信号", 2016); !ok {
		t.Fatal("2016 did not match")
	}
	if _, ok := engine.LookupCorrection(" 信号 ", 2016); ok {
		t.Fatal("raw-title matching must not normalize whitespace")
	}
	if _, ok := engine.LookupCorrection("信号", 2015); ok {
		t.Fatal("year mismatch matched")
	}
	if _, ok := engine.LookupCorrection("信号", 0); !ok {
		t.Fatal("unknown caller year should still match the rule")
	}
}

func TestLoadMissingCorrectionsIsWarning(t *testing.T) {
	dir := t.TempDir()
	writeRuleFile(t, dir, RulesFile, baseRules)
	engine, err := Load(dir)
	if err != nil {
		t.Fatalf("Load with missing corrections.yaml: %v", err)
	}
	if len(engine.Corrections()) != 0 {
		t.Errorf("corrections = %v, want empty", engine.Corrections())
	}
	if len(engine.Warnings()) == 0 {
		t.Error("missing corrections.yaml produced no warning")
	}
}

func TestReloadPicksUpNewCorrection(t *testing.T) {
	dir := t.TempDir()
	writeRuleFile(t, dir, RulesFile, baseRules)
	writeRuleFile(t, dir, CorrectionsFile, "corrections: []\n")
	engine, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := engine.LookupCorrection("信号", 0); ok {
		t.Fatal("empty correction set matched")
	}
	writeRuleFile(t, dir, CorrectionsFile, `corrections:
  - pattern: "^信号$"
    tmdb_id: 65432
`)
	if err := engine.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if hit, ok := engine.LookupCorrection("信号", 0); !ok || hit.TMDBID != 65432 {
		t.Fatalf("reloaded correction not found: %+v ok=%v", hit, ok)
	}
}

// TestValidateCatchesBadCorrections: three bad samples
// (uncompilable regex, duplicate pattern, tmdb_id 0).
func TestValidateCatchesBadCorrections(t *testing.T) {
	dir := t.TempDir()
	writeRuleFile(t, dir, RulesFile, baseRules)
	writeRuleFile(t, dir, CorrectionsFile, `corrections:
  - pattern: "[unclosed"
    tmdb_id: 1
  - pattern: "^重复$"
    tmdb_id: 2
  - pattern: "^重复$"
    tmdb_id: 3
  - pattern: "^零$"
    tmdb_id: 0
`)
	issues := ValidateDir(dir)
	if !HasErrors(issues) {
		t.Fatal("ValidateDir reported no errors")
	}
	var text strings.Builder
	for _, issue := range issues {
		text.WriteString(issue.String())
		text.WriteString("\n")
	}
	all := text.String()
	for _, want := range []string{"does not compile", "duplicate pattern", "tmdb_id must be > 0"} {
		if !strings.Contains(all, want) {
			t.Errorf("issues missing %q:\n%s", want, all)
		}
	}
}

func TestValidateUnknownWhenIsWarningOnly(t *testing.T) {
	dir := t.TempDir()
	writeRuleFile(t, dir, RulesFile, `routing:
  - when: { originn: KR }
    prefer: [cms]
`)
	writeRuleFile(t, dir, CorrectionsFile, "corrections: []\n")
	issues := ValidateDir(dir)
	if HasErrors(issues) {
		t.Fatalf("unknown when should be a warning, got errors: %v", issues)
	}
	if len(issues) == 0 || issues[0].Severity != SeverityWarning {
		t.Fatalf("issues = %v, want one warning", issues)
	}
}

// TestAppendCorrectionFileKeepsHumanReadableYAML is 's file
// half: the rule is appended, still parses, keeps Chinese unescaped and uses a
// two-space sequence indent.
func TestAppendCorrectionFileKeepsHumanReadableYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), CorrectionsFile)
	initial := "# 手写注释\ncorrections:\n  - pattern: \"^旧$\"\n    tmdb_id: 111\n    added_by: human\n    added_at: \"2026-10-22\"\n"
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	correction := Correction{
		Pattern: "^信号$", Year: 2016, TMDBID: 65432, MediaType: MediaTypeTV,
		Note: "韩剧 tvN，不是日剧", AddedBy: AddedByAI, AddedAt: "2026-10-23",
	}
	if err := AppendCorrectionFile(path, correction); err != nil {
		t.Fatalf("AppendCorrectionFile: %v", err)
	}
	// Appending the same rule again must be a no-op, not a duplicate.
	if err := AppendCorrectionFile(path, correction); err != nil {
		t.Fatalf("idempotent append: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	body := string(raw)
	for _, want := range []string{
		"# 手写注释",
		"  - pattern: ^信号$",
		"    year: 2016",
		"    tmdb_id: 65432",
		"    added_by: ai",
		"    added_at: \"2026-10-23\"",
		"韩剧 tvN，不是日剧",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("appended YAML missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `\u`) {
		t.Errorf("Chinese was escaped:\n%s", body)
	}

	doc, err := LoadCorrectionsFile(path)
	if err != nil {
		t.Fatalf("LoadCorrectionsFile: %v", err)
	}
	if len(doc.Corrections) != 2 {
		t.Fatalf("corrections = %d, want 2\n%s", len(doc.Corrections), body)
	}
	if doc.Corrections[1].AddedBy != AddedByAI || doc.Corrections[1].AddedAt != "2026-10-23" {
		t.Errorf("appended metadata = %+v", doc.Corrections[1])
	}
}

func TestEffectiveMatchConfig(t *testing.T) {
	defaults := loadTestEngine(t, "match: {}\n", "corrections: []\n")
	if got := defaults.AutoAcceptScore(); got != DefaultAutoAcceptScore {
		t.Errorf("default auto accept = %v, want %v", got, DefaultAutoAcceptScore)
	}
	if got := defaults.Weights(); got != DefaultWeights() {
		t.Errorf("default weights = %+v, want %+v", got, DefaultWeights())
	}

	custom := loadTestEngine(t, `match:
  auto_accept_score: 0.5
  weights:
    name_exact: 2
    year_exact: 1
    origin_exact: 0.5
    keyword_hit: 0.25
`, "corrections: []\n")
	if got := custom.AutoAcceptScore(); got != 0.5 {
		t.Errorf("auto accept = %v, want 0.5", got)
	}
	want := MatchWeights{NameExact: 2, YearExact: 1, OriginExact: 0.5, KeywordHit: 0.25}
	if got := custom.Weights(); got != want {
		t.Errorf("weights = %+v, want %+v", got, want)
	}
}

func TestExplicitZeroRules(t *testing.T) {
	engine := loadTestEngine(t, "match: {auto_accept_score: 0}\ndownload: {rollback_retention_days: 0}\n", "corrections: []\n")
	if got := engine.AutoAcceptScore(); got != 0 {
		t.Errorf("auto_accept_score = %v, want 0", got)
	}
	if got := engine.DownloadConfig().RollbackRetentionDays; got != 0 {
		t.Errorf("rollback_retention_days = %d, want 0", got)
	}
}

func TestCorrectionMediaTypeConflict(t *testing.T) {
	engine := loadTestEngine(t, baseRules, "corrections: [{pattern: Old, tmdb_id: 123}]\n")
	c := Correction{Pattern: "Old", TMDBID: 123, MediaType: MediaTypeTV}
	if err := engine.AppendCorrection(c); err != nil {
		t.Fatalf("retry legacy TV rule: %v", err)
	}
	c.MediaType = MediaTypeMovie
	if err := engine.AppendCorrection(c); err == nil {
		t.Fatal("reported success for movie/123 despite existing tv/123")
	}
}

func TestAppendCorrectionYAMLStyles(t *testing.T) {
	for name, raw := range map[string]string{
		"flow":       "corrections: [{pattern: Old, tmdb_id: 123}] # operator note\n",
		"indentless": "corrections:\n- pattern: Old # operator note\n  tmdb_id: 123\n",
		"indented":   "corrections:\n    - pattern: Old # operator note\n      tmdb_id: 123\n",
	} {
		t.Run(name, func(t *testing.T) {
			engine := loadTestEngine(t, baseRules, raw)
			if err := engine.AppendCorrection(Correction{Pattern: "New", TMDBID: 456}); err != nil {
				t.Fatal(err)
			}
			if got := engine.Corrections(); len(got) != 2 || got[0].Pattern != "Old" || got[1].Pattern != "New" {
				t.Fatalf("corrections after append = %+v", got)
			}
			body, err := os.ReadFile(filepath.Join(engine.Dir(), CorrectionsFile))
			if err != nil || !strings.Contains(string(body), "# operator note") {
				t.Fatalf("missing operator note after append: %s (%v)", body, err)
			}
		})
	}
}

func TestDuplicateConditionKeys(t *testing.T) {
	for name, body := range map[string]string{
		"routing": "routing: [{when: {origin: US, origin: KR}, prefer: [cms]}]\n",
		"prune":   "lifecycle: {prune: {rules: [{name: seen, when: {watched_episodes: 1, watched_episodes: 2}, action: keep}]}}\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeRuleFile(t, dir, RulesFile, body)
			writeRuleFile(t, dir, CorrectionsFile, "corrections: []\n")
			if _, err := Load(dir); err == nil {
				t.Error("loaded ambiguous condition")
			}
			if !HasErrors(ValidateDir(dir)) {
				t.Error("validated ambiguous condition")
			}
		})
	}
}

func TestPruneActionWhitespace(t *testing.T) {
	engine := loadTestEngine(t, "lifecycle: {prune: {enabled: true, rules: [{name: cleanup, action: ' prune '}]}}\n", "corrections: []\n")
	if !engine.ShouldPrune(&registry.Artifact{Kind: ptr("mp4")}, nil) {
		t.Fatal("validated prune action did not match")
	}
}
