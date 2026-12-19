package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Acceptance 2: an artifact row whose file is absent is reported as missing
// with the stored path visible, and a dry run writes nothing.
func TestReconcileReportsMissingArtifact(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	missingPath := filepath.Join(mediaRoot, "tv", "缺失剧 (2026)", "缺失剧 S01E01.strm")

	env.seedTitle(t, 2001, registry.StateAvailable, "缺失剧")
	env.writeArtifact(t, 2001, missingPath, "strm", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}

	if report.Checked != 1 || report.Missing != 1 || report.OK != 0 || report.Mismatch != 0 {
		t.Fatalf("counts = checked:%d ok:%d missing:%d mismatch:%d, want 1/0/1/0",
			report.Checked, report.OK, report.Missing, report.Mismatch)
	}
	if !report.DryRun {
		t.Fatal("report.DryRun = false, want true (no --apply)")
	}
	if len(report.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(report.Items))
	}
	item := report.Items[0]
	if item.Verdict != ArtifactVerdictMissing {
		t.Fatalf("verdict = %s, want missing (reason: %s)", item.Verdict, item.Reason)
	}
	if item.Path != missingPath {
		t.Fatalf("reported path = %q, want stored path %q", item.Path, missingPath)
	}
	if item.Resolved != missingPath {
		t.Fatalf("resolved = %q, want %q", item.Resolved, missingPath)
	}
	// Dry run: title untouched and the planned action is not applied.
	if got := env.state(t, 2001); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (dry run)", got)
	}
	if len(report.Actions) != 1 || report.Actions[0].Applied {
		t.Fatalf("actions = %+v, want one planned (unapplied) action", report.Actions)
	}
	if count := env.topicCounts(t)["title.stale"]; count != 0 {
		t.Fatalf("title.stale events = %d, want 0 during a dry run", count)
	}
}

// Acceptance 3: --apply moves Available → Stale through store.TransitionTitle
// and touches neither the file system nor the artifact row.
func TestReconcileApplyMovesAvailableToStale(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	missingPath := filepath.Join(mediaRoot, "tv", "缺失剧 (2026)", "缺失剧 S01E01.strm")

	env.seedTitle(t, 2101, registry.StateAvailable, "缺失剧")
	env.writeArtifact(t, 2101, missingPath, "strm", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.DryRun {
		t.Fatal("report.DryRun = true, want false with Apply")
	}
	if report.Missing != 1 {
		t.Fatalf("missing = %d, want 1", report.Missing)
	}
	if len(report.Actions) != 1 {
		t.Fatalf("actions = %+v, want exactly 1", report.Actions)
	}
	action := report.Actions[0]
	if !action.Applied || action.From != registry.StateAvailable || action.To != registry.StateStale {
		t.Fatalf("action = %+v, want applied Available→Stale", action)
	}
	if action.EventTopic != "title.stale" || action.ReasonTopic != "artifact.missing" {
		t.Fatalf("event topics = %q/%q, want title.stale/artifact.missing", action.EventTopic, action.ReasonTopic)
	}

	if got := env.state(t, 2101); got != registry.StateStale {
		t.Fatalf("state = %s, want Stale", got)
	}
	// The artifact row is still there, unchanged.
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	if len(artifacts) != 1 || artifacts[0].Path == nil || *artifacts[0].Path != missingPath {
		t.Fatalf("artifacts = %+v, want the original row untouched", artifacts)
	}
	// Nothing was created on disk.
	if _, statErr := os.Stat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("apply created or removed something at %q: %v", missingPath, statErr)
	}
	if _, statErr := os.Stat(filepath.Dir(missingPath)); !os.IsNotExist(statErr) {
		t.Fatalf("apply created the parent directory %q", filepath.Dir(missingPath))
	}

	counts := env.topicCounts(t)
	if counts["title.stale"] != 1 {
		t.Fatalf("title.stale events = %d, want 1", counts["title.stale"])
	}
	if counts["artifact.missing"] != 1 {
		t.Fatalf("artifact.missing events = %d, want 1 (the reason row)", counts["artifact.missing"])
	}
}

// Acceptance 4: an artifact whose file exists is ok, and --apply changes no
// state and writes no event.
func TestReconcileExistingFileIsOKAndApplyKeepsState(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	dir := filepath.Join(mediaRoot, "tv", "存在剧 (2026)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "存在剧 S01E01.strm")
	if err := os.WriteFile(path, []byte("rk://play\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env.seedTitle(t, 2201, registry.StateAvailable, "存在剧")
	env.writeArtifact(t, 2201, path, "strm", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Checked != 1 || report.OK != 1 || report.Missing != 0 || report.Mismatch != 0 {
		t.Fatalf("counts = checked:%d ok:%d missing:%d mismatch:%d, want 1/1/0/0",
			report.Checked, report.OK, report.Missing, report.Mismatch)
	}
	if len(report.Actions) != 0 || len(report.Skipped) != 0 {
		t.Fatalf("actions/skips = %+v/%+v, want none", report.Actions, report.Skipped)
	}
	if got := env.state(t, 2201); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (nothing to migrate)", got)
	}
	if counts := env.topicCounts(t); len(counts) != 0 {
		t.Fatalf("events = %v, want none", counts)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file disappeared: %v", err)
	}
}

// Acceptance 5: a path that escapes media_root is mismatch, and it is never
// stat'ed — the escaping file exists, so a stat would have produced ok.
func TestReconcileEscapingPathIsMismatchWithoutStat(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	mediaRoot := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{mediaRoot, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// This file exists and is regular: stat would say ok, so "mismatch" proves
	// the escape check ran first.
	escapedFile := filepath.Join(outside, "secret.strm")
	if err := os.WriteFile(escapedFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 2301, registry.StateAvailable, "越界剧")
	env.writeArtifact(t, 2301, "../outside/secret.strm", "strm", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Missing != 0 || report.Mismatch != 1 || report.OK != 0 {
		t.Fatalf("counts = missing:%d mismatch:%d ok:%d, want 0/1/0",
			report.Missing, report.Mismatch, report.OK)
	}
	item := report.Items[0]
	if item.Verdict != ArtifactVerdictMismatch {
		t.Fatalf("verdict = %s, want mismatch", item.Verdict)
	}
	if !strings.Contains(item.Reason, "escapes media_root") {
		t.Fatalf("reason = %q, want an escape explanation", item.Reason)
	}
	if item.Resolved != "" {
		t.Fatalf("resolved = %q, want empty (an escaping path must not be inspected)", item.Resolved)
	}
	if got := env.state(t, 2301); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (mismatch never migrates)", got)
	}

	// The same guard applies to an absolute path outside the root.
	env2 := newTestEnv(t, defaultRules)
	env2.seedTitle(t, 2302, registry.StateAvailable, "越界剧二")
	env2.writeArtifact(t, 2302, escapedFile, "strm", 1)
	engine2 := env2.newEngine()
	report2, err := engine2.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot})
	if err != nil {
		t.Fatalf("ReconcileArtifacts(absolute escape): %v", err)
	}
	if report2.Mismatch != 1 || report2.Items[0].Verdict != ArtifactVerdictMismatch {
		t.Fatalf("absolute escaping path = %+v, want mismatch", report2.Items)
	}
}

// Container-written paths are rebased from --stored-root onto --media-root, and
// the rebase itself cannot be used to escape the media root.
func TestReconcileStoredRootRebasesContainerPaths(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	dir := filepath.Join(mediaRoot, "tv", "黑暗荣耀 (2022)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "黑暗荣耀 S01E01.strm"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	env.seedTitle(t, 2401, registry.StateAvailable, "黑暗荣耀")
	env.writeArtifact(t, 2401, "/data/media/tv/黑暗荣耀 (2022)/黑暗荣耀 S01E01.strm", "strm", 1)
	env.seedTitle(t, 2402, registry.StateAvailable, "越界剧")
	env.writeArtifact(t, 2402, "/data/media/../etc/passwd", "strm", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{
		MediaRoot:  mediaRoot,
		StoredRoot: "/data/media",
	})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.OK != 1 || report.Mismatch != 1 {
		t.Fatalf("counts = ok:%d mismatch:%d, want 1/1 (items: %+v)", report.OK, report.Mismatch, report.Items)
	}
	if report.Items[0].Verdict != ArtifactVerdictOK {
		t.Fatalf("rebased path verdict = %s (%s), want ok", report.Items[0].Verdict, report.Items[0].Reason)
	}
	if !strings.HasPrefix(report.Items[0].Resolved, mediaRoot+string(filepath.Separator)) {
		t.Fatalf("resolved = %q, want a path under %q", report.Items[0].Resolved, mediaRoot)
	}
	if report.Items[1].Verdict != ArtifactVerdictMismatch {
		t.Fatalf("rebased escape verdict = %s, want mismatch", report.Items[1].Verdict)
	}
}

// Materialized→Stale is not in the §2 graph. The title is reported, not moved
// through a fake two-step transition.
func TestReconcileMaterializedIsSkippedNotFaked(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 2501, registry.StateMaterialized, "未可播剧")
	env.writeArtifact(t, 2501, filepath.Join(mediaRoot, "tv", "x", "x S01E01.mp4"), "mp4", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("actions = %+v, want none (Materialized→Stale is illegal)", report.Actions)
	}
	if len(report.Skipped) != 1 {
		t.Fatalf("skipped = %+v, want 1", report.Skipped)
	}
	if !strings.Contains(report.Skipped[0].Reason, "Materialized→Stale") {
		t.Fatalf("skip reason = %q, want the state-graph explanation", report.Skipped[0].Reason)
	}
	if got := env.state(t, 2501); got != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized (unchanged)", got)
	}
	if counts := env.topicCounts(t); len(counts) != 0 {
		t.Fatalf("events = %v, want none", counts)
	}
}

// One title with several missing artifacts is moved exactly once.
func TestReconcileMovesOneTitleOnlyOnce(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 2601, registry.StateAvailable, "多集剧")
	env.writeArtifact(t, 2601, filepath.Join(mediaRoot, "tv", "x", "x S01E01.strm"), "strm", 1)
	env.writeArtifact(t, 2601, filepath.Join(mediaRoot, "tv", "x", "x S01E02.strm"), "strm", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Missing != 2 {
		t.Fatalf("missing = %d, want 2", report.Missing)
	}
	if len(report.Actions) != 1 || !report.Actions[0].Applied {
		t.Fatalf("actions = %+v, want exactly 1 applied move", report.Actions)
	}
	if len(report.Skipped) != 1 {
		t.Fatalf("skipped = %+v, want the second artifact recorded", report.Skipped)
	}
	if count := env.topicCounts(t)["title.stale"]; count != 1 {
		t.Fatalf("title.stale events = %d, want 1", count)
	}
}

// The scan-receipt gap is visible: NULL/0/1 are counted and nothing is written.
func TestReconcileReportsScannedVisibility(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()

	env.seedTitle(t, 2701, registry.StateAvailable, "未知剧")
	env.writeArtifact(t, 2701, filepath.Join(mediaRoot, "tv", "a.strm"), "strm", 1)

	unknown := registry.Artifact{TMDBID: int64Ptr(2701), Path: stringPtr(filepath.Join(mediaRoot, "tv", "b.strm")),
		Kind: stringPtr("strm"), WrittenAt: int64Ptr(1)}
	pending := registry.Artifact{TMDBID: int64Ptr(2701), Path: stringPtr(filepath.Join(mediaRoot, "tv", "c.strm")),
		Kind: stringPtr("strm"), WrittenAt: int64Ptr(1), Scanned: boolPtr(false)}
	scanned := registry.Artifact{TMDBID: int64Ptr(2701), Path: stringPtr(filepath.Join(mediaRoot, "tv", "d.strm")),
		Kind: stringPtr("strm"), WrittenAt: int64Ptr(1), Scanned: boolPtr(true)}
	for _, artifact := range []*registry.Artifact{&unknown, &pending, &scanned} {
		if err := env.st.WriteArtifact(ctx, artifact); err != nil {
			t.Fatalf("WriteArtifact: %v", err)
		}
	}

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Scan.ScannedUnknown != 2 || report.Scan.ScannedFalse != 1 || report.Scan.ScannedTrue != 1 {
		t.Fatalf("scan = %+v, want null=2 false=1 true=1", report.Scan)
	}
	if !strings.Contains(report.Scan.Note, "NULL") {
		t.Fatalf("scan note = %q, want the three-state explanation", report.Scan.Note)
	}
	if _, err := env.st.ListPendingScan(ctx, 0); err != nil {
		t.Fatalf("ListPendingScan: %v", err)
	}
}

// Acceptance 6: with prune disabled the report says Stale→Pruned is
// unreachable because the config is off, and PruneStale changes nothing.
func TestPruneStaleDisabledExplainsUnreachable(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 3001, registry.StateStale, "陈旧剧")

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Prune.Enabled {
		t.Fatal("prune.Enabled = true, want false")
	}
	if !strings.Contains(report.Prune.Note, "Stale to Pruned transitions disabled") ||
		!strings.Contains(report.Prune.Note, "disabled by configuration") {
		t.Fatalf("prune note = %q, want the explicit unreachable explanation", report.Prune.Note)
	}
	if report.Prune.StaleTitles != 1 {
		t.Fatalf("stale_titles = %d, want 1", report.Prune.StaleTitles)
	}

	stale, err := engine.PruneStale(ctx)
	if err != nil {
		t.Fatalf("PruneStale: %v", err)
	}
	if stale.Enabled || len(stale.Marked) != 0 {
		t.Fatalf("PruneStale = %+v, want disabled with no marks", stale)
	}
	if !strings.Contains(stale.Note, "Stale to Pruned transitions disabled") {
		t.Fatalf("PruneStale note = %q, want the explicit unreachable explanation", stale.Note)
	}
	if got := env.state(t, 3001); got != registry.StateStale {
		t.Fatalf("state = %s, want Stale (unchanged)", got)
	}
}

// Acceptance 7: with prune enabled Stale → Pruned really happens for an
// unfavorited mp4 artifact, and no file is deleted.
func TestPruneStaleEnabledMovesStaleToPruned(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, enabledPruneRules)
	mediaRoot := t.TempDir()
	path := filepath.Join(mediaRoot, "tv", "陈旧剧 (2020)", "陈旧剧 S01E01.mp4")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.seedTitle(t, 3101, registry.StateStale, "陈旧剧")
	env.writeArtifact(t, 3101, path, "mp4", 1)
	// A prune decision needs synced user state: without it the title may be a
	// favorite we have not seen yet, and PruneStale keeps it (like Prune does).
	env.putUserState(t, 3101, boolPtr(false), nil, nil)

	engine := env.newEngine()
	report, err := engine.PruneStale(ctx)
	if err != nil {
		t.Fatalf("PruneStale: %v", err)
	}
	if !report.Enabled || report.Scanned != 1 || len(report.Marked) != 1 {
		t.Fatalf("report = %+v, want enabled with 1 Stale title marked", report)
	}
	if report.Marked[0].From != registry.StateStale || report.Marked[0].To != registry.StatePruned {
		t.Fatalf("step = %+v, want Stale→Pruned", report.Marked[0])
	}
	if got := env.state(t, 3101); got != registry.StatePruned {
		t.Fatalf("state = %s, want Pruned", got)
	}
	if count := env.topicCounts(t)["title.pruned"]; count != 1 {
		t.Fatalf("title.pruned events = %d, want 1", count)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("PruneStale deleted the file: %v", err)
	}
}

// The production incident of 2026-10-27, reproduced with temp directories: 11
// artifact rows written in container view, exactly one file on disk. A dry run
// reports missing=10/ok=1 and --apply marks the 10 broken titles Stale while
// leaving all 11 artifact rows and the one real file untouched.
func TestReconcileProductionIncidentShape(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()

	shows := []string{
		"黑暗荣耀 (2022)",
		"绿灯军团 (2026)",
		"幻视任务 (2026)",
		"把黑夜点燃 (2026)",
		"Doctor X：白色黑手党时代 (2026)",
		"龙珠超：比鲁斯 (2026)",
		"兰香如故 (2026)",
		"命运石之门 (2011)",
		"时光代理人 (2021)",
		"LOST10 (2026)",
		"小城良方 (2026)",
	}
	existing := filepath.Join(mediaRoot, "tv", shows[0], "黑暗荣耀 S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(existing), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, []byte("rk://play\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i, show := range shows {
		tmdbID := int64(5001 + i)
		env.seedTitle(t, tmdbID, registry.StateAvailable, show)
		// The directory carries " (year)"; the file name does not.
		titleOnly := show
		if idx := strings.LastIndex(show, " ("); idx > 0 {
			titleOnly = show[:idx]
		}
		env.writeArtifact(t, tmdbID, "/data/media/tv/"+show+"/"+titleOnly+" S01E01.strm", "strm", 1)
	}

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{
		MediaRoot:  mediaRoot,
		StoredRoot: "/data/media",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Checked != 11 || report.OK != 1 || report.Missing != 10 || report.Mismatch != 0 {
		t.Fatalf("counts = checked:%d ok:%d missing:%d mismatch:%d, want 11/1/10/0",
			report.Checked, report.OK, report.Missing, report.Mismatch)
	}
	if len(report.Actions) != 10 {
		t.Fatalf("actions = %d, want 10 Available→Stale moves", len(report.Actions))
	}
	for _, action := range report.Actions {
		if !action.Applied || action.To != registry.StateStale {
			t.Fatalf("action = %+v, want applied →Stale", action)
		}
	}
	if got := env.state(t, 5001); got != registry.StateAvailable {
		t.Fatalf("title 5001 state = %s, want Available (its file exists)", got)
	}
	for i := 1; i < len(shows); i++ {
		if got := env.state(t, int64(5001+i)); got != registry.StateStale {
			t.Fatalf("title %d state = %s, want Stale", 5001+i, got)
		}
	}
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	if len(artifacts) != 11 {
		t.Fatalf("artifacts = %d, want all 11 rows kept", len(artifacts))
	}
	if _, err := os.Stat(existing); err != nil {
		t.Fatalf("the one existing file disappeared: %v", err)
	}
}

// A missing media root must fail loudly instead of classifying the whole
// library as missing (an unmounted NAS is not an empty library).
func TestReconcileRefusesMissingMediaRoot(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := filepath.Join(t.TempDir(), "not-mounted")
	env.seedTitle(t, 6001, registry.StateAvailable, "缺失剧")
	env.writeArtifact(t, 6001, filepath.Join(mediaRoot, "tv", "x", "x.strm"), "strm", 1)

	engine := env.newEngine()
	if _, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true}); err == nil {
		t.Fatal("ReconcileArtifacts accepted a missing media_root, want an error")
	}
	if got := env.state(t, 6001); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (nothing may be marked on a missing mount)", got)
	}
}

// An existing-but-empty media_root (the shape of a failed bind mount or rclone
// mount) must not let --apply mark the whole library Stale. registry.ValidTransition has no
// Stale→Available edge, so this refusal is the only safe answer.
func TestReconcileRefusesApplyOnEmptyMediaRoot(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()

	ids := make([]int64, 0, 11)
	for i := 0; i < 11; i++ {
		tmdbID := int64(7001 + i)
		ids = append(ids, tmdbID)
		env.seedTitle(t, tmdbID, registry.StateAvailable, fmt.Sprintf("空挂载剧 %d", i))
		env.writeArtifact(t, tmdbID,
			filepath.Join(mediaRoot, "tv", fmt.Sprintf("show%d (2026)", i), fmt.Sprintf("show%d S01E01.strm", i)),
			"strm", 1)
	}

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true})
	if !errors.Is(err, ErrSuspiciousEmptyMediaRoot) {
		t.Fatalf("err = %v, want ErrSuspiciousEmptyMediaRoot", err)
	}
	if report == nil {
		t.Fatal("report = nil, want the counts even on a refusal")
	}
	t.Logf("refused: %v", err)
	if report.Checked != 11 || report.OK != 0 || report.Missing != 11 || report.Mismatch != 0 {
		t.Fatalf("counts = checked:%d ok:%d missing:%d mismatch:%d, want 11/0/11/0",
			report.Checked, report.OK, report.Missing, report.Mismatch)
	}
	if !report.EmptyRootSuspected || report.EmptyRootGuard == "" {
		t.Fatalf("guard = %t/%q, want suspected with an explanation", report.EmptyRootSuspected, report.EmptyRootGuard)
	}
	for _, want := range []string{mediaRoot, "checked=11", "ok=0", "missing=11", "--force"} {
		if !strings.Contains(report.EmptyRootGuard, want) {
			t.Fatalf("guard %q does not mention %q", report.EmptyRootGuard, want)
		}
	}
	// The refusal happens before any planning or writing.
	if len(report.Actions) != 0 || len(report.Skipped) != 0 {
		t.Fatalf("actions/skips = %+v/%+v, want none on a refusal", report.Actions, report.Skipped)
	}
	for _, tmdbID := range ids {
		if got := env.state(t, tmdbID); got != registry.StateAvailable {
			t.Fatalf("title %d state = %s, want Available (refused, nothing written)", tmdbID, got)
		}
	}
	if counts := env.topicCounts(t); len(counts) != 0 {
		t.Fatalf("events = %v, want none on a refusal", counts)
	}
}

// Dry-run half: the same empty mount is warned about before anybody passes
// --apply, and --force is the only way to execute against it.
func TestReconcileEmptyMediaRootWarnsInDryRunAndForceBypasses(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()

	ids := make([]int64, 0, 3)
	for i := 0; i < 3; i++ {
		tmdbID := int64(7101 + i)
		ids = append(ids, tmdbID)
		env.seedTitle(t, tmdbID, registry.StateAvailable, fmt.Sprintf("空挂载剧 %d", i))
		env.writeArtifact(t, tmdbID, filepath.Join(mediaRoot, "tv", fmt.Sprintf("x%d.strm", i)), "strm", 1)
	}
	engine := env.newEngine()

	dry, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !dry.EmptyRootSuspected {
		t.Fatal("dry run did not flag the empty media root")
	}
	if len(dry.Warnings) == 0 || !strings.Contains(strings.Join(dry.Warnings, " "), "may be empty") {
		t.Fatalf("warnings = %v, want the empty-mount warning", dry.Warnings)
	}
	if len(dry.Actions) != 3 || dry.Actions[0].Applied {
		t.Fatalf("actions = %+v, want 3 planned but unapplied", dry.Actions)
	}
	for _, tmdbID := range ids {
		if got := env.state(t, tmdbID); got != registry.StateAvailable {
			t.Fatalf("title %d state = %s, want Available (dry run)", tmdbID, got)
		}
	}

	forced, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true, Force: true})
	if err != nil {
		t.Fatalf("forced apply: %v", err)
	}
	if !forced.Forced {
		t.Fatal("forced = false, want true when --force suppressed the guard")
	}
	if len(forced.Actions) != 3 || !forced.Actions[0].Applied {
		t.Fatalf("actions = %+v, want 3 applied with --force", forced.Actions)
	}
	for _, tmdbID := range ids {
		if got := env.state(t, tmdbID); got != registry.StateStale {
			t.Fatalf("title %d state = %s, want Stale with --force", tmdbID, got)
		}
	}
}

// Stale→Pruned must obey the same rules as lifecycle.Prune: a keep rule (favorite)
// and strm artifacts are skipped with a reason, while an unfavorited mp4 still
// reaches Pruned. Pruned is terminal, so this is the anti-one-way-door guard.
const keepAndPruneRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: true
    rules:
      - name: 收藏永不删
        when: { favorited: true }
        action: keep
      - name: 未收藏淘汰
        when: { favorited: false }
        action: prune
    applies_to: [artifact_mp4]
`

func TestPruneStaleHonoursRulesAndArtifactKind(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, keepAndPruneRules)
	mediaRoot := t.TempDir()

	// 5101: favorite + mp4 → the keep rule wins.
	favoriteMP4 := filepath.Join(mediaRoot, "tv", "收藏剧 (2020)", "收藏剧 S01E01.mp4")
	// 5102: unfavorited + strm → the prune policy excludes strm from eviction.
	strmPath := filepath.Join(mediaRoot, "tv", "strm剧 (2020)", "strm剧 S01E01.strm")
	// 5103: unfavorited + mp4 → the prune rule really applies (no blanket skip).
	evictableMP4 := filepath.Join(mediaRoot, "tv", "可淘汰剧 (2020)", "可淘汰剧 S01E01.mp4")
	for _, path := range []string{favoriteMP4, strmPath, evictableMP4} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	env.seedTitle(t, 5101, registry.StateStale, "收藏剧")
	env.writeArtifact(t, 5101, favoriteMP4, "mp4", 1)
	env.putUserState(t, 5101, boolPtr(true), nil, nil)

	env.seedTitle(t, 5102, registry.StateStale, "strm剧")
	env.writeArtifact(t, 5102, strmPath, "strm", 1)
	env.putUserState(t, 5102, boolPtr(false), nil, nil)

	env.seedTitle(t, 5103, registry.StateStale, "可淘汰剧")
	env.writeArtifact(t, 5103, evictableMP4, "mp4", 1)
	env.putUserState(t, 5103, boolPtr(false), nil, nil)

	engine := env.newEngine()
	report, err := engine.PruneStale(ctx)
	if err != nil {
		t.Fatalf("PruneStale: %v", err)
	}
	if !report.Enabled || report.Scanned != 3 {
		t.Fatalf("report = %+v, want enabled with 3 scanned", report)
	}
	if len(report.Marked) != 1 || report.Marked[0].TMDBID != 5103 {
		t.Fatalf("marked = %+v, want only the unfavorited mp4 (5103)", report.Marked)
	}
	if len(report.Skipped) != 2 {
		t.Fatalf("skipped = %+v, want the favorite and the strm recorded", report.Skipped)
	}
	t.Logf("PruneStale: scanned=%d marked=%d skipped=%d", report.Scanned, len(report.Marked), len(report.Skipped))
	reasons := make(map[int64]string, len(report.Skipped))
	for _, skip := range report.Skipped {
		reasons[skip.TMDBID] = skip.Reason
	}
	if !strings.Contains(reasons[5101], "keep rule") {
		t.Fatalf("favorite skip reason = %q, want the keep-rule explanation", reasons[5101])
	}
	if !strings.Contains(reasons[5102], "no mp4 artifact") || !strings.Contains(reasons[5102], "strm") {
		t.Fatalf("strm skip reason = %q, want the MP4 eligibility explanation", reasons[5102])
	}
	if got := env.state(t, 5101); got != registry.StateStale {
		t.Fatalf("favorite state = %s, want Stale (keep rule)", got)
	}
	if got := env.state(t, 5102); got != registry.StateStale {
		t.Fatalf("strm state = %s, want Stale (kind not eligible)", got)
	}
	if got := env.state(t, 5103); got != registry.StatePruned {
		t.Fatalf("unfavorited mp4 state = %s, want Pruned", got)
	}
	for _, path := range []string{favoriteMP4, strmPath, evictableMP4} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("PruneStale deleted %q: %v", path, err)
		}
	}
}

// artifact.missing must record the pre-transition state. Reading
// title.State after e.transition produced {from:Stale,to:Stale}, which makes the
// reason event lie about the move it explains.
func TestReconcileArtifactMissingEventRecordsPreTransitionState(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 7201, registry.StateAvailable, "缺失剧")
	env.writeArtifact(t, 7201, filepath.Join(mediaRoot, "tv", "x", "x S01E01.strm"), "strm", 1)

	engine := env.newEngine()
	if _, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, Apply: true}); err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}

	var found bool
	for _, event := range env.events(t) {
		if event.Topic == nil || *event.Topic != "artifact.missing" {
			continue
		}
		found = true
		if event.Payload == nil {
			t.Fatal("artifact.missing payload is NULL")
		}
		var payload struct {
			TMDBID int64  `json:"tmdb_id"`
			From   string `json:"from"`
			To     string `json:"to"`
		}
		if err := json.Unmarshal([]byte(*event.Payload), &payload); err != nil {
			t.Fatalf("decode artifact.missing payload %q: %v", *event.Payload, err)
		}
		if payload.TMDBID != 7201 {
			t.Fatalf("payload tmdb_id = %d, want 7201", payload.TMDBID)
		}
		if payload.From != registry.StateAvailable.String() {
			t.Fatalf("payload from = %q, want %q (pre-transition state)", payload.From, registry.StateAvailable)
		}
		if payload.To != registry.StateStale.String() {
			t.Fatalf("payload to = %q, want %q", payload.To, registry.StateStale)
		}
	}
	if !found {
		t.Fatal("no artifact.missing event was written")
	}
}

// os.Stat follows symbolic links, so the string containment check
// alone reported ok for a link inside the library that points outside it. The
// resolved target must be checked too; both a file link and a directory link
// are mismatches.
func TestReconcileSymlinkEscapeIsMismatch(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	mediaRoot := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	outsideDir := filepath.Join(outside, "mounted")
	for _, dir := range []string{mediaRoot, outsideDir, filepath.Join(mediaRoot, "tv")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(outside, "secret.strm")
	if err := os.WriteFile(secret, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "episode.strm"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	fileLink := filepath.Join(mediaRoot, "tv", "link.strm")
	if err := os.Symlink(secret, fileLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	dirLink := filepath.Join(mediaRoot, "tv2")
	if err := os.Symlink(outsideDir, dirLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 7301, registry.StateAvailable, "文件链接剧")
	env.writeArtifact(t, 7301, fileLink, "strm", 1)
	env.seedTitle(t, 7302, registry.StateAvailable, "目录链接剧")
	env.writeArtifact(t, 7302, filepath.Join(dirLink, "episode.strm"), "strm", 1)

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Checked != 2 || report.OK != 0 || report.Missing != 0 || report.Mismatch != 2 {
		t.Fatalf("counts = checked:%d ok:%d missing:%d mismatch:%d, want 2/0/0/2 (items: %+v)",
			report.Checked, report.OK, report.Missing, report.Mismatch, report.Items)
	}
	for _, item := range report.Items {
		t.Logf("artifact %d: verdict=%s resolved=%q reason=%q", item.ArtifactID, item.Verdict, item.Resolved, item.Reason)
		if item.Verdict != ArtifactVerdictMismatch {
			t.Fatalf("artifact %d verdict = %s (%s), want mismatch", item.ArtifactID, item.Verdict, item.Reason)
		}
		if !strings.Contains(item.Reason, "symbolic link") && !strings.Contains(item.Reason, "escapes media_root") {
			t.Fatalf("artifact %d reason = %q, want the symlink escape explanation", item.ArtifactID, item.Reason)
		}
	}
	if got := env.state(t, 7301); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (mismatch never migrates)", got)
	}
}
