package lifecycle

import (
	"context"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// A limited AdvanceAll must share its budget across states. Filling it from
// Discovered downwards made every Matched/Sourced row invisible as soon as a
// discovery round left more Discovered rows behind than the limit — the pipeline
// then never reached Available at all (found by the real `rk auto --discover`
// run on 2026-10-23).
func TestAdvanceAllSharesTheLimitAcrossStates(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	for i := 0; i < 10; i++ {
		env.seedTitle(t, int64(1000+i), registry.StateDiscovered, "待匹配剧")
	}
	env.seedTitle(t, 2000, registry.StateMatched, "已匹配剧")

	engine := env.newEngine(
		WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			return &MatchResult{TMDBID: title.TMDBID}, nil
		})),
		WithSourceFinder(SourceFinderFunc(func(_ context.Context, _ SourceRequest) (*SourceResult, error) {
			alive := true
			return &SourceResult{Sources: []SourceCandidate{{
				Kind: "cms", Locator: "stub|1", Alive: &alive,
			}}}, nil
		})),
	)

	steps, err := engine.AdvanceAll(context.Background(), 3)
	if err != nil {
		t.Fatalf("AdvanceAll: %v", err)
	}

	sawMatched := false
	for _, step := range steps {
		if step.TMDBID == 2000 {
			sawMatched = true
			if step.To != registry.StateSourced {
				t.Errorf("step %+v, want Matched→Sourced for the already-matched title", step)
			}
		}
	}
	if !sawMatched {
		t.Fatalf("the Matched title was starved by the Discovered backlog: steps=%+v", steps)
	}
	if got := env.state(t, 2000); got != registry.StateSourced {
		t.Errorf("state = %s, want Sourced", got)
	}
	// A limit below the number of states takes one title per state, so it can
	// exceed the limit slightly; it must never take the whole backlog.
	if len(steps) > len(planStatesForTest()) {
		t.Errorf("steps = %d, want at most one per state (%d)", len(steps), len(planStatesForTest()))
	}
}

// planStatesForTest mirrors the state order AdvanceAll visits.
func planStatesForTest() []registry.State {
	return []registry.State{
		registry.StateDiscovered,
		registry.StateMatched,
		registry.StateSourced,
		registry.StateMaterialized,
		registry.StateAvailable,
		registry.StateWatching,
		registry.StateStale,
	}
}
