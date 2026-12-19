package config

// Acceptance tests: limits.* has code defaults, so a
// deployment whose rules.yaml never copied the limits: block still gets the
// safety net, while an explicit 0 keeps meaning "unlimited".

import (
	"strings"
	"testing"
)

// TestLoadRulesDefaultsMaxEpisodesPerTitle covers the four cases:
// absent block, empty block, explicit 0, and explicit 60. The Explicit flag is
// asserted too because it is what the startup log turns into the default-value
// marker vs the "(rules.yaml)" marker.
func TestLoadRulesDefaultsMaxEpisodesPerTitle(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantCap      int
		wantExplicit bool
	}{
		{
			name:         "empty rules.yaml (no limits block)",
			body:         "",
			wantCap:      DefaultMaxEpisodesPerTitle,
			wantExplicit: false,
		},
		{
			name:         "limits: {} counts as absent",
			body:         "limits: {}\n",
			wantCap:      DefaultMaxEpisodesPerTitle,
			wantExplicit: false,
		},
		{
			name:         "explicit 0 stays unlimited",
			body:         "limits:\n  max_episodes_per_title: 0\n",
			wantCap:      0,
			wantExplicit: true,
		},
		{
			name:         "explicit 60 equals the default value",
			body:         "limits:\n  max_episodes_per_title: 60\n",
			wantCap:      60,
			wantExplicit: true,
		},
		{
			name:         "null value is absent, not an intentional 0",
			body:         "limits:\n  max_episodes_per_title:\n",
			wantCap:      DefaultMaxEpisodesPerTitle,
			wantExplicit: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, "rules.yaml", tc.body)
			rules, err := LoadRules(path)
			if err != nil {
				t.Fatalf("LoadRules: %v", err)
			}
			if got := rules.Limits.MaxEpisodesPerTitle; got != tc.wantCap {
				t.Errorf("max_episodes_per_title = %d, want %d", got, tc.wantCap)
			}
			if got := rules.Limits.Explicit.MaxEpisodesPerTitle; got != tc.wantExplicit {
				t.Errorf("explicit marker = %v, want %v (log source depends on it)", got, tc.wantExplicit)
			}
		})
	}
}

// TestLoadRulesRejectsNegativeLimits: the defaults must
// not weaken the existing "a negative number cannot mean what it says" check.
func TestLoadRulesRejectsNegativeLimits(t *testing.T) {
	path := writeConfig(t, "rules.yaml", "limits:\n  max_episodes_per_title: -1\n")
	_, err := LoadRules(path)
	if err == nil {
		t.Fatal("LoadRules accepted a negative max_episodes_per_title")
	}
	if !strings.Contains(err.Error(), "max_episodes_per_title -1 must be >= 0") {
		t.Errorf("error = %q, want the >= 0 diagnostic", err)
	}
}
