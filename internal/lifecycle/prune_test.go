package lifecycle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Acceptance 9: enabled=false means Prune is a no-op that changes nothing.
func TestPruneDisabledDoesNothing(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 901, registry.StateWatching, "测试剧")
	env.putUserState(t, 901, boolPtr(false), intPtr(1), int64Ptr(time.Now().Unix()))

	old := time.Now().Add(-200 * 24 * time.Hour).Unix()
	path := filepath.Join(t.TempDir(), "show.mp4")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.writeArtifact(t, 901, path, "mp4", old)

	engine := env.newEngine()
	steps, err := engine.Prune(ctx)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("Prune returned %d steps with enabled=false, want 0", len(steps))
	}
	if got := env.state(t, 901); got != registry.StateWatching {
		t.Fatalf("state = %s, want Watching (unchanged)", got)
	}
	if events := env.topicCounts(t); len(events) != 0 {
		t.Fatalf("disabled prune wrote events: %v", events)
	}

	report, err := engine.PruneReport(ctx)
	if err != nil {
		t.Fatalf("PruneReport: %v", err)
	}
	if report.Enabled {
		t.Fatal("report.Enabled = true, want false")
	}
	if !strings.Contains(report.Note, "enabled=false") {
		t.Fatalf("note = %q, want an explicit enabled=false explanation", report.Note)
	}
}

// Acceptance 10: with pruning enabled only mp4 artifacts are eligible. strm
// artifacts, files on disk, and titles without synced user state are untouched.
func TestPruneOnlyMP4AndNeverDeletes(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, enabledPruneRules)

	mediaDir := t.TempDir()
	mp4Path := filepath.Join(mediaDir, "show-1.mp4")
	strmPath := filepath.Join(mediaDir, "show-2.strm")
	for _, path := range []string{mp4Path, strmPath} {
		if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	old := time.Now().Add(-200 * 24 * time.Hour).Unix()
	env.seedTitle(t, 1001, registry.StateWatching, "落盘剧")
	env.putUserState(t, 1001, boolPtr(false), intPtr(1), int64Ptr(time.Now().Unix()))
	env.writeArtifact(t, 1001, mp4Path, "mp4", old)

	env.seedTitle(t, 1002, registry.StateWatching, "串流剧")
	env.putUserState(t, 1002, boolPtr(false), intPtr(1), int64Ptr(time.Now().Unix()))
	env.writeArtifact(t, 1002, strmPath, "strm", old)

	// No user_state: prune must be conservative, even though the rule matches
	// the (unknown) default of favorited=false.
	env.seedTitle(t, 1003, registry.StateWatching, "未同步剧")
	env.writeArtifact(t, 1003, filepath.Join(mediaDir, "show-3.mp4"), "mp4", old)

	engine := env.newEngine()
	steps, err := engine.Prune(ctx)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("Prune returned %d steps, want exactly 1 (the mp4 title)", len(steps))
	}
	if steps[0].TMDBID != 1001 || steps[0].To != registry.StateStale || steps[0].Action != ActionPrune {
		t.Fatalf("step = %+v, want title 1001 → Stale", steps[0])
	}

	if got := env.state(t, 1001); got != registry.StateStale {
		t.Fatalf("mp4 title state = %s, want Stale", got)
	}
	if got := env.state(t, 1002); got != registry.StateWatching {
		t.Fatalf("strm title state = %s, want Watching (strm is never eligible)", got)
	}
	if got := env.state(t, 1003); got != registry.StateWatching {
		t.Fatalf("unsynced title state = %s, want Watching (conservative skip)", got)
	}

	for _, path := range []string{mp4Path, strmPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("prune deleted %s: %v", path, err)
		}
	}

	if count := env.topicCounts(t)["title.stale"]; count != 1 {
		t.Fatalf("title.stale events = %d, want 1", count)
	}

	report, err := engine.PruneReport(ctx)
	if err != nil {
		t.Fatalf("PruneReport: %v", err)
	}
	if !report.Enabled || report.Scanned != 2 {
		t.Fatalf("report = %+v, want enabled with 2 remaining Watching titles", report)
	}
	if len(report.Skipped) != 2 {
		t.Fatalf("report.Skipped = %d, want 2 (strm + unsynced)", len(report.Skipped))
	}
}

// Watching → Stale must come from the configured prune rules, not from an
// arbitrary age threshold.
func TestWatchingBecomesStaleThroughPruneRules(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, enabledPruneRules)
	env.seedTitle(t, 1101, registry.StateWatching, "测试剧")
	env.putUserState(t, 1101, boolPtr(false), intPtr(1), int64Ptr(time.Now().Unix()))
	env.writeArtifact(t, 1101, "/srv/reelkeeper/media/tv/x/S01E01.mp4", "mp4",
		time.Now().Add(-30*24*time.Hour).Unix())

	engine := env.newEngine()
	step, err := engine.Advance(ctx, 1101)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionWatch || step.To != registry.StateStale {
		t.Fatalf("step = %+v, want watch → Stale from the prune rule", step)
	}
	if got := env.state(t, 1101); got != registry.StateStale {
		t.Fatalf("state = %s, want Stale", got)
	}
}

// With pruning disabled, Watching cannot become Stale even if a prune rule
// would match.
func TestWatchingStaysWatchingWhenPruneDisabled(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 1201, registry.StateWatching, "测试剧")
	env.putUserState(t, 1201, boolPtr(false), intPtr(1), int64Ptr(time.Now().Unix()))
	env.writeArtifact(t, 1201, "/srv/reelkeeper/media/tv/x/S01E01.mp4", "mp4",
		time.Now().Add(-400*24*time.Hour).Unix())

	engine := env.newEngine()
	step, err := engine.Advance(ctx, 1201)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.To != registry.StateWatching || step.Action != ActionNoop {
		t.Fatalf("step = %+v, want noop staying in Watching", step)
	}
	if got := env.state(t, 1201); got != registry.StateWatching {
		t.Fatalf("state = %s, want Watching", got)
	}
}
