package lifecycle

// The engine's two decision kind literals ("match_ambiguous" / "no_source")
// live in internal/registry; engine.go keeps only aliases, no literals. This
// test pins "the aliases equal the registry constants and every kind the
// registry declares is consumable by `rk queue`", so no second drift point can
// grow again.

import (
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// TestDecisionKindsComeFromRegistry: the engine must not carry its own
// copies of the decision kind strings.
func TestDecisionKindsComeFromRegistry(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"KindMatchAmbiguous", KindMatchAmbiguous, registry.KindMatchAmbiguous},
		{"KindNoMatch", KindNoMatch, registry.KindNoMatch},
		{"KindNoSource", KindNoSource, registry.KindNoSource},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("lifecycle.%s = %q, registry says %q (drifted)", tc.name, tc.got, tc.want)
		}
	}

	// A kind the engine enqueues but `rk queue` does not know would be born
	// unresolvable — that is the incident this indirection prevents.
	declared := make(map[string]bool, len(registry.DecisionKinds))
	for _, kind := range registry.DecisionKinds {
		declared[kind] = true
	}
	for _, kind := range []string{KindMatchAmbiguous, KindNoMatch, KindNoSource} {
		if !declared[kind] {
			t.Errorf("engine enqueues kind %q, which is not in registry.DecisionKinds %v",
				kind, registry.DecisionKinds)
		}
	}
}
