package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// TestAdvanceLogsOneLinePerStep pins phase 2 minimal observability: every
// landed Step writes exactly one structured JSON line carrying tmdb_id, from,
// to and action, so a round is reconstructable from the log alone.
func TestAdvanceLogsOneLinePerStep(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 101, registry.StateDiscovered, "测试剧")
	var buf bytes.Buffer
	engine := env.newEngine(
		WithLogger(rklog.New(&buf, rklog.LevelInfo)),
		WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			return &MatchResult{TMDBID: title.TMDBID, Detail: "tmdb search"}, nil
		})),
	)

	step, err := engine.Advance(context.Background(), 101)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.From != registry.StateDiscovered || step.To != registry.StateMatched {
		t.Fatalf("step = %+v, want Discovered→Matched", step)
	}

	line := oneLogLine(t, &buf)
	if line["msg"] != "lifecycle.step" {
		t.Errorf("msg = %v, want lifecycle.step", line["msg"])
	}
	if line["tmdb_id"] != float64(101) {
		t.Errorf("tmdb_id = %v, want 101", line["tmdb_id"])
	}
	if line["from"] != "Discovered" || line["to"] != "Matched" || line["action"] != "match" {
		t.Errorf("from/to/action = %v/%v/%v, want Discovered/Matched/match", line["from"], line["to"], line["action"])
	}
	if line["level"] != "info" {
		t.Errorf("level = %v, want info for an ordinary move", line["level"])
	}
}

// TestBlockedStepLogsWarnWithReason pins that a blocked Step is logged at warn
// with the machine-readable reason and the error text, so an operator can tell
// "why did nothing move" from the log without reading the round report.
func TestBlockedStepLogsWarnWithReason(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 102, registry.StateMatched, "测试剧")
	var buf bytes.Buffer
	engine := env.newEngine(WithLogger(rklog.New(&buf, rklog.LevelInfo)))

	if _, err := engine.Advance(context.Background(), 102); err == nil {
		t.Fatal("Advance without a source finder = nil error, want blocked")
	}

	line := oneLogLine(t, &buf)
	if line["level"] != "warn" {
		t.Errorf("level = %v, want warn for a blocked step", line["level"])
	}
	if line["action"] != "blocked" || line["from"] != "Matched" || line["to"] != "Matched" {
		t.Errorf("action/from/to = %v/%v/%v, want blocked/Matched/Matched", line["action"], line["from"], line["to"])
	}
	if line["reason"] != ReasonFailed {
		t.Errorf("reason = %v, want %q", line["reason"], ReasonFailed)
	}
	if errText, ok := line["error"].(string); !ok || !strings.Contains(errText, "source finder") {
		t.Errorf("error = %v, want the blocked reason on the line", line["error"])
	}
}

// TestSilentEngineWithoutLogger keeps the default silent: tests and
// dependency-light uses build engines without a logger and must not write —
// not even into the process-wide default logger.
func TestSilentEngineWithoutLogger(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 103, registry.StateDiscovered, "测试剧")
	// Make the process-wide default observable: if a logger-less engine ever
	// writes through it, the buffer catches it. The step itself must still land.
	var buf bytes.Buffer
	original := rklog.Default()
	rklog.SetDefault(rklog.New(&buf, rklog.LevelInfo))
	t.Cleanup(func() { rklog.SetDefault(original) })

	engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
		return &MatchResult{TMDBID: title.TMDBID}, nil
	})))
	step, err := engine.Advance(context.Background(), 103)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.From != registry.StateDiscovered || step.To != registry.StateMatched {
		t.Fatalf("step = %+v, want Discovered→Matched", step)
	}
	if buf.Len() != 0 {
		t.Errorf("a logger-less engine wrote %q, want silence everywhere", buf.String())
	}
}

// TestStepLogsCarryRoundAndPass pins the round correlation: a stamped context
// puts round and pass on every lifecycle.step line, so one round's lines group
// back together in the log. An unstamped context carries no round field.
func TestStepLogsCarryRoundAndPass(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 104, registry.StateDiscovered, "测试剧")
	var buf bytes.Buffer
	engine := env.newEngine(
		WithLogger(rklog.New(&buf, rklog.LevelInfo)),
		WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			return &MatchResult{TMDBID: title.TMDBID}, nil
		})),
	)
	ctx := rklog.WithPass(rklog.WithRound(context.Background(), "round-xyz"), 2)
	if _, err := engine.Advance(ctx, 104); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	line := oneLogLine(t, &buf)
	if line["round"] != "round-xyz" {
		t.Errorf("round = %v, want round-xyz", line["round"])
	}
	if line["pass"] != float64(2) {
		t.Errorf("pass = %v, want 2", line["pass"])
	}
}

// TestWatchPruneDecisionNoopsStayInfo pins the phase 2 tail rework of the noop
// levels: a watch/prune decision that left the title in Available, Watching or
// Stale is the operator's answer to "why is this title still here", and it has
// no Reason to fall back on, so it stays info at the default level instead of
// vanishing into debug.
func TestWatchPruneDecisionNoopsStayInfo(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 105, registry.StateWatching, "未同步剧")
	var buf bytes.Buffer
	engine := env.newEngine(WithLogger(rklog.New(&buf, rklog.LevelInfo)))

	step, err := engine.Advance(context.Background(), 105)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionNoop || step.From != registry.StateWatching || step.To != registry.StateWatching {
		t.Fatalf("step = %+v, want a Watching no-op", step)
	}
	line := oneLogLine(t, &buf)
	if line["level"] != "info" {
		t.Errorf("level = %v, want info: a watch decision no-op is not background", line["level"])
	}
	if line["action"] != "noop" || line["from"] != "Watching" {
		t.Errorf("action/from = %v/%v, want noop/Watching", line["action"], line["from"])
	}
	if detail, ok := line["detail"].(string); !ok || detail == "" {
		t.Errorf("detail = %v, want the decision text on the line", line["detail"])
	}
}

// TestStalePruneDecisionNoopStaysInfo: the same promotion for the prune side —
// with pruning disabled, Stale is parked by design and the log says so at info.
func TestStalePruneDecisionNoopStaysInfo(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 106, registry.StateStale, "过期剧")
	var buf bytes.Buffer
	engine := env.newEngine(WithLogger(rklog.New(&buf, rklog.LevelInfo)))

	step, err := engine.Advance(context.Background(), 106)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionNoop || step.From != registry.StateStale {
		t.Fatalf("step = %+v, want a Stale no-op", step)
	}
	line := oneLogLine(t, &buf)
	if line["level"] != "info" {
		t.Errorf("level = %v, want info: a prune decision no-op is not background", line["level"])
	}
	if detail, ok := line["detail"].(string); !ok || !strings.Contains(detail, "prune.enabled=false") {
		t.Errorf("detail = %v, want the disabled-prune decision on the line", line["detail"])
	}
}

// TestQuietNoopsStayDebug pins the other side of the split: a terminal-state
// no-op is background — nothing at info, exactly one debug line when the
// operator asks for debug.
func TestQuietNoopsStayDebug(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 107, registry.StateFinished, "完结剧")

	var buf bytes.Buffer
	engine := env.newEngine(WithLogger(rklog.New(&buf, rklog.LevelInfo)))
	step, err := engine.Advance(context.Background(), 107)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionNoop || step.From != registry.StateFinished {
		t.Fatalf("step = %+v, want a terminal no-op", step)
	}
	if buf.Len() != 0 {
		t.Errorf("a terminal no-op wrote %q at info, want silence", buf.String())
	}

	buf.Reset()
	debugEngine := env.newEngine(WithLogger(rklog.New(&buf, rklog.LevelDebug)))
	if _, err := debugEngine.Advance(context.Background(), 107); err != nil {
		t.Fatalf("Advance at debug: %v", err)
	}
	line := oneLogLine(t, &buf)
	if line["level"] != "debug" || line["action"] != "noop" {
		t.Errorf("level/action = %v/%v, want debug/noop", line["level"], line["action"])
	}
}

// oneLogLine decodes the single JSON line a test expects in the buffer.
func oneLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want exactly 1: %v", len(lines), lines)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, lines[0])
	}
	return line
}
