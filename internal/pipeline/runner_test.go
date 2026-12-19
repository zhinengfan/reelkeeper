package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const runnerRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`

type runnerEnv struct {
	dir string
	st  *store.Store
	aux *lifecycle.RegistryStore
}

func newRunnerEnv(t *testing.T) *runnerEnv {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, rules.RulesFile), []byte(runnerRules), 0o644); err != nil {
		t.Fatalf("write rules: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, rules.CorrectionsFile), []byte("corrections: []\n"), 0o644); err != nil {
		t.Fatalf("write corrections: %v", err)
	}
	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	aux, err := lifecycle.OpenRegistry(dbPath)
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	t.Cleanup(func() { _ = aux.Close() })
	return &runnerEnv{dir: dir, st: st, aux: aux}
}

func (env *runnerEnv) seed(t *testing.T, tmdbID int64, state registry.State, name string) {
	t.Helper()
	now := time.Now().Unix()
	title := &registry.Title{
		TMDBID:       tmdbID,
		MediaType:    "tv",
		NameZH:       &name,
		State:        state,
		DiscoveredAt: &now,
		UpdatedAt:    &now,
	}
	if err := env.st.CreateTitle(context.Background(), title); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

func (env *runnerEnv) state(t *testing.T, tmdbID int64) registry.State {
	t.Helper()
	title, err := env.st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle(%d): %v", tmdbID, err)
	}
	return title.State
}

func (env *runnerEnv) topics(t *testing.T) []string {
	t.Helper()
	rows, err := env.st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Topic != nil {
			out = append(out, *row.Topic)
		}
	}
	return out
}

// assertTopicsCounted checks the event stream by count and set, plus the one
// order that carries meaning: automation.run closes the round and must be the
// last event. The relative order of the title.* moves belongs to the state
// machine's own guarantees, not to this test: pinning the full sequence made
// an unrelated pass reshuffle look like a regression.
func assertTopicsCounted(t *testing.T, got []string, want map[string]int) {
	t.Helper()
	total := 0
	for _, n := range want {
		total += n
	}
	if len(got) != total {
		t.Fatalf("topics = %v, want %d events (%v)", got, total, want)
	}
	counts := make(map[string]int, len(got))
	for _, topic := range got {
		counts[topic]++
	}
	for topic, want := range want {
		if counts[topic] != want {
			t.Errorf("topic %q count = %d, want %d (topics = %v)", topic, counts[topic], want, got)
		}
	}
	if got[len(got)-1] != "automation.run" {
		t.Errorf("last topic = %q, want automation.run closing the round (topics = %v)", got[len(got)-1], got)
	}
}

// fullEngine walks a title through the whole chain with fake capabilities.
// extra options are appended last, so a test can swap in a failing event sink
// without duplicating the wiring.
func fullEngine(t *testing.T, env *runnerEnv, extra ...lifecycle.Option) *lifecycle.Engine {
	t.Helper()
	ruleEngine, err := rules.Load(env.dir)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	opts := []lifecycle.Option{
		lifecycle.WithUserStates(env.aux),
		lifecycle.WithArtifacts(env.aux),
		lifecycle.WithSourceRows(env.aux),
		lifecycle.WithMatcher(lifecycle.MatcherFunc(func(_ context.Context, title *registry.Title) (*lifecycle.MatchResult, error) {
			return &lifecycle.MatchResult{TMDBID: title.TMDBID}, nil
		})),
		lifecycle.WithSourceFinder(lifecycle.SourceFinderFunc(func(_ context.Context, _ lifecycle.SourceRequest) (*lifecycle.SourceResult, error) {
			alive := true
			return &lifecycle.SourceResult{Sources: []lifecycle.SourceCandidate{{
				Kind: "cms", Locator: "stub|1", Alive: &alive,
			}}}, nil
		})),
		lifecycle.WithMaterializer(lifecycle.MaterializerFunc(func(_ context.Context, _ lifecycle.MaterializeRequest) (*lifecycle.MaterializeResult, error) {
			return &lifecycle.MaterializeResult{Done: true}, nil
		})),
	}
	opts = append(opts, extra...)
	return lifecycle.New(env.st, ruleEngine, opts...)
}

// One round must walk a Discovered title all the way to Available (the pass loop
// is what makes that possible: Advance moves one step per title per pass).
func TestRunOnceWalksATitleToAvailable(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 801, registry.StateDiscovered, "全链路剧")
	runner := New(Config{Store: env.st, Engine: fullEngine(t, env)})

	report, err := runner.RunOnce(context.Background(), Options{MatchLimit: 20, AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Failed != 0 {
		t.Fatalf("failed = %d (%v), want 0", report.Failed, report.Errors)
	}
	if report.Matched != 1 || report.Sourced != 1 || report.Materialized != 1 || report.Available != 1 {
		t.Errorf("report = %+v, want 1/1/1/1", report)
	}
	if got := env.state(t, 801); got != registry.StateAvailable {
		t.Errorf("state = %s, want Available", got)
	}
	assertTopicsCounted(t, env.topics(t), map[string]int{
		"title.matched": 1, "title.sourced": 1, "title.materialized": 1,
		"title.available": 1, "automation.run": 1,
	})
	if report.Passes < 4 {
		t.Errorf("passes = %d, want >= 4", report.Passes)
	}
}

// failingSink rejects every delivery. It uses a real sink error, not the
// shutdown-only events.ErrClosed: the engine excludes ErrClosed on purpose, so
// only a genuine failure must reach the report.
type failingSink struct{ err error }

func (s *failingSink) EmitDelivered(context.Context, events.Event) error { return s.err }

// A committed transition whose delivery failed must not count as a title
// failure and must not be rolled back — but the loss has to appear in the
// round's report instead of vanishing with the sink's error.
func TestRunOnceReportsDeliveryFailuresWithoutFailingTitles(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 804, registry.StateDiscovered, "投递失败剧")
	runner := New(Config{Store: env.st, Engine: fullEngine(t, env,
		lifecycle.WithEventSink(&failingSink{err: errors.New("injected sink failure")}))})

	report, err := runner.RunOnce(context.Background(), Options{MatchLimit: 20, AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Failed != 0 {
		t.Errorf("Failed = %d, want 0: a delivery failure is not a title failure", report.Failed)
	}
	if got := env.state(t, 804); got != registry.StateAvailable {
		t.Errorf("state = %s, want Available: the committed transitions stand", got)
	}
	if report.Available != 1 {
		t.Errorf("Available = %d, want 1", report.Available)
	}
	joined := strings.Join(report.ErrorMessages, "\n")
	if !strings.Contains(joined, "event delivery failed") {
		t.Errorf("ErrorMessages = %v, want the delivery failures to be visible", report.ErrorMessages)
	}
	// The event rows are still durable and exactly once each: four committed
	// transitions + one automation.run, nothing duplicated by the failed
	// deliveries and nothing lost.
	rows, err := env.st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if len(rows) != 5 {
		t.Errorf("stored events = %d, want 5 (4 transitions + automation.run)", len(rows))
	}
	assertTopicsCounted(t, env.topics(t), map[string]int{
		"title.matched": 1, "title.sourced": 1, "title.materialized": 1,
		"title.available": 1, "automation.run": 1,
	})
}

// Acceptance item 7: one broken title never stops the rest of the round.
func TestRunOnceIsolatesPerTitleFailures(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 802, registry.StateDiscovered, "坏数据")
	env.seed(t, 803, registry.StateDiscovered, "好数据")

	ruleEngine, err := rules.Load(env.dir)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	engine := lifecycle.New(env.st, ruleEngine,
		lifecycle.WithUserStates(env.aux),
		lifecycle.WithArtifacts(env.aux),
		lifecycle.WithSourceRows(env.aux),
		lifecycle.WithMatcher(lifecycle.MatcherFunc(func(_ context.Context, title *registry.Title) (*lifecycle.MatchResult, error) {
			if title.TMDBID == 802 {
				return nil, errors.New("TMDB exploded")
			}
			return &lifecycle.MatchResult{TMDBID: title.TMDBID}, nil
		})),
		lifecycle.WithSourceFinder(lifecycle.SourceFinderFunc(func(_ context.Context, _ lifecycle.SourceRequest) (*lifecycle.SourceResult, error) {
			alive := true
			return &lifecycle.SourceResult{Sources: []lifecycle.SourceCandidate{{
				Kind: "cms", Locator: "stub|1", Alive: &alive,
			}}}, nil
		})),
		lifecycle.WithMaterializer(lifecycle.MaterializerFunc(func(_ context.Context, _ lifecycle.MaterializeRequest) (*lifecycle.MaterializeResult, error) {
			return &lifecycle.MaterializeResult{Done: true}, nil
		})),
	)
	runner := New(Config{Store: env.st, Engine: engine})

	report, err := runner.RunOnce(context.Background(), Options{})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Failed != 1 {
		t.Errorf("failed = %d, want 1", report.Failed)
	}
	if len(report.Errors) != 1 {
		t.Errorf("errors = %v, want exactly 1", report.Errors)
	}
	if got := env.state(t, 802); got != registry.StateDiscovered {
		t.Errorf("broken title state = %s, want Discovered", got)
	}
	if got := env.state(t, 803); got != registry.StateAvailable {
		t.Errorf("healthy title state = %s, want Available", got)
	}
	if report.Available != 1 {
		t.Errorf("available = %d, want 1", report.Available)
	}
}

// Acceptance item 8: --dry-run writes nothing at all, not even an event.
func TestRunOnceDryRunWritesNothing(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 804, registry.StateDiscovered, "只读剧")
	discoverCalls := 0
	runner := New(Config{
		Store:  env.st,
		Engine: fullEngine(t, env),
		Discover: func(_ context.Context) (Discovery, error) {
			discoverCalls++
			return Discovery{New: 1, Added: []DiscoveredTitle{{TMDBID: -9, Name: "假发现"}}}, nil
		},
	})

	report, err := runner.RunOnce(context.Background(), Options{Discover: true, DryRun: true})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !report.DryRun {
		t.Error("report.DryRun = false, want true")
	}
	if report.Matched != 0 || report.Sourced != 0 || report.Materialized != 0 || report.Available != 0 {
		t.Errorf("report = %+v, want all counts 0 in a dry run", report)
	}
	if got := env.state(t, 804); got != registry.StateDiscovered {
		t.Errorf("state = %s, want Discovered (nothing written)", got)
	}
	if topics := env.topics(t); len(topics) != 0 {
		t.Errorf("events = %v, want none", topics)
	}
	if discoverCalls != 1 {
		t.Errorf("discover calls = %d, want 1", discoverCalls)
	}
	if len(report.Steps) != 1 || report.Steps[0].Action != lifecycle.ActionDryRun {
		t.Errorf("steps = %+v, want one dry-run step", report.Steps)
	}
}

// A discovery round writes title.discovered for every new row, so the event
// chain starts at discovered instead of at matched.
func TestRunOnceRecordsDiscoveredEvents(t *testing.T) {
	env := newRunnerEnv(t)
	runner := New(Config{
		Store:  env.st,
		Engine: fullEngine(t, env),
		Discover: func(ctx context.Context) (Discovery, error) {
			env.seed(t, 805, registry.StateDiscovered, "新发现")
			return Discovery{
				New:   1,
				Added: []DiscoveredTitle{{TMDBID: 805, Name: "新发现", Source: "bangumi:rank"}},
			}, nil
		},
	})

	report, err := runner.RunOnce(context.Background(), Options{Discover: true})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Discovered != 1 {
		t.Errorf("discovered = %d, want 1", report.Discovered)
	}
	topics := env.topics(t)
	if len(topics) == 0 || topics[0] != "title.discovered" {
		t.Fatalf("topics = %v, want title.discovered first", topics)
	}
	rows, err := env.st.EventsSince(context.Background(), 0, 1)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if rows[0].Payload == nil || !strings.Contains(*rows[0].Payload, `"to":"Discovered"`) {
		t.Errorf("payload = %v, want to=Discovered", rows[0].Payload)
	}
}

// A discovery failure is reported, but the round still advances what is already
// in the registry.
func TestRunOnceDiscoveryFailureDoesNotStopAdvancing(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 806, registry.StateDiscovered, "已有条目")
	runner := New(Config{
		Store:  env.st,
		Engine: fullEngine(t, env),
		Discover: func(_ context.Context) (Discovery, error) {
			return Discovery{}, errors.New("all sources failed")
		},
	})

	report, err := runner.RunOnce(context.Background(), Options{Discover: true})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0].Error(), "all sources failed") {
		t.Errorf("errors = %v, want the discovery error", report.Errors)
	}
	if got := env.state(t, 806); got != registry.StateAvailable {
		t.Errorf("state = %s, want Available (advancing continued)", got)
	}
}

// A candidate-level write failure isolated by the discoverer must reach the
// round's report and the automation.run payload, not only the discoverer's log.
func TestRunOnceReportsDiscoveryWriteFailures(t *testing.T) {
	env := newRunnerEnv(t)
	runner := New(Config{
		Store:  env.st,
		Engine: fullEngine(t, env),
		Discover: func(_ context.Context) (Discovery, error) {
			env.seed(t, 807, registry.StateDiscovered, "落库的候选")
			return Discovery{
				New:      1,
				Added:    []DiscoveredTitle{{TMDBID: 807, Name: "落库的候选", Source: "douban"}},
				Failures: []string{`discover: store candidate "坏候选": injected write failure`},
			}, nil
		},
	})

	report, err := runner.RunOnce(context.Background(), Options{Discover: true})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Discovered != 1 {
		t.Errorf("discovered = %d, want 1", report.Discovered)
	}
	joined := strings.Join(report.ErrorMessages, "\n")
	if !strings.Contains(joined, "injected write failure") || !strings.Contains(joined, "坏候选") {
		t.Errorf("ErrorMessages = %v, want the candidate write failure to be visible", report.ErrorMessages)
	}
	// The automation.run payload is built from ErrorMessages: the loss must be
	// in the event stream too, not just in the round's return value.
	rows, err := env.st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	var automation string
	for _, row := range rows {
		if row.Topic != nil && *row.Topic == "automation.run" && row.Payload != nil {
			automation = *row.Payload
		}
	}
	if !strings.Contains(automation, "injected write failure") {
		t.Errorf("automation.run payload = %q, want the discovery write failure", automation)
	}
}

// Discovery requested without a discoverer is an error in the report, not a
// panic and not a silent no-op.
func TestRunOnceWithoutDiscovererReportsIt(t *testing.T) {
	env := newRunnerEnv(t)
	runner := New(Config{Store: env.st, Engine: fullEngine(t, env)})
	report, err := runner.RunOnce(context.Background(), Options{Discover: true})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(report.Errors) != 1 || !errors.Is(report.Errors[0], ErrNoDiscoverer) {
		t.Errorf("errors = %v, want ErrNoDiscoverer", report.Errors)
	}
}

// A nil engine is a structural error, not a crash.
func TestRunOnceWithoutEngine(t *testing.T) {
	runner := New(Config{})
	if _, err := runner.RunOnce(context.Background(), Options{}); !errors.Is(err, ErrNoEngine) {
		t.Fatalf("RunOnce = %v, want ErrNoEngine", err)
	}
	var nilRunner *Runner
	if _, err := nilRunner.RunOnce(context.Background(), Options{}); !errors.Is(err, ErrNoEngine) {
		t.Fatalf("nil Runner.RunOnce = %v, want ErrNoEngine", err)
	}
}

// TestRunOnceRunsTheMaintenancePass pins the hook: the maintain callback runs
// after the advance passes, its report lands in the run report (and therefore in
// `rk auto --json`), and its failure is one collected error instead of a failed
// round.
func TestRunOnceRunsTheMaintenancePass(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 821, registry.StateDiscovered, "追更剧")
	engine := fullEngine(t, env)

	var calls int
	var order []string
	runner := New(Config{
		Store:  env.st,
		Engine: engine,
		Maintain: func(ctx context.Context) (*MaintainReport, error) {
			calls++
			// The pass must see the round's last transition, not a registry that is
			// still mid-pass.
			if state := env.state(t, 821); state != registry.StateAvailable {
				t.Errorf("maintain ran before the round finished: title state = %s", state)
			}
			order = append(order, "maintain")
			return &MaintainReport{Limit: 8, Season: 1, Favorites: 1, Filled: 2, Rows: []MaintainRow{{
				TMDBID: 821, Name: "追更剧", Favorited: true, Action: "applied", Filled: 2,
			}}}, nil
		},
	})
	report, err := runner.RunOnce(context.Background(), Options{AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if calls != 1 {
		t.Fatalf("maintain calls = %d, want 1", calls)
	}
	if report.Maintain == nil || report.Maintain.Favorites != 1 || report.Maintain.Filled != 2 {
		t.Fatalf("report.Maintain = %+v, want the callback's report", report.Maintain)
	}
	if len(report.Maintain.Rows) != 1 || !report.Maintain.Rows[0].Favorited {
		t.Errorf("maintain rows = %+v, want the favorited row", report.Maintain.Rows)
	}
	if _, ok := report.Reasons["permission"]; ok {
		t.Errorf("a maintenance pass must not add blocked reasons: %v", report.Reasons)
	}
}

// TestMaintenanceFailureDoesNotFailTheRound: one broken catch-up is a reported
// error, not a lost round — the title transitions above it already happened.
func TestMaintenanceFailureDoesNotFailTheRound(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 822, registry.StateDiscovered, "追更剧二")
	runner := New(Config{
		Store:  env.st,
		Engine: fullEngine(t, env),
		Maintain: func(ctx context.Context) (*MaintainReport, error) {
			return nil, errors.New("fntv unreachable")
		},
	})
	report, err := runner.RunOnce(context.Background(), Options{AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := env.state(t, 822); got != registry.StateAvailable {
		t.Errorf("title state = %s, want Available (the round itself succeeded)", got)
	}
	if report.Maintain != nil {
		t.Errorf("report.Maintain = %+v, want nil when the pass failed", report.Maintain)
	}
	found := false
	for _, message := range report.ErrorMessages {
		if strings.Contains(message, "maintain") && strings.Contains(message, "fntv unreachable") {
			found = true
		}
	}
	if !found {
		t.Errorf("maintenance failure is not in the report errors: %v", report.ErrorMessages)
	}
	if runs := len(env.topics(t)); runs == 0 {
		t.Error("no events written; the round did not close")
	}
}

// TestRunOnceWithoutMaintainCallbackKeepsTheOldShape: a build/round with no pass
// must not grow a maintain section.
func TestRunOnceWithoutMaintainCallbackKeepsTheOldShape(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 823, registry.StateDiscovered, "追更剧三")
	report, err := New(Config{Store: env.st, Engine: fullEngine(t, env)}).
		RunOnce(context.Background(), Options{AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Maintain != nil {
		t.Fatalf("report.Maintain = %+v, want nil", report.Maintain)
	}
}

// TestRunOnceLogsTheMaintenancePass pins the round's structured maintenance
// line: exactly one pipeline.maintain line per round, at info when nothing
// failed, carrying the round id RunOnce stamped and the disposition counts, so
// a round is reconstructable from the log alone without the JSON report.
func TestRunOnceLogsTheMaintenancePass(t *testing.T) {
	env := newRunnerEnv(t)
	env.seed(t, 831, registry.StateDiscovered, "日志追更剧")
	var buf bytes.Buffer
	original := rklog.Default()
	rklog.SetDefault(rklog.New(&buf, rklog.LevelInfo))
	t.Cleanup(func() { rklog.SetDefault(original) })

	runner := New(Config{
		Store:  env.st,
		Engine: fullEngine(t, env),
		Maintain: func(_ context.Context) (*MaintainReport, error) {
			return &MaintainReport{Limit: 8, Favorites: 1, Others: 2, Filled: 3, Failed: 0}, nil
		},
	})
	report, err := runner.RunOnce(context.Background(), Options{AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Maintain == nil {
		t.Fatal("report.Maintain = nil, want the pass's report")
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d (%v), want exactly one pipeline.maintain line", len(lines), lines)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, lines[0])
	}
	if line["msg"] != "pipeline.maintain" || line["level"] != "info" {
		t.Errorf("msg/level = %v/%v, want pipeline.maintain/info", line["msg"], line["level"])
	}
	if round, ok := line["round"].(string); !ok || round == "" {
		t.Errorf("round = %v, want the round id stamped by RunOnce", line["round"])
	}
	for key, want := range map[string]float64{"limit": 8, "favorites": 1, "others": 2, "filled": 3, "failed": 0} {
		if line[key] != want {
			t.Errorf("%s = %v, want %v", key, line[key], want)
		}
	}
}

// TestMaintainLogsWarnOnFailures pins the warn condition of the maintenance
// line: the pass itself failing, or any per-title error in its report, is a
// warn — a per-title error counts even when the Failed counter stayed 0. The
// pass error travels on the line (redacted), so the log alone shows why.
func TestMaintainLogsWarnOnFailures(t *testing.T) {
	t.Run("per-title error", func(t *testing.T) {
		env := newRunnerEnv(t)
		env.seed(t, 832, registry.StateDiscovered, "追更失败剧")
		var buf bytes.Buffer
		original := rklog.Default()
		rklog.SetDefault(rklog.New(&buf, rklog.LevelInfo))
		t.Cleanup(func() { rklog.SetDefault(original) })

		runner := New(Config{
			Store:  env.st,
			Engine: fullEngine(t, env),
			Maintain: func(_ context.Context) (*MaintainReport, error) {
				return &MaintainReport{Limit: 8, Errors: []string{"title 832: injected catch-up failure"}}, nil
			},
		})
		if _, err := runner.RunOnce(context.Background(), Options{AdvanceLimit: 50}); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		line := oneMaintainLogLine(t, &buf)
		if line["level"] != "warn" {
			t.Errorf("level = %v, want warn: a per-title error is a failed title even at failed=0", line["level"])
		}
		if line["failed"] != float64(0) {
			t.Errorf("failed = %v, want 0 (the counter itself did not move)", line["failed"])
		}
	})

	t.Run("pass failure", func(t *testing.T) {
		env := newRunnerEnv(t)
		env.seed(t, 833, registry.StateDiscovered, "追更失败剧二")
		var buf bytes.Buffer
		original := rklog.Default()
		rklog.SetDefault(rklog.New(&buf, rklog.LevelInfo))
		t.Cleanup(func() { rklog.SetDefault(original) })

		runner := New(Config{
			Store:  env.st,
			Engine: fullEngine(t, env),
			Maintain: func(_ context.Context) (*MaintainReport, error) {
				return nil, errors.New("fntv unreachable")
			},
		})
		if _, err := runner.RunOnce(context.Background(), Options{AdvanceLimit: 50}); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		line := oneMaintainLogLine(t, &buf)
		if line["level"] != "warn" {
			t.Errorf("level = %v, want warn for a failed pass", line["level"])
		}
		errText, ok := line["error"].(string)
		if !ok || !strings.Contains(errText, "fntv unreachable") {
			t.Errorf("error = %v, want the pass failure on the line", line["error"])
		}
	})
}

// TestMaintainFailuresKeepTheirChain pins that a maintenance failure with a
// structured cause reaches the round report as an error, not as prose: the
// rendered line stays the JSON contract (Errors/ErrorMessages), and errors.Is
// on the round report still hits the injected cause. A prose-only failure
// stays prose.
func TestMaintainFailuresKeepTheirChain(t *testing.T) {
	injected := errors.New("injected catch-up failure")
	env := newRunnerEnv(t)
	env.seed(t, 832, registry.StateDiscovered, "追更失败剧")

	runner := New(Config{
		Store:  env.st,
		Engine: fullEngine(t, env),
		Maintain: func(_ context.Context) (*MaintainReport, error) {
			report := &MaintainReport{Limit: 8, Failed: 1}
			report.RecordFailure("title 832: injected catch-up failure",
				fmt.Errorf("title 832: %w", injected))
			report.RecordFailure("title 833: prose-only failure", nil)
			return report, nil
		},
	})
	run, err := runner.RunOnce(context.Background(), Options{AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !errors.Is(run.Errors[0], injected) {
		t.Errorf("errors.Is(report error, injected) = false, want true: %v", run.Errors[0])
	}
	if errors.Is(run.Errors[1], injected) {
		t.Errorf("prose-only failure matched the sentinel: %v", run.Errors[1])
	}
	if got := run.ErrorMessages[0]; got != "title 832: injected catch-up failure" {
		t.Errorf("ErrorMessages[0] = %q, want the rendered line", got)
	}
	if got := run.Maintain.Errors[0]; got != "title 832: injected catch-up failure" {
		t.Errorf("Maintain.Errors[0] = %q, want the rendered line", got)
	}
	if run.Maintain.Failures[1] != nil {
		t.Errorf("Maintain.Failures[1] = %v, want nil for a prose-only failure", run.Maintain.Failures[1])
	}
}

// oneMaintainLogLine decodes the single JSON line a maintenance test expects.
func oneMaintainLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d (%v), want exactly one pipeline.maintain line", len(lines), lines)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, lines[0])
	}
	return line
}
