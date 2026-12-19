package main

// Acceptance tests: the startup log must say whether
// the effective episode cap came from rules.yaml or from the built-in default,
// and an explicit 0 must still be reported as "unlimited".

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// captureEpisodeLimitLog loads a rules.yaml body through config.LoadRules — the
// exact path rk auto/rk serve takes — and returns the lines logEpisodeLimits
// would print plus the loaded document.
func captureEpisodeLimitLog(t *testing.T, body string) (string, *config.Rules) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write rules.yaml: %v", err)
	}
	limits, err := config.LoadRules(path)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	var lines []string
	logEpisodeLimits(func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}, limits.Limits)
	return strings.Join(lines, "\n"), limits
}

// TestEpisodeLimitLogMarksDefaultSource: a rules.yaml without limits: still
// gets cap 60, and the log says the value is the code default.
func TestEpisodeLimitLogMarksDefaultSource(t *testing.T) {
	logged, limits := captureEpisodeLimitLog(t, "match:\n  auto_accept_score: 0.85\nrouting: []\n")
	if got := limits.Limits.MaxEpisodesPerTitle; got != config.DefaultMaxEpisodesPerTitle {
		t.Fatalf("max_episodes_per_title = %d, want default %d",
			got, config.DefaultMaxEpisodesPerTitle)
	}
	want := fmt.Sprintf("limits.max_episodes_per_title=%d(default)",
		config.DefaultMaxEpisodesPerTitle)
	if !strings.Contains(logged, want) {
		t.Errorf("log = %q, want it to contain %q", logged, want)
	}
	if strings.Contains(logged, "(rules.yaml)") {
		t.Errorf("log = %q, must not claim rules.yaml as the source", logged)
	}
}

// TestEpisodeLimitLogMarksRulesFileSource: an explicit 60 is the same cap but a
// different provenance, and the log has to show that.
func TestEpisodeLimitLogMarksRulesFileSource(t *testing.T) {
	logged, limits := captureEpisodeLimitLog(t,
		"limits:\n  max_episodes_per_title: 60\n")
	if got := limits.Limits.MaxEpisodesPerTitle; got != 60 {
		t.Fatalf("max_episodes_per_title = %d, want 60", got)
	}
	if want := "limits.max_episodes_per_title=60(rules.yaml)"; !strings.Contains(logged, want) {
		t.Errorf("log = %q, want it to contain %q", logged, want)
	}
}

// TestEpisodeLimitLogSaysExplicitZeroIsUnlimited: the opt-out has to be loud,
// otherwise "no cap" looks like a missing configuration.
func TestEpisodeLimitLogSaysExplicitZeroIsUnlimited(t *testing.T) {
	logged, limits := captureEpisodeLimitLog(t, "limits:\n  max_episodes_per_title: 0\n")
	if got := limits.Limits.MaxEpisodesPerTitle; got != 0 {
		t.Fatalf("max_episodes_per_title = %d, want 0 (unlimited)", got)
	}
	for _, want := range []string{
		"limits.max_episodes_per_title=0",
		"limits.max_episodes_per_title=0(rules.yaml)",
		"unlimited",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("log = %q, want it to contain %q", logged, want)
		}
	}
}
