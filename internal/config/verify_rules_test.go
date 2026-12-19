package config

// Acceptance tests: the verify: block (write-time L1 switch,
// concurrency, verified_at TTL) and the one remaining content ceiling
// (limits.max_episodes_per_title). The two deleted rules must not be
// loadable or shippable anymore, which the example-file test below pins by shape
// rather than by name.

import (
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestLoadRulesReadsEpisodeCap is the configuration half of the hard ceiling:
// an explicit value is read, and an absent block falls back to the code default
// (60 = ceiling on, not the old 0 = no cap).
func TestLoadRulesReadsEpisodeCap(t *testing.T) {
	path := writeConfig(t, "rules.yaml", `match:
  auto_accept_score: 0.85
routing: []
limits:
  max_episodes_per_title: 60
`)
	rules, err := LoadRules(path)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if got := rules.Limits.MaxEpisodesPerTitle; got != 60 {
		t.Errorf("max_episodes_per_title = %d, want 60", got)
	}

	withoutLimits := writeConfig(t, "rules.yaml", "match:\n  auto_accept_score: 0.85\nrouting: []\n")
	rules, err = LoadRules(withoutLimits)
	if err != nil {
		t.Fatalf("LoadRules (no limits block): %v", err)
	}
	if got := rules.Limits.MaxEpisodesPerTitle; got != DefaultMaxEpisodesPerTitle {
		t.Errorf("absent limits block = %d, want %d (task 044 default)", got, DefaultMaxEpisodesPerTitle)
	}
	if rules.Limits.Explicit.MaxEpisodesPerTitle {
		t.Error("absent limits block marked as explicitly configured")
	}
}

// TestLoadRulesRejectsNegativeEpisodeCap: -1 must not silently become
// "unlimited" through the materializer's `> 0` check.
func TestLoadRulesRejectsNegativeEpisodeCap(t *testing.T) {
	path := writeConfig(t, "rules.yaml", `limits:
  max_episodes_per_title: -1
`)
	_, err := LoadRules(path)
	if err == nil {
		t.Fatal("LoadRules accepted a negative max_episodes_per_title")
	}
	if !strings.Contains(err.Error(), "max_episodes_per_title -1 must be >= 0") {
		t.Errorf("error = %q, want the >= 0 diagnostic", err)
	}
}

// TestLoadRulesVerifyDefaults pins the default: L1 is on by
// default (silence must not mean "write unverified"), concurrency is bounded,
// and the freshness window is 7 days.
func TestLoadRulesVerifyDefaults(t *testing.T) {
	path := writeConfig(t, "rules.yaml", "match:\n  auto_accept_score: 0.85\nrouting: []\n")
	rules, err := LoadRules(path)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if !rules.VerifyBeforeWrite() {
		t.Error("verify.before_write default = false, want true (L1 must be on unless explicitly disabled)")
	}
	if rules.Verify.Concurrency != DefaultVerifyConcurrency {
		t.Errorf("verify.concurrency = %d, want default %d", rules.Verify.Concurrency, DefaultVerifyConcurrency)
	}
	if rules.Verify.TTLDays != DefaultVerifiedTTLDays {
		t.Errorf("verify.ttl_days = %d, want default %d", rules.Verify.TTLDays, DefaultVerifiedTTLDays)
	}
	if DefaultVerifyBeforeWrite != true || DefaultVerifiedTTLDays != 7 || DefaultVerifyConcurrency != 4 {
		t.Errorf("task 045 defaults changed: before_write=%v concurrency=%d ttl=%d",
			DefaultVerifyBeforeWrite, DefaultVerifyConcurrency, DefaultVerifiedTTLDays)
	}
}

// TestLoadRulesVerifyExplicitValues: an explicit false is the only way to turn
// L1 off, and explicit numbers replace the defaults.
func TestLoadRulesVerifyExplicitValues(t *testing.T) {
	path := writeConfig(t, "rules.yaml", `verify:
  before_write: false
  concurrency: 1
  ttl_days: 30
`)
	rules, err := LoadRules(path)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if rules.VerifyBeforeWrite() {
		t.Error("verify.before_write = true, want the explicit false")
	}
	if rules.VerifyConcurrency() != 1 {
		t.Errorf("verify.concurrency = %d, want 1", rules.VerifyConcurrency())
	}
	if rules.VerifiedTTLDays() != 30 {
		t.Errorf("verify.ttl_days = %d, want 30", rules.VerifiedTTLDays())
	}
}

// TestLoadRulesRejectsNegativeVerify: a negative concurrency or TTL cannot mean
// what it says; both are rejected at load time like the episode cap.
func TestLoadRulesRejectsNegativeVerify(t *testing.T) {
	cases := map[string]string{
		"concurrency": "verify:\n  concurrency: -1\n",
		"ttl_days":    "verify:\n  ttl_days: -1\n",
	}
	for field, body := range cases {
		t.Run(field, func(t *testing.T) {
			path := writeConfig(t, "rules.yaml", body)
			_, err := LoadRules(path)
			if err == nil {
				t.Fatalf("LoadRules accepted a negative verify.%s", field)
			}
			if !strings.Contains(err.Error(), "verify."+field+" -1 must be >= 0") {
				t.Errorf("error = %q, want the verify.%s diagnostic", err, field)
			}
		})
	}
}

// TestShippedExamplesCarryRequiredKnobs keeps the templates and the validators in
// sync, and pins the removal: the shipped examples must load and must not carry
// the two deleted rules.
func TestShippedExamplesCarryRequiredKnobs(t *testing.T) {
	// The deleted discover key would now fail the strict-field check inside
	// LoadSources, so loading the example is itself the assertion that it is gone.
	sources, err := LoadSources("../../configs/sources.example.yaml")
	if err != nil {
		t.Fatalf("LoadSources(example): %v", err)
	}
	if len(sources.Discover) == 0 {
		t.Fatal("example sources.yaml has no discover rows")
	}
	// Name-free shape check: every discover row may only use the field names the
	// struct still declares. A leftover key shows up here with its name in the
	// diagnostic, without this file hard-coding the deleted name.
	sourcesText, err := os.ReadFile("../../configs/sources.example.yaml")
	if err != nil {
		t.Fatalf("read sources.example.yaml: %v", err)
	}
	var sourcesDoc struct {
		Discover []map[string]any `yaml:"discover"`
	}
	if err := yaml.Unmarshal(sourcesText, &sourcesDoc); err != nil {
		t.Fatalf("decode sources.example.yaml: %v", err)
	}
	allowed := make(map[string]bool)
	for _, name := range discoverFieldNames() {
		allowed[name] = true
	}
	for i, row := range sourcesDoc.Discover {
		for key := range row {
			if !allowed[key] {
				t.Errorf("sources.example.yaml discover[%d] carries unknown field %q (want one of %v)",
					i, key, discoverFieldNames())
			}
		}
	}

	// The deleted limits key is ignored by the YAML decoder (internal/config has
	// no KnownFields), so pin the shape instead: limits has exactly one knob.
	rulesText, err := os.ReadFile("../../configs/rules.example.yaml")
	if err != nil {
		t.Fatalf("read rules.example.yaml: %v", err)
	}
	var rulesDoc struct {
		Limits map[string]any `yaml:"limits"`
		Verify map[string]any `yaml:"verify"`
	}
	if err := yaml.Unmarshal(rulesText, &rulesDoc); err != nil {
		t.Fatalf("decode rules.example.yaml: %v", err)
	}
	if keys := sortedKeys(rulesDoc.Limits); len(keys) != 1 || keys[0] != "max_episodes_per_title" {
		t.Errorf("rules.example.yaml limits keys = %v, want exactly [max_episodes_per_title]", keys)
	}
	for _, key := range []string{"before_write", "concurrency", "ttl_days"} {
		if _, ok := rulesDoc.Verify[key]; !ok {
			t.Errorf("rules.example.yaml verify block has no %q", key)
		}
	}

	rules, err := LoadRules("../../configs/rules.example.yaml")
	if err != nil {
		t.Fatalf("LoadRules(example): %v", err)
	}
	if rules.Limits.MaxEpisodesPerTitle != 60 {
		t.Errorf("example max_episodes_per_title = %d, want 60", rules.Limits.MaxEpisodesPerTitle)
	}
	if !rules.VerifyBeforeWrite() {
		t.Error("example verify.before_write is false, want the default on")
	}
	if got := rules.VerifiedTTLDays(); got != DefaultVerifiedTTLDays {
		t.Errorf("example verify.ttl_days = %d, want %d", got, DefaultVerifiedTTLDays)
	}
}

// sortedKeys returns a map's keys in a stable order for assertions.
func sortedKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
