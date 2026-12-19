package lifecycle

// `rk auto` (AdvanceAll → advanceStale) and `rk doctor --prune`
// (PruneStaleWith) must reach the same verdict on the same Stale title. Before
// the fix, advanceStale only checked lifecycle.prune.enabled, so a favorite (a
// keep rule matched) and a strm artifact were pushed to Pruned — a terminal
// state — while doctor kept both, contradicting the prune policy.
//
// All fixtures live in t.TempDir(); nothing here touches the NAS.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// stalePruneFixture is the fixture data shape: a favorite mp4 (keep rule), an
// unfavorited strm (only mp4 participates) and an unfavorited mp4
// that is the only legitimate Pruned candidate.
type stalePruneFixture struct {
	favoriteID int64
	strmID     int64
	mp4ID      int64
}

func seedStalePruneFixture(t *testing.T, env *testEnv) stalePruneFixture {
	t.Helper()
	mediaRoot := t.TempDir()
	fixture := stalePruneFixture{favoriteID: 8101, strmID: 8102, mp4ID: 8103}

	env.seedTitle(t, fixture.favoriteID, registry.StateStale, "收藏剧")
	env.writeArtifact(t, fixture.favoriteID,
		filepath.Join(mediaRoot, "tv", "收藏剧 (2020)", "收藏剧 S01E01.mp4"), "mp4", 1)
	env.putUserState(t, fixture.favoriteID, boolPtr(true), nil, nil) // keep rule matches

	env.seedTitle(t, fixture.strmID, registry.StateStale, "串流剧")
	env.writeArtifact(t, fixture.strmID,
		filepath.Join(mediaRoot, "tv", "串流剧 (2021)", "串流剧 S01E01.strm"), "strm", 1)
	env.putUserState(t, fixture.strmID, boolPtr(false), nil, nil)

	env.seedTitle(t, fixture.mp4ID, registry.StateStale, "可淘汰剧")
	env.writeArtifact(t, fixture.mp4ID,
		filepath.Join(mediaRoot, "tv", "可淘汰剧 (2022)", "可淘汰剧 S01E01.mp4"), "mp4", 1)
	env.putUserState(t, fixture.mp4ID, boolPtr(false), nil, nil)
	return fixture
}

// TestProgressAdvanceStaleObeysPruneRules: through the rk auto path, a favorite
// and a strm Stale title stay Stale, while an eligible mp4 is still marked Pruned.
func TestProgressAdvanceStaleObeysPruneRules(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, enabledPruneRules)
	fixture := seedStalePruneFixture(t, env)

	steps, err := env.newEngine().AdvanceAll(ctx, 0)
	if err != nil {
		t.Fatalf("AdvanceAll: %v", err)
	}
	byID := make(map[int64]Step, len(steps))
	for _, step := range steps {
		byID[step.TMDBID] = step
	}

	for _, id := range []int64{fixture.favoriteID, fixture.strmID} {
		step, ok := byID[id]
		if !ok {
			t.Fatalf("AdvanceAll did not visit title %d", id)
		}
		if step.Action != ActionNoop || step.To != registry.StateStale {
			t.Fatalf("title %d step = %+v, want noop staying Stale", id, step)
		}
		if !strings.Contains(step.Detail, "Stale→Pruned skipped") {
			t.Fatalf("title %d detail = %q, want an explicit skip reason", id, step.Detail)
		}
		if got := env.state(t, id); got != registry.StateStale {
			t.Fatalf("title %d state = %s, want Stale", id, got)
		}
	}

	if got := byID[fixture.favoriteID].Detail; !strings.Contains(got, "keep rule") {
		t.Fatalf("favorite skip reason = %q, want the keep-rule explanation", got)
	}
	if got := byID[fixture.strmID].Detail; !strings.Contains(got, "no mp4 artifact") || !strings.Contains(got, "strm") {
		t.Fatalf("strm skip reason = %q, want the MP4 eligibility explanation", got)
	}

	step := byID[fixture.mp4ID]
	if step.Action != ActionPrune || step.To != registry.StatePruned {
		t.Fatalf("unfavorited mp4 step = %+v, want prune → Pruned", step)
	}
	if got := env.state(t, fixture.mp4ID); got != registry.StatePruned {
		t.Fatalf("unfavorited mp4 state = %s, want Pruned", got)
	}
}

// TestAdvanceStaleAgreesWithDoctorPrune pins item 8: the two entry points use one
// predicate, so their verdicts cannot diverge again. Same fixture, two engines.
func TestAdvanceStaleAgreesWithDoctorPrune(t *testing.T) {
	ctx := context.Background()

	autoEnv := newTestEnv(t, enabledPruneRules)
	autoFixture := seedStalePruneFixture(t, autoEnv)
	if _, err := autoEnv.newEngine().AdvanceAll(ctx, 0); err != nil {
		t.Fatalf("AdvanceAll: %v", err)
	}

	doctorEnv := newTestEnv(t, enabledPruneRules)
	doctorFixture := seedStalePruneFixture(t, doctorEnv)
	report, err := doctorEnv.newEngine().PruneStale(ctx)
	if err != nil {
		t.Fatalf("PruneStale: %v", err)
	}
	if !report.Enabled || len(report.Marked) != 1 || report.Marked[0].TMDBID != doctorFixture.mp4ID {
		t.Fatalf("PruneStale marked = %+v, want only the unfavorited mp4 (%d)", report.Marked, doctorFixture.mp4ID)
	}

	ids := []struct {
		name         string
		auto, doctor int64
	}{
		{"favorite", autoFixture.favoriteID, doctorFixture.favoriteID},
		{"strm", autoFixture.strmID, doctorFixture.strmID},
		{"mp4", autoFixture.mp4ID, doctorFixture.mp4ID},
	}
	for _, id := range ids {
		autoState := autoEnv.state(t, id.auto)
		doctorState := doctorEnv.state(t, id.doctor)
		if autoState != doctorState {
			t.Fatalf("%s: rk auto left %s, doctor --prune left %s; the two paths must agree",
				id.name, autoState, doctorState)
		}
	}
}

// TestAdvanceStaleStillNoopWhenPruneDisabled keeps the shipped configuration
// inert: with lifecycle.prune.enabled=false nothing may move to Pruned, and the
// detail still explains that this is by design.
func TestAdvanceStaleStillNoopWhenPruneDisabled(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 8201, registry.StateStale, "默认关闭剧")
	env.writeArtifact(t, 8201, filepath.Join(t.TempDir(), "tv", "x", "x S01E01.mp4"), "mp4", 1)
	env.putUserState(t, 8201, boolPtr(false), nil, nil)

	step, err := env.newEngine().Advance(ctx, 8201)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionNoop || step.To != registry.StateStale {
		t.Fatalf("step = %+v, want noop staying Stale", step)
	}
	if !strings.Contains(step.Detail, "unreachable by design") {
		t.Fatalf("detail = %q, want the disabled-by-design explanation", step.Detail)
	}
}
