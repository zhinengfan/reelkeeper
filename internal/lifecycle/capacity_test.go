package lifecycle

// Capacity accounting and physical cleanup, all in isolated
// directories. Cleanup executes an existing Pruned decision; these tests pin the
// preview/apply split, the protected files, interruption convergence and the
// mount/permission guards.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type cleanupFixture struct {
	env            *testEnv
	root           string
	prunedID       int64
	keptID         int64
	prunedMP4      string
	prunedStrm     string
	prunedStrmSize int64
	missing        string
	keptMP4        string
	unowned        string
	symlink        string
}

// seedCleanupFixture creates:
//   - a Pruned title with one mp4 (1000 B), one strm (100 B) and one missing
//     registration, and synced user_state + a source row;
//   - an Available title with a 2000 B mp4;
//   - one unowned file and one symlink under movies/.
func seedCleanupFixture(t *testing.T) *cleanupFixture {
	t.Helper()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	f := &cleanupFixture{env: env, root: root, prunedID: 7101, keptID: 7102}
	env.seedTitle(t, f.prunedID, registry.StatePruned, "清理剧")
	prunedTitle := env.titleOf(t, f.prunedID)
	env.seedEpisode(t, f.prunedID, 1, 1, "materialized")
	f.prunedMP4 = filepath.Join(root, "tv", "清理剧 (2020)", "清理剧 S01E01.mp4")
	writeFile(t, f.prunedMP4, strings.Repeat("m", 1000))
	env.seedEpisodeArtifact(t, f.prunedID, 1, 1, f.prunedMP4, "mp4")
	env.seedEpisode(t, f.prunedID, 1, 2, "materialized")
	f.prunedStrm = expectedStrm(t, root, prunedTitle, 1, 2)
	strmBody := stableStrm(f.prunedID, 1, 2)
	writeFile(t, f.prunedStrm, strmBody)
	f.prunedStrmSize = int64(len(strmBody))
	env.seedEpisodeArtifact(t, f.prunedID, 1, 2, f.prunedStrm, "strm")
	env.seedEpisode(t, f.prunedID, 1, 3, "materialized")
	f.missing = expectedStrm(t, root, prunedTitle, 1, 3)
	env.seedEpisodeArtifact(t, f.prunedID, 1, 3, f.missing, "strm")
	env.putUserState(t, f.prunedID, boolPtr(true), intPtr(1), int64Ptr(1700000000))
	kind, locator, priority := "cms", "siteA|77", 5
	if _, err := env.st.UpsertSource(context.Background(), &registry.Source{
		TMDBID: int64Ptr(f.prunedID), Kind: &kind, Locator: &locator,
		Alive: boolPtr(true), Priority: &priority,
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}

	env.seedTitle(t, f.keptID, registry.StateAvailable, "保留剧")
	env.seedEpisode(t, f.keptID, 1, 1, "materialized")
	f.keptMP4 = filepath.Join(root, "tv", "保留剧 (2020)", "保留剧 S01E01.mp4")
	writeFile(t, f.keptMP4, strings.Repeat("k", 2000))
	env.seedEpisodeArtifact(t, f.keptID, 1, 1, f.keptMP4, "mp4")

	f.unowned = filepath.Join(root, "movies", "external.mp4")
	writeFile(t, f.unowned, strings.Repeat("u", 500))
	f.symlink = filepath.Join(root, "movies", "link.mp4")
	if err := os.Symlink(f.unowned, f.symlink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	return f
}

func (f *cleanupFixture) engine(t *testing.T) *Engine {
	t.Helper()
	return f.env.newEngine()
}

// previewCleanup runs the dry-run and returns its plan, which is the only
// permission an apply accepts.
func previewCleanup(t *testing.T, engine *Engine, opts LibraryCleanupOptions) (*LibraryCleanupReport, *CleanupPlan) {
	t.Helper()
	opts.Apply = false
	opts.Plan = nil
	report, err := engine.CleanupLibrary(context.Background(), opts)
	if err != nil {
		t.Fatalf("cleanup preview: %v", err)
	}
	if report.Plan == nil {
		t.Fatal("cleanup preview returned no plan")
	}
	return report, report.Plan
}

func applyCleanup(t *testing.T, engine *Engine, opts LibraryCleanupOptions, plan *CleanupPlan) *LibraryCleanupReport {
	t.Helper()
	opts.Apply = true
	opts.Plan = plan
	report, err := engine.CleanupLibrary(context.Background(), opts)
	if err != nil {
		t.Fatalf("cleanup apply: %v", err)
	}
	return report
}

func TestLibraryCapacitySeparatesFilesystemManagedAndUnowned(t *testing.T) {
	f := seedCleanupFixture(t)
	report, err := f.engine(t).LibraryCapacity(context.Background(), LibraryCapacityOptions{MediaRoot: f.root})
	if err != nil {
		t.Fatalf("LibraryCapacity: %v", err)
	}
	if report.RegistryRows != 4 {
		t.Fatalf("registry_rows = %d, want 4", report.RegistryRows)
	}
	presentBytes := int64(1000) + f.prunedStrmSize + 2000
	if report.Present.Files != 3 || report.Present.Bytes != presentBytes {
		t.Fatalf("present = %+v, want 3 files / %d B", report.Present, presentBytes)
	}
	if report.Missing.Files != 1 || report.Mismatch.Files != 0 {
		t.Fatalf("missing/mismatch = %d/%d, want 1/0", report.Missing.Files, report.Mismatch.Files)
	}
	if report.ManagedByKind["mp4"].Bytes != 3000 || report.ManagedByKind["strm"].Bytes != f.prunedStrmSize {
		t.Fatalf("by_kind = %+v", report.ManagedByKind)
	}
	if report.ManagedByTitleState[registry.StatePruned.String()].Bytes != 1000+f.prunedStrmSize {
		t.Fatalf("by_state Pruned = %+v", report.ManagedByTitleState[registry.StatePruned.String()])
	}
	if report.ReclaimablePruned.Files != 1 || report.ReclaimablePruned.Bytes != f.prunedStrmSize {
		t.Fatalf("reclaimable_pruned = %+v, want only the evidence-backed strm / %d B", report.ReclaimablePruned, f.prunedStrmSize)
	}
	if report.ProtectedPruned.Files != 1 || report.ProtectedPruned.Bytes != 1000 {
		t.Fatalf("protected_pruned = %+v, want the mp4 without write proof / 1000 B", report.ProtectedPruned)
	}
	if report.ProtectedPrunedByReason[EvidenceMP4NoWriteProof].Bytes != 1000 {
		t.Fatalf("protected_pruned_by_reason = %+v", report.ProtectedPrunedByReason)
	}
	if report.Unowned.Files != 1 || report.Unowned.Bytes != 500 {
		t.Fatalf("unowned = %+v, want 1 file / 500 B", report.Unowned)
	}
	if report.Symlinks != 1 {
		t.Fatalf("symlinks = %d, want 1", report.Symlinks)
	}
	if report.MediaTree.Files != 4 || report.MediaTree.Bytes != 1000+f.prunedStrmSize+2000+500 {
		t.Fatalf("media_tree = %+v, want 4 files / %d B", report.MediaTree, 1000+f.prunedStrmSize+2000+500)
	}
	if runtime.GOOS != "linux" {
		if report.FileSystem.Err == "" {
			t.Fatal("expected volume statistics to be unavailable on this platform")
		}
		return
	}
	if report.FileSystem.Err != "" {
		t.Fatalf("filesystem stat failed: %s", report.FileSystem.Err)
	}
	if report.FileSystem.TotalBytes <= 0 || report.FileSystem.FreeBytes < 0 {
		t.Fatalf("filesystem = %+v", report.FileSystem)
	}
}

func TestLibraryCleanupDryRunPlansOnlyPrunedRegisteredFiles(t *testing.T) {
	f := seedCleanupFixture(t)
	report, err := f.engine(t).CleanupLibrary(context.Background(), LibraryCleanupOptions{MediaRoot: f.root})
	if err != nil {
		t.Fatalf("CleanupLibrary: %v", err)
	}
	if !report.DryRun || report.PrunedTitles != 1 {
		t.Fatalf("report = %+v, want one pruned title in dry-run", report)
	}
	if report.CandidateFiles != 1 || report.CandidateBytes != f.prunedStrmSize || report.RowOnly != 1 {
		t.Fatalf("candidates = files:%d bytes:%d rowOnly:%d, want 1/%d/1",
			report.CandidateFiles, report.CandidateBytes, report.RowOnly, f.prunedStrmSize)
	}
	deletes := cleanupActions(report, CleanupActionDeleteFile)
	if len(deletes) != 1 || !strings.EqualFold(deletes[0].Kind, "strm") {
		t.Fatalf("delete actions = %+v, want only the evidence-backed strm", deletes)
	}
	if len(cleanupActions(report, CleanupActionSkip)) == 0 {
		t.Fatalf("mp4 protection not reported: %+v", report.Actions)
	}
	if len(report.Plan.Entries) != 2 {
		t.Fatalf("plan entries = %+v, want strm + row-only", report.Plan.Entries)
	}
	for _, action := range report.Actions {
		if action.Applied {
			t.Fatalf("dry-run action marked applied: %+v", action)
		}
	}
	// No side effects.
	for _, path := range []string{f.prunedMP4, f.prunedStrm, f.keptMP4, f.unowned} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("dry-run removed %q: %v", path, statErr)
		}
	}
	rows, err := f.env.st.ListArtifacts(context.Background(), 0)
	if err != nil || len(rows) != 4 {
		t.Fatalf("artifacts = %d (err=%v), want 4 untouched", len(rows), err)
	}
	if report.UnownedFiles != 1 || len(report.ProtectedSamples) == 0 {
		t.Fatalf("unowned protection not reported: %+v", report)
	}
}

func TestLibraryCleanupApplyDeletesPrunedAndPreservesEverythingElse(t *testing.T) {
	f := seedCleanupFixture(t)
	engine := f.engine(t)
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: f.root})
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: f.root}, plan)
	if report.DeletedFiles != 1 || report.DeletedBytes != f.prunedStrmSize || report.RemovedRows != 2 {
		t.Fatalf("apply = deleted:%d bytes:%d rows:%d, want 1/%d/2",
			report.DeletedFiles, report.DeletedBytes, report.RemovedRows, f.prunedStrmSize)
	}
	if report.EpisodesReset != 2 {
		t.Fatalf("episodes_reset = %d, want 2 (strm and missing row lost their registrations)", report.EpisodesReset)
	}
	if report.Failed != 0 {
		t.Fatalf("failures = %d (%+v)", report.Failed, report.Actions)
	}
	for _, path := range []string{f.prunedStrm, f.missing} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("%q should be gone: %v", path, statErr)
		}
	}
	for _, path := range []string{f.prunedMP4, f.keptMP4, f.unowned} {
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatalf("protected file %q was touched: %v", path, statErr)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("cleanup changed permissions of %q: %04o", path, info.Mode().Perm())
		}
	}
	if target, err := os.Readlink(f.symlink); err != nil || target != f.unowned {
		t.Fatalf("symlink changed: %q / %v", target, err)
	}
	rows, err := f.env.st.ListArtifacts(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("artifacts = %+v, want the protected mp4 row plus the Available title", rows)
	}
	wantStates := map[int]string{1: "materialized", 2: "missing", 3: "missing"}
	for episode, want := range wantStates {
		if got := f.env.episodeState(t, f.prunedID, 1, episode); got != want {
			t.Fatalf("pruned E%02d state = %q, want %q", episode, got, want)
		}
	}
	if got := f.env.episodeState(t, f.keptID, 1, 1); got != "materialized" {
		t.Fatalf("kept episode state = %q, want materialized", got)
	}
	if got := f.env.state(t, f.prunedID); got != registry.StatePruned {
		t.Fatalf("title state = %s, want Pruned untouched", got)
	}
	user, found, err := f.env.aux.GetUserState(context.Background(), f.prunedID)
	if err != nil || !found || user.Favorited == nil || !*user.Favorited {
		t.Fatalf("user_state changed: %+v found=%t err=%v", user, found, err)
	}
	sources, err := f.env.aux.ListSourcesByTitle(context.Background(), f.prunedID)
	if err != nil || len(sources) != 1 {
		t.Fatalf("source rows = %d (err=%v), want 1", len(sources), err)
	}

	// Re-applying the same plan converges: removed entries no longer match, the
	// protected mp4 stays outside the plan.
	again := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: f.root}, plan)
	if len(again.Actions) != 0 || again.RemainingRows != 0 || again.RemainingGaps != 0 {
		t.Fatalf("second cleanup = %+v, want row convergence with the protected mp4 left", again)
	}
	if again.RemainingFiles != 1 {
		t.Fatalf("remaining files = %d, want the protected mp4", again.RemainingFiles)
	}
}

func TestLibraryCleanupProtectsForeignStrmAndSymlinks(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 7201, registry.StatePruned, "保护清理剧")
	title := env.titleOf(t, 7201)
	// Registered strm whose content was replaced by the user.
	replaced := expectedStrm(t, root, title, 1, 1)
	writeFile(t, replaced, "USER FILE, NOT A STRM")
	env.seedEpisode(t, 7201, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 7201, 1, 1, replaced, "strm")
	// Registered path that is a symlink to an external file.
	realFile := filepath.Join(root, "movies", "real.mp4")
	writeFile(t, realFile, "REAL MEDIA")
	linkPath := filepath.Join(root, "movies", "linked.mp4")
	if err := os.Symlink(realFile, linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	env.seedEpisodeArtifact(t, 7201, 1, 2, linkPath, "mp4")

	engine := env.newEngine()
	preview, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if got := cleanupActions(preview, CleanupActionSkip); len(got) != 2 {
		t.Fatalf("preview skip actions = %d, want 2 (%+v)", len(got), preview.Actions)
	}
	if preview.DeletedFiles != 0 || preview.Failed != 0 || len(plan.Entries) != 0 {
		t.Fatalf("protected preview = %+v plan=%+v, want no plan entries", preview, plan)
	}
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root, Force: true}, plan)
	if report.DeletedFiles != 0 || report.Failed != 0 {
		t.Fatalf("protected files were deleted/failed: %+v", report)
	}
	if body, err := os.ReadFile(replaced); err != nil || !strings.Contains(string(body), "USER FILE") {
		t.Fatalf("foreign strm changed: %q (%v)", body, err)
	}
	if body, err := os.ReadFile(realFile); err != nil || string(body) != "REAL MEDIA" {
		t.Fatalf("symlink target changed: %q (%v)", body, err)
	}
	if target, err := os.Readlink(linkPath); err != nil || target != realFile {
		t.Fatalf("symlink changed: %q (%v)", target, err)
	}
	if rows, _ := env.st.ListArtifacts(ctx, 0); len(rows) != 2 {
		t.Fatalf("rows = %d, want both protected rows kept", len(rows))
	}
}

func TestLibraryCleanupRefusesEmptyMountUnlessForced(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 7301, registry.StatePruned, "空挂载剧")
	title := env.titleOf(t, 7301)
	env.seedEpisode(t, 7301, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 7301, 1, 1, expectedStrm(t, root, title, 1, 1), "strm")

	engine := env.newEngine()
	preview, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if !preview.EmptyRootSuspected || len(preview.Actions) == 0 {
		t.Fatalf("empty mount not guarded: %+v", preview)
	}
	_, err := engine.CleanupLibrary(ctx, LibraryCleanupOptions{MediaRoot: root, Apply: true, Plan: plan})
	if !errors.Is(err, ErrSuspiciousEmptyMediaRoot) {
		t.Fatalf("apply err = %v, want ErrSuspiciousEmptyMediaRoot", err)
	}
	if rows, _ := env.st.ListArtifacts(ctx, 0); len(rows) != 1 {
		t.Fatalf("refused apply changed the registry: %d rows", len(rows))
	}
	forced := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root, Force: true}, plan)
	if forced.RemovedRows != 1 || forced.EpisodesReset != 1 {
		t.Fatalf("forced apply = %+v, want row+episode cleanup", forced)
	}
	if got := env.episodeState(t, 7301, 1, 1); got != "missing" {
		t.Fatalf("episode state = %q, want missing", got)
	}
}

func TestLibraryCleanupMissingRoot(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	if _, err := env.newEngine().CleanupLibrary(context.Background(), LibraryCleanupOptions{
		MediaRoot: filepath.Join(t.TempDir(), "not-mounted"), Apply: true,
	}); err == nil {
		t.Fatal("cleanup accepted a missing media root")
	}
}

// failingCleanupStore fails registration deletion once, to simulate a crash
// after the file was unlinked but before the row was removed.
type failingCleanupStore struct {
	*store.Store
	failDeletes bool
}

func (s *failingCleanupStore) DeleteUnprotectedArtifactChecked(ctx context.Context, expected registry.Artifact) (bool, error) {
	if s.failDeletes {
		return false, fmt.Errorf("simulated crash before row removal")
	}
	return s.Store.DeleteUnprotectedArtifactChecked(ctx, expected)
}

func TestLibraryCleanupInterruptedThenConverges(t *testing.T) {
	ctx := context.Background()
	f := seedCleanupFixture(t)
	_, plan := previewCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root})
	failing := &failingCleanupStore{Store: f.env.st, failDeletes: true}
	engine := New(failing, f.env.rules,
		WithUserStates(f.env.aux), WithArtifacts(f.env.aux), WithSourceRows(f.env.aux))
	first := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: f.root}, plan)
	if first.DeletedFiles != 1 || first.RemovedRows != 0 || first.Failed == 0 {
		t.Fatalf("first cleanup = %+v, want the strm deleted and row removal failed", first)
	}
	if _, statErr := os.Stat(f.prunedMP4); statErr != nil {
		t.Fatalf("protected mp4 disappeared: %v", statErr)
	}
	if _, statErr := os.Stat(f.prunedStrm); !os.IsNotExist(statErr) {
		t.Fatalf("pruned strm still exists after delete stage: %v", statErr)
	}
	if rows, _ := f.env.aux.ListArtifactsByTitle(ctx, f.prunedID); len(rows) != 3 {
		t.Fatalf("rows = %d, want the 3 pruned rows kept after the interruption", len(rows))
	}

	second := applyCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root}, plan)
	if second.RemovedRows != 2 || second.DeletedFiles != 0 {
		t.Fatalf("second cleanup = %+v, want only row cleanup", second)
	}
	if rows, _ := f.env.aux.ListArtifactsByTitle(ctx, f.prunedID); len(rows) != 1 {
		t.Fatalf("rows = %d after retry, want only the protected mp4", len(rows))
	}
	wantStates := map[int]string{1: "materialized", 2: "missing", 3: "missing"}
	for episode, want := range wantStates {
		if got := f.env.episodeState(t, f.prunedID, 1, episode); got != want {
			t.Fatalf("E%02d state = %q, want %q", episode, got, want)
		}
	}
	third := applyCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root}, plan)
	if len(third.Actions) != 0 || third.SkippedOffPlan == 0 {
		t.Fatalf("third cleanup = %+v, want no actions (mp4 outside plan)", third)
	}
}

func TestLibraryCleanupPermissionFailureRetainsRow(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: directory write permission cannot block unlink")
	}
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 7401, registry.StatePruned, "权限剧")
	env.seedTitle(t, 7402, registry.StateAvailable, "保留剧")
	dir := filepath.Join(root, "tv", "权限剧 (2020)")
	title := env.titleOf(t, 7401)
	path := expectedStrm(t, root, title, 1, 1)
	writeFile(t, path, stableStrm(7401, 1, 1))
	env.seedEpisode(t, 7401, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 7401, 1, 1, path, "strm")
	// An unrelated available file keeps the whole-table mount guard quiet.
	env.seedEpisode(t, 7402, 1, 1, "materialized")
	keep := filepath.Join(root, "tv", "保留剧 (2020)", "保留剧 S01E01.mp4")
	writeFile(t, keep, "k")
	env.seedEpisodeArtifact(t, 7402, 1, 1, keep, "mp4")

	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if report.DeletedFiles != 0 || report.Failed != 1 {
		t.Fatalf("report = %+v, want one permission failure", report)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file disappeared despite permission failure: %v", statErr)
	}
	if rows, _ := env.st.ListArtifacts(ctx, 0); len(rows) != 2 {
		t.Fatalf("rows = %d, want the failed row kept", len(rows))
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	retry := applyCleanup(t, env.newEngine(), LibraryCleanupOptions{MediaRoot: root}, plan)
	if retry.DeletedFiles != 1 || retry.Failed != 0 {
		t.Fatalf("retry = %+v, want the file deleted", retry)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("file still exists after retry: %v", statErr)
	}
}

func TestLibraryCleanupRechecksChangedStrm(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 7501, registry.StatePruned, "替换剧")
	title := env.titleOf(t, 7501)
	path := expectedStrm(t, root, title, 1, 1)
	writeFile(t, path, stableStrm(7501, 1, 1))
	env.seedEpisode(t, 7501, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 7501, 1, 1, path, "strm")
	guard, err := newLibraryRootGuard(root)
	if err != nil {
		t.Fatal(err)
	}
	plan := &cleanupPlan{
		mediaRoot:     root,
		guard:         guard,
		store:         env.st,
		report:        &LibraryCleanupReport{},
		deleteOutcome: map[int64]string{},
	}
	plan.report.Actions = []CleanupAction{{
		Action: CleanupActionDeleteFile, TMDBID: 7501, Season: 1, Episode: 1,
		ArtifactID: 1, Path: path, RegistryPath: path, Kind: "strm",
	}}
	// Another work's legitimate RK URL is now at the path.
	if err := os.WriteFile(path, []byte(stableStrm(9999, 1, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	plan.applyDeletes(ctx)
	if plan.report.Actions[0].Applied || plan.report.ActionsSkipped != 1 {
		t.Fatalf("replaced strm was deleted: %+v", plan.report)
	}
	if body, _ := os.ReadFile(path); !strings.Contains(string(body), "tmdb=9999") {
		t.Fatalf("replaced strm was modified: %q", body)
	}
}

func cleanupActions(report *LibraryCleanupReport, action string) []CleanupAction {
	var out []CleanupAction
	for _, item := range report.Actions {
		if item.Action == action {
			out = append(out, item)
		}
	}
	return out
}

func TestLibraryCleanupIgnoresNonPrunedStates(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 7601, registry.StateStale, "陈旧但未 Pruned")
	path := filepath.Join(root, "tv", "陈旧但未 Pruned (2020)", "陈旧但未 Pruned S01E01.mp4")
	writeFile(t, path, strings.Repeat("s", 300))
	env.seedEpisode(t, 7601, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 7601, 1, 1, path, "mp4")

	engine := env.newEngine()
	report, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if len(report.Actions) != 0 || len(plan.Entries) != 0 {
		t.Fatalf("non-Pruned title was cleaned: %+v", report)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("Stale file was touched: %v", statErr)
	}
	if rows, _ := env.st.ListArtifacts(ctx, 0); len(rows) != 1 {
		t.Fatalf("rows = %d, want the Stale row kept", len(rows))
	}
	applied := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if len(applied.Actions) != 0 || applied.DeletedFiles != 0 {
		t.Fatalf("non-Pruned title was cleaned on apply: %+v", applied)
	}
}

func TestLibraryCapacityExcludesSymlinkArtifactsFromPresent(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 7701, registry.StatePruned, "链接产物剧")
	target := filepath.Join(root, "movies", "real.mp4")
	writeFile(t, target, strings.Repeat("r", 700))
	link := filepath.Join(root, "tv", "链接产物剧 (2020)", "链接产物剧 S01E01.mp4")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	env.seedEpisode(t, 7701, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 7701, 1, 1, link, "mp4")

	report, err := env.newEngine().LibraryCapacity(context.Background(), LibraryCapacityOptions{MediaRoot: root})
	if err != nil {
		t.Fatalf("LibraryCapacity: %v", err)
	}
	if report.SymlinkArtifacts != 1 {
		t.Fatalf("symlink_artifacts = %d, want 1", report.SymlinkArtifacts)
	}
	if report.Present.Files != 0 || report.ReclaimablePruned.Files != 0 {
		t.Fatalf("symlink artifact counted as present/reclaimable: %+v reclaimable=%+v",
			report.Present, report.ReclaimablePruned)
	}
	if report.Unowned.Files != 1 || report.Unowned.Bytes != 700 {
		t.Fatalf("unowned target = %+v, want the real file counted once", report.Unowned)
	}
}

func TestLibraryCleanupRechecksRegistrationBeforeUnlink(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 7801, registry.StatePruned, "登记变化剧")
	path := filepath.Join(root, "tv", "登记变化剧 (2020)", "登记变化剧 S01E01.mp4")
	writeFile(t, path, strings.Repeat("r", 100))
	env.seedEpisode(t, 7801, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 7801, 1, 1, path, "mp4")
	guard, err := newLibraryRootGuard(root)
	if err != nil {
		t.Fatal(err)
	}
	plan := &cleanupPlan{
		mediaRoot:     root,
		guard:         guard,
		store:         env.st,
		report:        &LibraryCleanupReport{},
		deleteOutcome: map[int64]string{},
	}
	plan.report.Actions = []CleanupAction{{
		Action: CleanupActionDeleteFile, TMDBID: 7801, Season: 1, Episode: 1,
		ArtifactID: 1, Path: path, RegistryPath: path, Kind: "mp4",
	}}
	// The registration disappears between preview and apply (e.g. reconcile ran).
	rows, err := env.st.ListArtifactsByPath(ctx, path)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %d (err=%v)", len(rows), err)
	}
	if removed, err := env.st.DeleteArtifactChecked(ctx, rows[0]); err != nil || !removed {
		t.Fatalf("remove row: %v/%v", removed, err)
	}
	plan.applyDeletes(ctx)
	if plan.report.Actions[0].Applied || plan.report.ActionsSkipped != 1 {
		t.Fatalf("row-less file was deleted: %+v", plan.report)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file was deleted after its registration changed: %v", statErr)
	}
}

func TestLibraryCleanupProtectsPrunedMovieMP4WithoutWriteProof(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	now := int64(1)
	name := "清理电影"
	if err := env.st.CreateTitle(ctx, &registry.Title{
		TMDBID: 7901, MediaType: "movie", NameZH: &name,
		State: registry.StatePruned, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	path := filepath.Join(root, "movies", "清理电影 (2020).mp4")
	writeFile(t, path, strings.Repeat("m", 123))
	tmdb, kind, written := int64(7901), "mp4", int64(1)
	if err := env.st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: &tmdb, Path: &path, Kind: &kind, WrittenAt: &written,
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}
	engine := env.newEngine()
	preview, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if len(preview.Plan.Entries) != 0 || len(plan.Entries) != 0 {
		t.Fatalf("mp4 without write proof entered the plan: %+v", preview.Plan)
	}
	if got := cleanupActions(preview, CleanupActionSkip); len(got) != 1 {
		t.Fatalf("preview skip actions = %d, want mp4 protection", len(got))
	}
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root, Force: true}, plan)
	if report.DeletedFiles != 0 || report.RemovedRows != 0 {
		t.Fatalf("movie mp4 was cleaned without proof: %+v", report)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("protected movie mp4 disappeared: %v", statErr)
	}
}

func TestLibraryCleanupPlanProtectsReplacedStrm(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 8001, registry.StatePruned, "替换归属剧")
	title := env.titleOf(t, 8001)
	path := expectedStrm(t, root, title, 1, 1)
	writeFile(t, path, stableStrm(8001, 1, 1))
	env.seedEpisode(t, 8001, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 8001, 1, 1, path, "strm")
	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})

	// Another work+episode's legitimate RK URL now sits at the planned path.
	writeFile(t, path, stableStrm(9999, 1, 7))
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if report.DeletedFiles != 0 || report.RemovedRows != 0 {
		t.Fatalf("another work's strm was deleted: %+v", report)
	}
	skip := findCleanupSkip(report, "strm IDs differ from registration")
	if skip == nil {
		t.Fatalf("plan does not report the ownership mismatch: %+v", report.Actions)
	}
	if body, _ := os.ReadFile(path); !strings.Contains(string(body), "tmdb=9999") {
		t.Fatalf("replacement file was modified: %q", body)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 8001); len(rows) != 1 {
		t.Fatalf("rows = %d, want the registration kept", len(rows))
	}
}

func TestLibraryCleanupPlanDoesNotDeleteNewlyPruned(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 8101, registry.StatePruned, "预览内剧")
	titleA := env.titleOf(t, 8101)
	pathA := expectedStrm(t, root, titleA, 1, 1)
	writeFile(t, pathA, stableStrm(8101, 1, 1))
	env.seedEpisode(t, 8101, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 8101, 1, 1, pathA, "strm")

	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})

	// A title becomes Pruned after the preview; it must not be swept in.
	env.seedTitle(t, 8102, registry.StatePruned, "预览外剧")
	titleB := env.titleOf(t, 8102)
	pathB := expectedStrm(t, root, titleB, 1, 1)
	writeFile(t, pathB, stableStrm(8102, 1, 1))
	env.seedEpisode(t, 8102, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 8102, 1, 1, pathB, "strm")

	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if report.DeletedFiles != 1 || report.SkippedOffPlan == 0 {
		t.Fatalf("report = %+v, want only the previewed file and an off-plan count", report)
	}
	if _, statErr := os.Stat(pathA); !os.IsNotExist(statErr) {
		t.Fatalf("previewed file still exists: %v", statErr)
	}
	if _, statErr := os.Stat(pathB); statErr != nil {
		t.Fatalf("newly Pruned file was deleted: %v", statErr)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 8102); len(rows) != 1 {
		t.Fatalf("newly Pruned row = %d, want kept", len(rows))
	}
}

func findCleanupSkip(report *LibraryCleanupReport, fragment string) *CleanupAction {
	for i := range report.Actions {
		if report.Actions[i].Action == CleanupActionSkip && strings.Contains(report.Actions[i].Reason, fragment) {
			return &report.Actions[i]
		}
	}
	return nil
}

// TestLibraryCleanupRowOnlyPlanNeverDeletesReappearedFile is the reported gap:
// a registration that was missing at preview time must not be turned into a
// deletion when a strm with the same coordinates reappears before apply.
func TestLibraryCleanupRowOnlyPlanNeverDeletesReappearedFile(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 8301, registry.StatePruned, "重长剧")
	title := env.titleOf(t, 8301)
	path := expectedStrm(t, root, title, 1, 1)
	env.seedEpisode(t, 8301, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 8301, 1, 1, path, "strm")

	engine := env.newEngine()
	preview, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if len(plan.Entries) != 1 || plan.Entries[0].Action != CleanupPlanActionRemoveRegistration {
		t.Fatalf("plan = %+v, want one row-only entry", plan.Entries)
	}
	if preview.DeletedFiles != 0 || preview.CandidateFiles != 0 {
		t.Fatalf("preview = %+v, want no deletion candidate", preview)
	}

	// The file reappears with the very coordinates the registration names.
	writeFile(t, path, stableStrm(8301, 1, 1))
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if report.DeletedFiles != 0 || report.RemovedRows != 0 {
		t.Fatalf("row-only plan deleted the reappeared file/row: %+v", report)
	}
	skip := findCleanupSkip(report, "plan only permits removing a missing file registration")
	if skip == nil {
		t.Fatalf("report does not explain the row-only protection: %+v", report.Actions)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("reappeared file was removed: %v", statErr)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 8301); len(rows) != 1 {
		t.Fatalf("rows = %d, want the registration kept", len(rows))
	}
	if got := env.episodeState(t, 8301, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want materialized kept", got)
	}

	// A fresh preview sees the file and can approve the deletion.
	_, replanned := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if len(replanned.Entries) != 1 || replanned.Entries[0].Action != CleanupPlanActionDeleteFile {
		t.Fatalf("replanned entries = %+v, want a delete approval", replanned.Entries)
	}
	deleted := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, replanned)
	if deleted.DeletedFiles != 1 || deleted.RemovedRows != 1 {
		t.Fatalf("replanned apply = %+v, want file and row removed", deleted)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("approved file still exists: %v", statErr)
	}
}

// TestLibraryCleanupDeletePlanConvergesAfterFileVanished: an approved deletion
// whose file is already gone must still finish the registration half with the
// same plan (interruption recovery).
func TestLibraryCleanupDeletePlanConvergesAfterFileVanished(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 8401, registry.StatePruned, "消失剧")
	title := env.titleOf(t, 8401)
	path := expectedStrm(t, root, title, 1, 1)
	writeFile(t, path, stableStrm(8401, 1, 1))
	env.seedEpisode(t, 8401, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 8401, 1, 1, path, "strm")

	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if plan.Entries[0].Action != CleanupPlanActionDeleteFile {
		t.Fatalf("plan entry = %+v, want delete-file", plan.Entries[0])
	}
	// Simulate a crash right after the unlink: file gone, registration remains.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Every row is missing now, so the existing empty-mount guard asks for one
	// explicit confirmation; the same plan then converges as row-only cleanup.
	if _, err := engine.CleanupLibrary(ctx, LibraryCleanupOptions{MediaRoot: root, Apply: true, Plan: plan}); !errors.Is(err, ErrSuspiciousEmptyMediaRoot) {
		t.Fatalf("apply without force = %v, want the mount guard", err)
	}
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root, Force: true}, plan)
	if report.DeletedFiles != 0 || report.RemovedRows != 1 || report.EpisodesReset != 1 {
		t.Fatalf("report = %+v, want row-only convergence", report)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 8401); len(rows) != 0 {
		t.Fatalf("rows = %d, want 0", len(rows))
	}
	if got := env.episodeState(t, 8401, 1, 1); got != "missing" {
		t.Fatalf("episode state = %q, want missing", got)
	}
}

// TestLibraryCleanupPlanRefusesRetargetedMediaRoot: the plan records the
// resolved directory, so a media-root symlink pointed at another disk between
// preview and apply cannot authorize deleting the other copy.
func TestLibraryCleanupPlanRefusesRetargetedMediaRoot(t *testing.T) {
	ctx := context.Background()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirA := filepath.Join(base, "disk-a")
	dirB := filepath.Join(base, "disk-b")
	mediaRoot := filepath.Join(base, "media")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(dirA, mediaRoot); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 8501, registry.StatePruned, "改指剧")
	title := env.titleOf(t, 8501)
	path := expectedStrm(t, mediaRoot, title, 1, 1)
	writeFile(t, path, stableStrm(8501, 1, 1))
	env.seedEpisode(t, 8501, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 8501, 1, 1, path, "strm")

	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: mediaRoot})
	wantDir := filepath.Join(dirA, "tv", "改指剧 (2020)")
	if len(plan.Entries) != 1 || plan.Entries[0].ResolvedDir != wantDir {
		t.Fatalf("plan entries = %+v, want resolved_dir %q", plan.Entries, wantDir)
	}

	// Point the media root at another disk that holds an identical file.
	otherPath := filepath.Join(dirB, "tv", "改指剧 (2020)", "改指剧 S01E01.strm")
	writeFile(t, otherPath, stableStrm(8501, 1, 1))
	if err := os.Remove(mediaRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dirB, mediaRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.CleanupLibrary(ctx, LibraryCleanupOptions{MediaRoot: mediaRoot, Apply: true, Plan: plan}); !errors.Is(err, ErrCleanupPlanInvalid) {
		t.Fatalf("cleanup with retargeted root = %v, want ErrCleanupPlanInvalid", err)
	}
	if _, statErr := os.Stat(otherPath); statErr != nil {
		t.Fatalf("file on the new disk was deleted: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dirA, "tv", "改指剧 (2020)", "改指剧 S01E01.strm")); statErr != nil {
		t.Fatalf("file on the original disk was deleted: %v", statErr)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 8501); len(rows) != 1 {
		t.Fatalf("rows = %d, want the registration kept", len(rows))
	}
}

func TestLibraryCleanupPlanRefusesReplacementAtSameRootPath(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "media")
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 8502, registry.StatePruned, "替换盘")
	path := expectedStrm(t, root, env.titleOf(t, 8502), 1, 1)
	body := stableStrm(8502, 1, 1)
	writeFile(t, path, body)
	env.seedEpisodeArtifact(t, 8502, 1, 1, path, "strm")
	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if !plan.RootID {
		t.Skip("this platform does not expose a persistent media-root identity")
	}
	if err := os.Rename(root, root+"-original"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, body)
	_, err := engine.CleanupLibrary(ctx, LibraryCleanupOptions{MediaRoot: root, Apply: true, Plan: plan})
	if !errors.Is(err, ErrCleanupPlanInvalid) {
		t.Errorf("cleanup = %v, want plan refusal for replacement root", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("replacement file not preserved: %v", err)
	}
}

// TestLibraryCleanupSamePlanResumesAfterRegistrationRemoved covers the normal
// interruption: the run deleted the file and the registration, then died before
// ResetEpisodeMaterialized. The same plan must still finish the episode mark even
// though no artifact row exists any more.
func TestLibraryCleanupSamePlanResumesAfterRegistrationRemoved(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 8601, registry.StatePruned, "中断重跑剧")
	title := env.titleOf(t, 8601)
	path := expectedStrm(t, root, title, 1, 1)
	writeFile(t, path, stableStrm(8601, 1, 1))
	env.seedEpisode(t, 8601, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 8601, 1, 1, path, "strm")

	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if len(plan.Resets) != 1 || plan.Resets[0].Episode != 1 {
		t.Fatalf("plan resets = %+v, want the previewed episode correction", plan.Resets)
	}

	// Crash after the row delete: file gone and registration gone already.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	rows, err := env.aux.ListArtifactsByTitle(ctx, 8601)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %d (err=%v), want 1", len(rows), err)
	}
	if removed, err := env.st.DeleteArtifactChecked(ctx, rows[0]); err != nil || !removed {
		t.Fatalf("remove row: %v/%v", removed, err)
	}

	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if report.EpisodesReset != 1 || report.Failed != 0 || report.PlanResetsSkipped != 0 {
		t.Fatalf("report = %+v, want one applied episode reset from the same plan", report)
	}
	if got := env.episodeState(t, 8601, 1, 1); got != "missing" {
		t.Fatalf("episode state = %q, want missing", got)
	}
	// The rerun is idempotent.
	again := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if again.EpisodesReset != 0 || len(again.Actions) != 0 {
		t.Fatalf("second rerun = %+v, want convergence", again)
	}
}

// TestLibraryCleanupEpisodeGapOnlyPreviewApply: a library whose only leftover is
// an episode mark (no artifact rows at all) must be repairable by an ordinary
// preview + apply; the plan records the approved reset.
func TestLibraryCleanupEpisodeGapOnlyPreviewApply(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 8701, registry.StatePruned, "纯残留剧")
	env.seedEpisode(t, 8701, 1, 1, "materialized")
	env.seedEpisode(t, 8701, 1, 2, "sourced")

	engine := env.newEngine()
	preview, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if len(cleanupActions(preview, CleanupActionResetEpisode)) != 1 {
		t.Fatalf("preview actions = %+v, want one reset plan", preview.Actions)
	}
	if len(plan.Entries) != 0 || len(plan.Resets) != 1 || plan.Resets[0].Episode != 1 {
		t.Fatalf("plan = %+v, want only the episode-1 reset", plan)
	}
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if report.EpisodesReset != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want one reset", report)
	}
	if got := env.episodeState(t, 8701, 1, 1); got != "missing" {
		t.Fatalf("episode 1 = %q, want missing", got)
	}
	if got := env.episodeState(t, 8701, 1, 2); got != "sourced" {
		t.Fatalf("episode 2 = %q, want sourced untouched", got)
	}
}

// TestLibraryCleanupResetPlanCannotBypassNewRegistration: a reset approved at
// preview must not be applied once an artifact row exists again for that
// coordinate (restored/protected file). The registration wins.
func TestLibraryCleanupResetPlanCannotBypassNewRegistration(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	env.seedTitle(t, 8801, registry.StatePruned, "重置保护剧")
	env.seedEpisode(t, 8801, 1, 1, "materialized")

	engine := env.newEngine()
	_, plan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root})
	if len(plan.Resets) != 1 {
		t.Fatalf("plan = %+v, want one reset", plan)
	}

	// Between preview and apply the episode is registered again (file restored).
	title := env.titleOf(t, 8801)
	path := expectedStrm(t, root, title, 1, 1)
	writeFile(t, path, stableStrm(8801, 1, 1))
	env.seedEpisodeArtifact(t, 8801, 1, 1, path, "strm")

	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: root}, plan)
	if report.EpisodesReset != 0 || report.PlanResetsSkipped != 1 {
		t.Fatalf("report = %+v, want the reset skipped", report)
	}
	if got := env.episodeState(t, 8801, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want materialized kept", got)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 8801); len(rows) != 1 {
		t.Fatalf("rows = %d, want the new registration kept", len(rows))
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("restored file was removed: %v", statErr)
	}
	if len(report.Warnings) == 0 {
		t.Fatalf("report does not explain the skipped reset: %+v", report)
	}
}
