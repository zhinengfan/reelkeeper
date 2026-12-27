package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// at the pipeline level: 20 Discovered rows with
// AdvanceLimit=50 are all visited across rounds, even though every match fails.
// The same engine is reused, which is exactly the `rk serve` timer path.
func TestRunOnceVisitsTheWholeBacklogAcrossRounds(t *testing.T) {
	env := newRunnerEnv(t)
	for i := 1; i <= 20; i++ {
		env.seed(t, int64(9000+i), registry.StateDiscovered, "抖动剧")
	}
	ruleEngine, err := rules.Load(env.dir)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}

	visited := make(map[int64]int)
	engine := lifecycle.New(env.st, ruleEngine,
		lifecycle.WithUserStates(env.aux),
		lifecycle.WithArtifacts(env.aux),
		lifecycle.WithSourceRows(env.aux),
		lifecycle.WithMatcher(lifecycle.MatcherFunc(func(_ context.Context, title *registry.Title) (*lifecycle.MatchResult, error) {
			visited[title.TMDBID]++
			return nil, errors.New("tmdb /search/tv: request failed: EOF")
		})),
	)
	runner := New(Config{Store: env.st, Engine: engine})

	for round := 0; round < 3; round++ {
		report, runErr := runner.RunOnce(context.Background(), Options{MatchLimit: 20, AdvanceLimit: 50})
		if runErr != nil {
			t.Fatalf("RunOnce round %d: %v", round, runErr)
		}
		if report.Skipped != 0 {
			t.Errorf("round %d skipped = %d, want 0 (each pass only saw new failures)", round, report.Skipped)
		}
		if report.Failed != 8 {
			t.Errorf("round %d failed = %d, want 8 real failures", round, report.Failed)
		}
		if report.Visited != 8 {
			t.Errorf("round %d visited = %d, want 8", round, report.Visited)
		}
		if report.Deferred != 12 {
			t.Errorf("round %d deferred = %d, want 12 still waiting for the cursor", round, report.Deferred)
		}
		if round == 0 {
			if report.Advance == nil || report.Advance.PerState != 7 || report.Advance.Visited != 8 {
				t.Errorf("round 0 advance stats = %+v, want per_state=7 visited=8", report.Advance)
			}
		}
	}

	for id := int64(9001); id <= 9020; id++ {
		if visited[id] == 0 {
			t.Errorf("title %d was never matched after 3 rounds (visited=%v)", id, visited)
		}
	}
	if len(visited) != 20 {
		t.Errorf("visited %d distinct titles, want 20", len(visited))
	}
}

// a cached skip is reported by Skipped, never by Failed or
// Errors. A real TMDB error in the same round still counts exactly once.
func TestRunOnceCountsCachedSkipsSeparatelyFromRealFailures(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 9101, registry.StateDiscovered, "真失败")
	env.seed(t, 9102, registry.StateDiscovered, "缓存跳过")
	env.seed(t, 9103, registry.StateDiscovered, "正常剧")

	ruleEngine, err := rules.Load(env.dir)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	alive := true
	engine := lifecycle.New(env.st, ruleEngine,
		lifecycle.WithUserStates(env.aux),
		lifecycle.WithArtifacts(env.aux),
		lifecycle.WithSourceRows(env.aux),
		lifecycle.WithMatcher(lifecycle.MatcherFunc(func(_ context.Context, title *registry.Title) (*lifecycle.MatchResult, error) {
			switch title.TMDBID {
			case 9101:
				return nil, errors.New("tmdb /search/tv: request failed: EOF")
			case 9102:
				return nil, fmt.Errorf("title %d: cached transient failure: %w", title.TMDBID, lifecycle.ErrMatchSkipped)
			default:
				return &lifecycle.MatchResult{TMDBID: title.TMDBID}, nil
			}
		})),
		lifecycle.WithSourceFinder(lifecycle.SourceFinderFunc(func(_ context.Context, _ lifecycle.SourceRequest) (*lifecycle.SourceResult, error) {
			return &lifecycle.SourceResult{Sources: []lifecycle.SourceCandidate{{
				Kind: "cms", Locator: "stub|1", Alive: &alive,
			}}}, nil
		})),
		lifecycle.WithMaterializer(lifecycle.MaterializerFunc(func(_ context.Context, _ lifecycle.MaterializeRequest) (*lifecycle.MaterializeResult, error) {
			return &lifecycle.MaterializeResult{Done: true}, nil
		})),
	)
	runner := New(Config{Store: env.st, Engine: engine})

	report, err := runner.RunOnce(context.Background(), Options{AdvanceLimit: 0})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Failed != 1 {
		t.Errorf("failed = %d, want 1 (only the real TMDB error)\nsteps=%v", report.Failed, report.Steps)
	}
	if report.Skipped != 1 {
		t.Errorf("skipped = %d, want 1 (the cached-skip title)", report.Skipped)
	}
	if len(report.ErrorMessages) != 1 || !strings.Contains(report.ErrorMessages[0], "EOF") {
		t.Errorf("errors = %v, want exactly the real EOF failure", report.ErrorMessages)
	}
	for _, message := range report.ErrorMessages {
		if strings.Contains(message, "skipped") {
			t.Errorf("a cached skip leaked into Errors: %q", message)
		}
	}
	if got := env.state(t, 9102); got != registry.StateDiscovered {
		t.Errorf("skipped title state = %s, want Discovered (skip never advances)", got)
	}
	if got := env.state(t, 9103); got != registry.StateAvailable {
		t.Errorf("healthy title state = %s, want Available", got)
	}
}

// TestRunOnceCountsReasonsPerTitle: a round
// whose titles are blocked for different reasons must be able to say which
// reason hit which title, once per title, in both the report and the
// automation.run payload. "Why did nothing move" is the question this answers.
func TestRunOnceCountsReasonsPerTitle(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 9101, registry.StateSourced, "只有网盘")
	env.seed(t, 9102, registry.StateSourced, "没有源行")
	env.seed(t, 9103, registry.StateMatched, "无候选")
	env.seed(t, 9104, registry.StateDiscovered, "匹配炸了")

	ruleEngine, err := rules.Load(env.dir)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	engine := lifecycle.New(env.st, ruleEngine,
		lifecycle.WithUserStates(env.aux),
		lifecycle.WithArtifacts(env.aux),
		lifecycle.WithSourceRows(env.aux),
		lifecycle.WithMatcher(lifecycle.MatcherFunc(func(_ context.Context, _ *registry.Title) (*lifecycle.MatchResult, error) {
			return nil, errors.New("tmdb: request failed: EOF")
		})),
		lifecycle.WithSourceFinder(lifecycle.SourceFinderFunc(func(_ context.Context, _ lifecycle.SourceRequest) (*lifecycle.SourceResult, error) {
			return &lifecycle.SourceResult{}, nil
		})),
		lifecycle.WithMaterializer(lifecycle.MaterializerFunc(func(_ context.Context, _ lifecycle.MaterializeRequest) (*lifecycle.MaterializeResult, error) {
			t.Fatal("no source should have reached the materializer")
			return nil, nil
		})),
	)
	runner := New(Config{Store: env.st, Engine: engine})

	report, runErr := runner.RunOnce(context.Background(), Options{AdvanceLimit: 50})
	if runErr != nil {
		t.Fatalf("RunOnce: %v", runErr)
	}
	if report.Reasons[lifecycle.ReasonFailed] != 1 {
		t.Errorf("failed reasons = %d, want 1 (the matcher error)", report.Reasons[lifecycle.ReasonFailed])
	}
	if report.Reasons[lifecycle.ReasonNoCandidate] != 3 {
		// 9103 (Matched, finder returned nothing) plus 9101/9102 (Sourced without
		// any alive source row).
		t.Errorf("no_candidate reasons = %d, want 3: %+v", report.Reasons[lifecycle.ReasonNoCandidate], report.Reasons)
	}
	if report.Failed != 4 {
		t.Errorf("failed = %d, want 4 blocked titles", report.Failed)
	}
	if len(report.Steps) == 0 {
		t.Fatal("no steps recorded")
	}

	// The reason table is part of the round's event, not only of the CLI output.
	rows, listErr := env.st.EventsSince(context.Background(), 0, 0)
	if listErr != nil {
		t.Fatalf("EventsSince: %v", listErr)
	}
	var payload string
	for _, row := range rows {
		if row.Topic != nil && *row.Topic == "automation.run" && row.Payload != nil {
			payload = *row.Payload
		}
	}
	if !strings.Contains(payload, `"reasons"`) || !strings.Contains(payload, `"failed"`) {
		t.Fatalf("automation.run payload does not carry the reason table: %s", payload)
	}
}

func TestRunOnceUnlimitedAdvanceStats(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 9201, registry.StateMaterialized, "已物化")
	report, err := New(Config{Store: env.st, Engine: fullEngine(t, env)}).RunOnce(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Available != 1 || report.Advance == nil {
		t.Fatalf("expected one available title and advance stats: %+v", report)
	}
	if report.Advance.Limit != 0 {
		t.Errorf("unlimited advance.limit = %d, want 0", report.Advance.Limit)
	}
}

func TestRunOnceHonorsMatchLimit(t *testing.T) {
	for _, tt := range []struct {
		name          string
		options       Options
		wantAvailable int
		wantPasses    int
	}{
		{"unlimited advance", Options{MatchLimit: 2}, 5, 1},
		{"bounded advance", Options{MatchLimit: 2, AdvanceLimit: 50}, 5, 1},
		{"remaining match in second pass", Options{MatchLimit: 3, AdvanceLimit: 14}, 3, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := newRunnerEnv(t)
			for id := int64(9301); id <= 9305; id++ {
				env.seed(t, id, registry.StateDiscovered, "待匹配")
				env.seed(t, id+10, registry.StateMaterialized, "已物化")
			}
			ctx := context.Background()
			report, err := New(Config{Store: env.st, Engine: fullEngine(t, env)}).RunOnce(ctx, tt.options)
			if err != nil {
				t.Fatal(err)
			}
			titles, err := env.st.ListTitlesByState(ctx, registry.StateDiscovered, 0)
			if err != nil {
				t.Fatal(err)
			}
			if report.Matched != tt.options.MatchLimit || len(titles) != 5-tt.options.MatchLimit {
				t.Errorf("matched=%d still_discovered=%d, want %d/%d", report.Matched, len(titles), tt.options.MatchLimit, 5-tt.options.MatchLimit)
			}
			if report.Available != tt.wantAvailable || report.Passes != tt.wantPasses {
				t.Errorf("available=%d passes=%d, want %d/%d", report.Available, report.Passes, tt.wantAvailable, tt.wantPasses)
			}
		})
	}
}

func TestRunOnceCanceledPassKeepsCompletedSteps(t *testing.T) {
	env := newRunnerEnv(t)
	for id := int64(9401); id <= 9403; id++ {
		env.seed(t, id, registry.StateDiscovered, "待匹配")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := lifecycle.New(env.st, nil, lifecycle.WithMatcher(lifecycle.MatcherFunc(func(ctx context.Context, title *registry.Title) (*lifecycle.MatchResult, error) {
		if title.TMDBID == 9402 {
			cancel()
			return nil, ctx.Err()
		}
		return &lifecycle.MatchResult{TMDBID: title.TMDBID}, nil
	})))
	report, err := New(Config{Store: env.st, Engine: engine}).RunOnce(ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if state := env.state(t, 9401); state != registry.StateMatched {
		t.Fatalf("first title state = %s, want Matched", state)
	}
	if report.Matched != 1 || report.Failed != 1 || report.Visited != 2 || len(report.Steps) != 2 {
		t.Errorf("matched=%d failed=%d visited=%d steps=%d, want 1/1/2/2", report.Matched, report.Failed, report.Visited, len(report.Steps))
	}
	if !errors.Is(errors.Join(report.Errors...), context.Canceled) {
		t.Errorf("round errors = %v, want cancellation", report.Errors)
	}
}

func TestRunOnceReportsMaintenanceRowErrors(t *testing.T) {
	env := newRunnerEnv(t)
	const message = "9501: read episode list failed"
	runner := New(Config{Store: env.st, Engine: fullEngine(t, env), Maintain: func(context.Context) (*MaintainReport, error) {
		return &MaintainReport{Failed: 1, Errors: []string{message}}, nil
	}})
	report, err := runner.RunOnce(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Errors) != 1 || report.Errors[0].Error() != message || len(report.ErrorMessages) != 1 || report.ErrorMessages[0] != message {
		t.Errorf("Go errors = %v, JSON errors = %q, want one maintenance failure in each", report.Errors, report.ErrorMessages)
	}
}
