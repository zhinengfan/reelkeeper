package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const defaultRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`

const enabledPruneRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: true
    rules:
      - name: 全部淘汰
        when: { favorited: false }
        action: prune
    applies_to: [artifact_mp4]
`

type testEnv struct {
	dir   string
	st    *store.Store
	aux   *RegistryStore
	rules *rules.Engine
}

func newTestEnv(t *testing.T, ruleBody string) *testEnv {
	t.Helper()
	if strings.TrimSpace(ruleBody) == "" {
		ruleBody = defaultRules
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, rules.RulesFile), []byte(ruleBody), 0o644); err != nil {
		t.Fatalf("write rules.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, rules.CorrectionsFile), []byte("corrections: []\n"), 0o644); err != nil {
		t.Fatalf("write corrections.yaml: %v", err)
	}

	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aux, err := OpenRegistry(dbPath)
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	t.Cleanup(func() { _ = aux.Close() })

	engine, err := rules.Load(dir)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	return &testEnv{dir: dir, st: st, aux: aux, rules: engine}
}

func (env *testEnv) newEngine(opts ...Option) *Engine {
	base := []Option{
		WithUserStates(env.aux),
		WithArtifacts(env.aux),
		WithSourceRows(env.aux),
	}
	return New(env.st, env.rules, append(base, opts...)...)
}

func (env *testEnv) seedTitle(t *testing.T, tmdbID int64, state registry.State, name string) {
	t.Helper()
	now := time.Now().Unix()
	title := &registry.Title{
		TMDBID:         tmdbID,
		MediaType:      "tv",
		NameZH:         stringPtr(name),
		Year:           intPtr(2020),
		State:          state,
		DiscoveredFrom: stringPtr("test"),
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}
	if err := env.st.CreateTitle(context.Background(), title); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

func (env *testEnv) state(t *testing.T, tmdbID int64) registry.State {
	t.Helper()
	title, err := env.st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle(%d): %v", tmdbID, err)
	}
	return title.State
}

func (env *testEnv) events(t *testing.T) []registry.Event {
	t.Helper()
	events, err := env.st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	return events
}

func (env *testEnv) topicCounts(t *testing.T) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	for _, event := range env.events(t) {
		if event.Topic != nil {
			counts[*event.Topic]++
		}
	}
	return counts
}

func (env *testEnv) putUserState(t *testing.T, tmdbID int64, favorited *bool, watched *int, lastSeen *int64) {
	t.Helper()
	err := env.aux.PutUserState(context.Background(), &registry.UserState{
		TMDBID:    tmdbID,
		Favorited: favorited,
		WatchedTo: watched,
		LastSeen:  lastSeen,
	})
	if err != nil {
		t.Fatalf("PutUserState(%d): %v", tmdbID, err)
	}
}

func (env *testEnv) writeArtifact(t *testing.T, tmdbID int64, path, kind string, writtenAt int64) {
	t.Helper()
	err := env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID:    int64Ptr(tmdbID),
		Path:      stringPtr(path),
		Kind:      stringPtr(kind),
		WrittenAt: int64Ptr(writtenAt),
	})
	if err != nil {
		t.Fatalf("WriteArtifact(%s): %v", path, err)
	}
}

func TestAdvanceFromEachState(t *testing.T) {
	ctx := context.Background()

	t.Run("Discovered matches and transitions", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 101, registry.StateDiscovered, "测试剧")
		engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			return &MatchResult{TMDBID: title.TMDBID, Detail: "tmdb search"}, nil
		})))

		step, err := engine.Advance(ctx, 101)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.Action != ActionMatch || step.From != registry.StateDiscovered || step.To != registry.StateMatched {
			t.Fatalf("step = %+v, want match Discovered→Matched", step)
		}
		if got := env.state(t, 101); got != registry.StateMatched {
			t.Fatalf("state = %s, want Matched", got)
		}
	})

	t.Run("Matched finds a source", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 102, registry.StateMatched, "测试剧")
		engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
			if req.Title.TMDBID != 102 {
				t.Fatalf("finder got title %d", req.Title.TMDBID)
			}
			return &SourceResult{Sources: []SourceCandidate{{
				Kind: "cms", Quality: "1080p", Locator: "demoalpha|42", Alive: boolPtr(true), Priority: intPtr(10),
			}}}, nil
		})))

		step, err := engine.Advance(ctx, 102)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.Action != ActionSource || step.To != registry.StateSourced {
			t.Fatalf("step = %+v, want source → Sourced", step)
		}
		if got := env.state(t, 102); got != registry.StateSourced {
			t.Fatalf("state = %s, want Sourced", got)
		}
		sources, err := env.aux.ListSourcesByTitle(ctx, 102)
		if err != nil {
			t.Fatal(err)
		}
		if len(sources) != 1 || sources[0].Kind == nil || *sources[0].Kind != "cms" {
			t.Fatalf("sources = %+v, want one cms row", sources)
		}
	})

	t.Run("Sourced materializes", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 103, registry.StateSourced, "测试剧")
		if _, err := env.st.UpsertSource(ctx, &registry.Source{
			TMDBID: int64Ptr(103), Season: intPtr(1), Episode: intPtr(1),
			Kind: stringPtr("cms"), Locator: stringPtr("demoalpha|42"), Alive: boolPtr(true),
		}); err != nil {
			t.Fatal(err)
		}
		engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
			if len(req.Sources) != 1 {
				t.Fatalf("materializer got %d sources, want 1", len(req.Sources))
			}
			return &MaterializeResult{
				Artifacts: []registry.Artifact{{
					Path: stringPtr("/srv/reelkeeper/media/tv/测试剧/S01E01.strm"),
					Kind: stringPtr("strm"),
				}},
			}, nil
		})))

		step, err := engine.Advance(ctx, 103)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.Action != ActionMaterialize || step.To != registry.StateMaterialized {
			t.Fatalf("step = %+v, want materialize → Materialized", step)
		}
		if got := env.state(t, 103); got != registry.StateMaterialized {
			t.Fatalf("state = %s, want Materialized", got)
		}
		artifacts, err := env.aux.ListArtifactsByTitle(ctx, 103)
		if err != nil {
			t.Fatal(err)
		}
		if len(artifacts) != 1 || artifacts[0].TMDBID == nil || *artifacts[0].TMDBID != 103 {
			t.Fatalf("artifacts = %+v, want one row linked to 103", artifacts)
		}
	})

	t.Run("Materialized advances optimistically", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 104, registry.StateMaterialized, "测试剧")
		engine := env.newEngine()

		step, err := engine.Advance(ctx, 104)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.To != registry.StateAvailable || step.Action != ActionMaterialize {
			t.Fatalf("step = %+v, want optimistic → Available", step)
		}
		if !strings.Contains(step.Detail, "optimistic") {
			t.Fatalf("detail = %q, want an explicit optimistic note", step.Detail)
		}
		if got := env.state(t, 104); got != registry.StateAvailable {
			t.Fatalf("state = %s, want Available", got)
		}
	})

	t.Run("Available with progress starts Watching", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 105, registry.StateAvailable, "测试剧")
		env.putUserState(t, 105, boolPtr(false), intPtr(2), int64Ptr(time.Now().Unix()))
		engine := env.newEngine()

		step, err := engine.Advance(ctx, 105)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.Action != ActionWatch || step.To != registry.StateWatching {
			t.Fatalf("step = %+v, want watch → Watching", step)
		}
		if got := env.state(t, 105); got != registry.StateWatching {
			t.Fatalf("state = %s, want Watching", got)
		}
	})

	t.Run("Watching finishes when all episodes are watched", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 106, registry.StateWatching, "测试剧")
		env.putUserState(t, 106, boolPtr(true), intPtr(8), int64Ptr(time.Now().Unix()))
		engine := env.newEngine(WithEpisodeTotal(func(_ context.Context, title *registry.Title) (int, error) {
			return 8, nil
		}))

		step, err := engine.Advance(ctx, 106)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.Action != ActionWatch || step.To != registry.StateFinished {
			t.Fatalf("step = %+v, want watch → Finished", step)
		}
		if got := env.state(t, 106); got != registry.StateFinished {
			t.Fatalf("state = %s, want Finished", got)
		}
	})

	t.Run("Stale is pruned only when prune is enabled", func(t *testing.T) {
		env := newTestEnv(t, enabledPruneRules)
		env.seedTitle(t, 107, registry.StateStale, "测试剧")
		// prune.enabled alone is not enough. advanceStale now asks
		// the same eligibility predicate as `rk doctor --prune`, so this fixture
		// needs a synced user_state and a real kind=mp4 artifact.
		env.writeArtifact(t, 107, filepath.Join(t.TempDir(), "tv", "测试剧 (2020)", "测试剧 S01E01.mp4"), "mp4", 1)
		env.putUserState(t, 107, boolPtr(false), nil, nil)
		engine := env.newEngine()

		step, err := engine.Advance(ctx, 107)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.Action != ActionPrune || step.To != registry.StatePruned {
			t.Fatalf("step = %+v, want prune → Pruned", step)
		}
		if got := env.state(t, 107); got != registry.StatePruned {
			t.Fatalf("state = %s, want Pruned", got)
		}
	})
}

// Acceptance 3: an illegal edge is never attempted. From Matched the only
// possible next state is Sourced, never Available.
func TestAdvanceNeverJumpsIllegalEdge(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 201, registry.StateMatched, "测试剧")

	engine := env.newEngine(
		WithSourceFinder(SourceFinderFunc(func(_ context.Context, _ SourceRequest) (*SourceResult, error) {
			return &SourceResult{Sources: []SourceCandidate{{
				Kind: "cms", Locator: "x", Alive: boolPtr(true),
			}}}, nil
		})),
		WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
			return &MaterializeResult{Artifacts: []registry.Artifact{{
				Path: stringPtr("/srv/reelkeeper/media/tv/测试剧/S01E01.strm"),
				Kind: stringPtr("strm"),
			}}}, nil
		})),
	)

	if registry.ValidTransition(registry.StateMatched, registry.StateAvailable) {
		t.Fatal("registry.ValidTransition says Matched→Available is legal; the test premise is wrong")
	}

	if _, err := engine.Advance(ctx, 201); err != nil {
		t.Fatalf("Advance to Sourced: %v", err)
	}
	if got := env.state(t, 201); got != registry.StateSourced {
		t.Fatalf("state after one Advance = %s, want Sourced (never Available)", got)
	}

	if _, err := engine.Advance(ctx, 201); err != nil {
		t.Fatalf("Advance to Materialized: %v", err)
	}
	if got := env.state(t, 201); got != registry.StateMaterialized {
		t.Fatalf("state after two advances = %s, want Materialized", got)
	}

	// The illegal edge stays illegal even when the transition helper is called
	// directly. It must report blocked without touching state or events.
	title, err := env.st.GetTitle(ctx, 201)
	if err != nil {
		t.Fatal(err)
	}
	before := env.topicCounts(t)
	step := engine.transition(ctx, title, registry.StatePruned, ActionPrune, "forced illegal")
	if step.Action != ActionBlocked || !errors.Is(step.Err, store.ErrInvalidTransition) {
		t.Fatalf("forced illegal transition = %+v, want blocked ErrInvalidTransition", step)
	}
	if got := env.state(t, 201); got != registry.StateMaterialized {
		t.Fatalf("state after illegal attempt = %s, want Materialized", got)
	}
	after := env.topicCounts(t)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("illegal transition wrote events: before=%v after=%v", before, after)
	}
}

// Acceptance 4: a matcher that queues leaves the title in Discovered, records
// a decision, and is not an error.
func TestAdvanceMatchQueuedStaysDiscovered(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 301, registry.StateDiscovered, "找不到的剧")

	engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, _ *registry.Title) (*MatchResult, error) {
		return &MatchResult{Queued: true, Kind: KindNoMatch, Detail: "0 tmdb results"}, nil
	})))

	step, err := engine.Advance(ctx, 301)
	if err != nil {
		t.Fatalf("queued match must not return an error, got %v", err)
	}
	if step.Err != nil {
		t.Fatalf("queued match Step.Err = %v, want nil", step.Err)
	}
	if step.Action != ActionMatch || step.To != registry.StateDiscovered {
		t.Fatalf("step = %+v, want match staying in Discovered", step)
	}
	if got := env.state(t, 301); got != registry.StateDiscovered {
		t.Fatalf("state = %s, want Discovered", got)
	}

	decisions, err := env.st.PullDecisions(ctx, KindNoMatch, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 1 {
		t.Fatalf("decisions = %d, want exactly 1 no_match row", len(decisions))
	}
	if events := env.topicCounts(t); len(events) != 0 {
		t.Fatalf("queued match wrote events: %v", events)
	}
}

// Acceptance 5: three dead sources leave the title in Matched and produce a
// no_source decision.
func TestAdvanceNoSourceStaysMatched(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 401, registry.StateMatched, "无源剧")

	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, _ SourceRequest) (*SourceResult, error) {
		return &SourceResult{
			Detail: "cms/pan/bt all dead",
			Sources: []SourceCandidate{
				{Kind: "cms", Locator: "cms-1", Alive: boolPtr(false)},
				{Kind: "pan", Locator: "pan-1", Alive: boolPtr(false)},
				{Kind: "bt", Locator: "bt-1", Alive: boolPtr(false)},
			},
		}, nil
	})))

	step, err := engine.Advance(ctx, 401)
	if step == nil {
		t.Fatal("Advance returned a nil step")
	}
	if step.Action != ActionBlocked || !errors.Is(step.Err, ErrNoSource) {
		t.Fatalf("step = %+v, want blocked ErrNoSource", step)
	}
	if err == nil {
		t.Fatal("Advance error = nil, want the blocked error too")
	}
	if got := env.state(t, 401); got != registry.StateMatched {
		t.Fatalf("state = %s, want Matched", got)
	}

	decisions, err := env.st.PullDecisions(ctx, KindNoSource, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 1 {
		t.Fatalf("decisions = %d, want exactly 1 no_source row", len(decisions))
	}
	if events := env.topicCounts(t); len(events) != 0 {
		t.Fatalf("no-source path wrote transition events: %v", events)
	}

	sources, err := env.aux.ListSourcesByTitle(ctx, 401)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sourceKind(sources[0]) != "cms" {
		t.Fatalf("sources = %+v, want only the CMS probe", sources)
	}
	for _, source := range sources {
		if source.Alive == nil || *source.Alive {
			t.Fatalf("source %+v is not recorded dead", source)
		}
	}
}

// Acceptance 6: Materialized → Available happens with no confirmation call.
func TestMaterializedToAvailableIsOptimistic(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 501, registry.StateMaterialized, "测试剧")

	// No matcher, finder, materializer, user state, or rules callback is
	// installed: the step must still succeed without waiting for anything.
	engine := New(env.st, nil)
	start := time.Now()
	step, err := engine.Advance(ctx, 501)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("optimistic advance took %s; it must not wait for confirmation", elapsed)
	}
	if step.To != registry.StateAvailable {
		t.Fatalf("step = %+v, want To=Available", step)
	}
	if got := env.state(t, 501); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available", got)
	}
	if count := env.topicCounts(t)["title.available"]; count != 1 {
		t.Fatalf("title.available events = %d, want 1", count)
	}
}

// Acceptance 7: one bad title never stops AdvanceAll.
func TestAdvanceAllIsolatesFailures(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 601, registry.StateDiscovered, "好剧 A")
	env.seedTitle(t, 602, registry.StateDiscovered, "坏剧 B")
	env.seedTitle(t, 603, registry.StateDiscovered, "好剧 C")

	errBroken := errors.New("simulated matcher failure for 602")
	engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
		if title.TMDBID == 602 {
			return nil, errBroken
		}
		return &MatchResult{TMDBID: title.TMDBID}, nil
	})))

	steps, err := engine.AdvanceAll(ctx, 0)
	if err != nil {
		t.Fatalf("AdvanceAll returned an aggregate error: %v", err)
	}
	if len(steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(steps))
	}
	if got := env.state(t, 601); got != registry.StateMatched {
		t.Fatalf("title 601 = %s, want Matched", got)
	}
	if got := env.state(t, 602); got != registry.StateDiscovered {
		t.Fatalf("title 602 = %s, want Discovered", got)
	}
	if got := env.state(t, 603); got != registry.StateMatched {
		t.Fatalf("title 603 = %s, want Matched (a failure before it must not stop the loop)", got)
	}

	var broken *Step
	for i := range steps {
		if steps[i].TMDBID == 602 {
			broken = &steps[i]
		}
	}
	if broken == nil || broken.Action != ActionBlocked || !errors.Is(broken.Err, errBroken) {
		t.Fatalf("broken step = %+v, want blocked wrapping %v", broken, errBroken)
	}
}

// Acceptance 8: every transition performed by the engine produced an event,
// and exactly one event per transition (no duplicate from a second write path).
func TestEveryTransitionWritesEvent(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 701, registry.StateDiscovered, "测试剧")

	engine := env.newEngine(
		WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			return &MatchResult{TMDBID: title.TMDBID}, nil
		})),
		WithSourceFinder(SourceFinderFunc(func(_ context.Context, _ SourceRequest) (*SourceResult, error) {
			return &SourceResult{Sources: []SourceCandidate{{
				Kind: "cms", Locator: "x", Alive: boolPtr(true),
			}}}, nil
		})),
		WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
			return &MaterializeResult{Artifacts: []registry.Artifact{{
				Path: stringPtr("/srv/reelkeeper/media/tv/测试剧/S01E01.strm"),
				Kind: stringPtr("strm"),
			}}}, nil
		})),
	)

	for i := 0; i < 4; i++ {
		if _, err := engine.Advance(ctx, 701); err != nil {
			t.Fatalf("Advance #%d: %v", i+1, err)
		}
	}
	if got := env.state(t, 701); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available after four steps", got)
	}

	var topics []string
	for _, event := range env.events(t) {
		if event.Topic != nil && strings.HasPrefix(*event.Topic, "title.") {
			topics = append(topics, *event.Topic)
		}
	}
	want := []string{"title.matched", "title.sourced", "title.materialized", "title.available"}
	if len(topics) != len(want) {
		t.Fatalf("transition events = %v, want exactly %v", topics, want)
	}
	for i := range want {
		if topics[i] != want[i] {
			t.Fatalf("transition event[%d] = %q, want %q (all: %v)", i, topics[i], want[i], topics)
		}
	}
}

// A production matcher (internal/match) performs Discovered → Matched itself.
// The engine must detect that instead of attempting a second, illegal edge.
func TestAdvanceDiscoveredToleratesMatcherThatAlreadyTransitions(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 751, registry.StateDiscovered, "测试剧")

	engine := env.newEngine(WithMatcher(MatcherFunc(func(ctx context.Context, title *registry.Title) (*MatchResult, error) {
		if err := env.st.TransitionTitle(ctx, title.TMDBID, registry.StateMatched); err != nil {
			return nil, err
		}
		return &MatchResult{TMDBID: title.TMDBID, Detail: "internal/match linkTitle"}, nil
	})))

	step, err := engine.Advance(ctx, 751)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionMatch || step.To != registry.StateMatched {
		t.Fatalf("step = %+v, want match → Matched", step)
	}
	if got := env.state(t, 751); got != registry.StateMatched {
		t.Fatalf("state = %s, want Matched", got)
	}
	if count := env.topicCounts(t)["title.matched"]; count != 1 {
		t.Fatalf("title.matched events = %d, want exactly 1 (no duplicate transition)", count)
	}
}

// A Sourced title whose rows are all dead must not be handed to the
// materializer. That state can only appear after a re-probe marked them dead.
func TestAdvanceSourcedRejectsDeadSources(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 752, registry.StateSourced, "测试剧")
	if _, err := env.st.UpsertSource(ctx, &registry.Source{
		TMDBID: int64Ptr(752), Season: intPtr(1), Episode: intPtr(1),
		Kind: stringPtr("cms"), Locator: stringPtr("dead"), Alive: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}

	called := false
	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
		called = true
		return &MaterializeResult{Done: true}, nil
	})))

	step, err := engine.Advance(ctx, 752)
	if step == nil || step.Action != ActionBlocked || !errors.Is(step.Err, ErrNoSource) {
		t.Fatalf("step = %+v, want blocked ErrNoSource", step)
	}
	if err == nil {
		t.Fatal("Advance error = nil, want the blocked error too")
	}
	if called {
		t.Fatal("materializer was called with only dead sources")
	}
	if got := env.state(t, 752); got != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", got)
	}
}

// A missing dependency must produce a blocked step, not a panic.
func TestAdvanceMissingDependenciesBlock(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 801, registry.StateDiscovered, "测试剧 1")
	env.seedTitle(t, 802, registry.StateMatched, "测试剧 2")
	env.seedTitle(t, 803, registry.StateSourced, "测试剧 3")
	env.seedCMSEpisode(t, 803, intPtr(1), intPtr(1))

	engine := env.newEngine()
	cases := []struct {
		id       int64
		sentinel error
	}{
		{801, ErrNoMatcher},
		{802, ErrNoSourceFinder},
		{803, ErrNoMaterializer},
	}
	for _, testCase := range cases {
		step, err := engine.Advance(ctx, testCase.id)
		if step == nil || step.Action != ActionBlocked || !errors.Is(step.Err, testCase.sentinel) {
			t.Fatalf("title %d step = %+v, want blocked %v", testCase.id, step, testCase.sentinel)
		}
		if err == nil {
			t.Fatalf("title %d returned a nil error with a blocked step", testCase.id)
		}
	}
	if counts := env.topicCounts(t); len(counts) != 0 {
		t.Fatalf("blocked steps wrote events: %v", counts)
	}
}

// TestSourceRequestCarriesMatchedYear: the year the match step resolved must be
// handed to the source finder, not just left in the title row. Losing it here is
// what let a CMS lookup fall back to "first same-name hit".
func TestSourceRequestCarriesMatchedYear(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	// seedTitle stores Year=2020; the finder must see exactly that.
	env.seedTitle(t, 120, registry.StateMatched, "黑暗荣耀")

	var gotYear, gotTitleYear int
	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		gotYear = req.Year
		if req.Title != nil && req.Title.Year != nil {
			gotTitleYear = *req.Title.Year
		}
		return &SourceResult{Sources: []SourceCandidate{{
			Kind: "cms", Locator: "demoalpha|7747", Alive: boolPtr(true),
		}}}, nil
	})))

	step, err := engine.Advance(context.Background(), 120)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.To != registry.StateSourced {
		t.Fatalf("step = %+v, want → Sourced", step)
	}
	if gotYear != 2020 {
		t.Errorf("SourceRequest.Year = %d, want 2020 (the matched year)", gotYear)
	}
	if gotTitleYear != gotYear {
		t.Errorf("SourceRequest.Year = %d and Title.Year = %d disagree", gotYear, gotTitleYear)
	}
}

// The temporary-row detail must describe what internal/match actually does. The
// matcher rekeys the negative row in place (match.RekeyTitle), so the old
// "temporary row … has no rekey support" wording had been false since 7a12cf2 and
// made the log look like a known limitation that no longer exists.
func TestAdvanceMatchDetailDoesNotClaimMissingRekey(t *testing.T) {
	cases := []struct {
		name          string
		canonicalFrom registry.State
		wantAction    string
		wantState     registry.State
	}{
		{"canonical still Discovered", registry.StateDiscovered, ActionMatch, registry.StateMatched},
		{"canonical already moved on", registry.StateAvailable, ActionNoop, registry.StateAvailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newTestEnv(t, defaultRules)
			env.seedTitle(t, -501, registry.StateDiscovered, "临时行")
			env.seedTitle(t, 501, tc.canonicalFrom, "已解析的剧")

			engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, _ *registry.Title) (*MatchResult, error) {
				return &MatchResult{TMDBID: 501, Detail: "scored 0.93"}, nil
			})))

			step, err := engine.Advance(ctx, -501)
			if err != nil {
				t.Fatalf("Advance: %v", err)
			}
			if step == nil {
				t.Fatal("Advance returned a nil step")
			}
			if step.Action != tc.wantAction {
				t.Fatalf("action = %q, want %q (detail: %s)", step.Action, tc.wantAction, step.Detail)
			}
			if !strings.Contains(step.Detail, "rekeyed") {
				t.Errorf("detail = %q, want it to say the temporary row was rekeyed", step.Detail)
			}
			if strings.Contains(step.Detail, "no rekey support") {
				t.Errorf("detail = %q still claims there is no rekey support", step.Detail)
			}
			if got := env.state(t, 501); got != tc.wantState {
				t.Errorf("canonical state = %s, want %s", got, tc.wantState)
			}
		})
	}
}
