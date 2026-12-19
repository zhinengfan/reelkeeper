package lifecycle

// Local registry ↔ disk repair.
//
// The 2026-11-07 incident is the fixture in most of these tests: artifact rows
// and episode marks claim files that are gone, while the registry also holds
// state that must survive the repair (favorites, watch progress, source rows,
// unrelated titles).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func lifecycleEpisodeState(state string) *registry.State {
	value := registry.State(state)
	return &value
}

// seedEpisode inserts one episode row at the given lower-case episode state.
func (env *testEnv) seedEpisode(t *testing.T, tmdbID int64, season, episode int, state string) {
	t.Helper()
	if err := env.st.UpsertEpisode(context.Background(), &registry.Episode{
		TMDBID: tmdbID, Season: season, Episode: episode,
		State: lifecycleEpisodeState(state),
	}); err != nil {
		t.Fatalf("UpsertEpisode(%d S%dE%d): %v", tmdbID, season, episode, err)
	}
}

// seedEpisodeArtifact records one artifact row with (season, episode).
func (env *testEnv) seedEpisodeArtifact(t *testing.T, tmdbID int64, season, episode int, path, kind string) int64 {
	t.Helper()
	tmdb, s, ep := tmdbID, season, episode
	writtenAt := int64(1)
	if err := env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Season: &s, Episode: &ep,
		Path: &path, Kind: &kind, WrittenAt: &writtenAt,
	}); err != nil {
		t.Fatalf("WriteArtifact(%s): %v", path, err)
	}
	artifacts, err := env.st.ListArtifacts(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	for _, artifact := range artifacts {
		if artifact.Path != nil && *artifact.Path == path {
			return artifact.ID
		}
	}
	t.Fatalf("artifact row for %q not found after insert", path)
	return 0
}

func (env *testEnv) episodeState(t *testing.T, tmdbID int64, season, episode int) string {
	t.Helper()
	episodes, err := env.st.ListEpisodes(context.Background(), tmdbID, season, 0)
	if err != nil {
		t.Fatalf("ListEpisodes(%d S%d): %v", tmdbID, season, err)
	}
	for _, row := range episodes {
		if row.Episode != episode {
			continue
		}
		if row.State == nil {
			return ""
		}
		return string(*row.State)
	}
	return ""
}

func expectedStrm(t *testing.T, mediaRoot string, title *registry.Title, season, episode int) string {
	t.Helper()
	path, err := libraryfile.ExpectedStrmPath(mediaRoot, title, season, episode)
	if err != nil {
		t.Fatalf("ExpectedStrmPath: %v", err)
	}
	return path
}

// stableStrm writes the stable rk address for one episode.
func stableStrm(tmdbID int64, season, episode int) string {
	return fmt.Sprintf("http://legacy-host-8.example:7570/hls?tmdb=%d&type=tv&season=%d&ep=%d\n", tmdbID, season, episode)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func countActions(report *LibraryRepairReport, action string) int {
	count := 0
	for _, item := range report.Actions {
		if item.Action == action {
			count++
		}
	}
	return count
}

func findAction(report *LibraryRepairReport, action string, episode int) *LibraryRepairAction {
	for i := range report.Actions {
		if report.Actions[i].Action == action && report.Actions[i].Episode == episode {
			return &report.Actions[i]
		}
	}
	return nil
}

func findSkipWithReason(report *LibraryRepairReport, fragment string) *LibraryRepairAction {
	for i := range report.Actions {
		if report.Actions[i].Action == LibraryActionSkip && strings.Contains(report.Actions[i].Reason, fragment) {
			return &report.Actions[i]
		}
	}
	return nil
}

func TestLibraryRepairPreservesExactRegistryPaths(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	const id = 4501
	env.seedTitle(t, id, registry.StateAvailable, "路径")
	sibling := filepath.Join(root, "show.strm")
	writeFile(t, sibling, "another file")
	for i, path := range []string{sibling + " ", " episode.strm\t"} {
		local := path
		if !filepath.IsAbs(path) {
			local = filepath.Join(root, path)
		}
		writeFile(t, local, stableStrm(id, 1, i+1))
		env.seedEpisode(t, id, 1, i+1, "materialized")
		env.seedEpisodeArtifact(t, id, 1, i+1, path, "strm")
	}
	report, err := env.newEngine().ReconcileLibrary(context.Background(), LibraryRepairOptions{MediaRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if report.OK != 2 || report.Missing != 0 || report.Mismatch != 0 {
		t.Errorf("registry files: ok=%d missing=%d mismatch=%d", report.OK, report.Missing, report.Mismatch)
	}
	if len(report.Unmanaged) != 1 || report.Unmanaged[0].Path != sibling {
		t.Errorf("unmanaged = %+v, want the sibling %q", report.Unmanaged, sibling)
	}
}

// TestLibraryRepairDryRunPlansWithoutWriting: the preview names every repair,
// and nothing is written (no row removed, no episode mark changed, no file).
func TestLibraryRepairDryRunPlansWithoutWriting(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 3001, registry.StateAvailable, "对账剧")
	title := env.titleOf(t, 3001)

	// E01: row exists, file gone, episode materialized → drop + reset.
	env.seedEpisode(t, 3001, 1, 1, "materialized")
	dropPath := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 3001, 1, 1, dropPath, "strm")
	// E02: episode materialized, no row, no file → reset only.
	env.seedEpisode(t, 3001, 1, 2, "materialized")
	// E03: episode materialized, no row, trusted file exists → register.
	env.seedEpisode(t, 3001, 1, 3, "materialized")
	registerPath := expectedStrm(t, mediaRoot, title, 1, 3)
	writeFile(t, registerPath, stableStrm(3001, 1, 3))

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if !report.DryRun {
		t.Fatal("DryRun = false, want true")
	}
	if got := countActions(report, LibraryActionDropMissing); got != 1 {
		t.Fatalf("drop actions = %d, want 1 (%+v)", got, report.Actions)
	}
	if got := countActions(report, LibraryActionResetEpisode); got != 2 {
		t.Fatalf("reset actions = %d, want 2 (E01 from the artifact audit, E02 from the episode audit)", got)
	}
	register := findAction(report, LibraryActionRegisterFile, 3)
	if register == nil {
		t.Fatalf("no register action for E03: %+v", report.Actions)
	}
	if register.Path != registerPath || !strings.Contains(register.Reason, "IDs match the trusted path") {
		t.Fatalf("register action = %+v", register)
	}
	if findAction(report, LibraryActionResetEpisode, 2) == nil ||
		!strings.Contains(findAction(report, LibraryActionResetEpisode, 2).Reason, "materialized → missing") {
		t.Fatalf("E02 reset action missing its reason: %+v", findAction(report, LibraryActionResetEpisode, 2))
	}
	for _, action := range report.Actions {
		if action.Applied {
			t.Fatalf("dry-run action marked applied: %+v", action)
		}
	}

	// Nothing was written.
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts = %d (err=%v), want the single original row", len(artifacts), err)
	}
	for episode := 1; episode <= 3; episode++ {
		if got := env.episodeState(t, 3001, 1, episode); got != "materialized" {
			t.Fatalf("E%02d state = %q, want materialized (dry run)", episode, got)
		}
	}
	if report.Missing != 1 || report.OK != 0 || report.Mismatch != 0 {
		// checked=1 is below the empty-root threshold, so no guard; counts still
		// describe the artifact table truthfully.
		t.Fatalf("counts = missing:%d ok:%d mismatch:%d, want 1/0/0", report.Missing, report.OK, report.Mismatch)
	}
}

// TestLibraryRepairApplyCorrectsOneEpisodeAndPreservesTheRest is the repair core:
// the missing file loses its row, the episode mark is corrected, and favorites,
// progress, source rows, the unrelated title and the other episode survive.
func TestLibraryRepairApplyCorrectsOneEpisodeAndPreservesTheRest(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 3101, registry.StateAvailable, "保留剧")
	title := env.titleOf(t, 3101)

	// E01 is intact; E02's file is gone.
	env.seedEpisode(t, 3101, 1, 1, "materialized")
	keptPath := expectedStrm(t, mediaRoot, title, 1, 1)
	writeFile(t, keptPath, stableStrm(3101, 1, 1))
	env.seedEpisodeArtifact(t, 3101, 1, 1, keptPath, "strm")
	env.seedEpisode(t, 3101, 1, 2, "materialized")
	missingPath := expectedStrm(t, mediaRoot, title, 1, 2)
	env.seedEpisodeArtifact(t, 3101, 1, 2, missingPath, "strm")

	// State that must survive: favorite, watch progress, one source row.
	env.putUserState(t, 3101, boolPtr(true), intPtr(1), int64Ptr(1700000000))
	kind, locator, priority := "cms", "siteA|77", 10
	if _, err := env.st.UpsertSource(ctx, &registry.Source{
		TMDBID: int64Ptr(3101), Kind: &kind, Locator: &locator, Priority: &priority,
		Alive: boolPtr(true),
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	// An unrelated title with its own artifact must be untouched.
	env.seedTitle(t, 3102, registry.StateAvailable, "无关剧")
	unrelatedPath := filepath.Join(mediaRoot, "tv", "无关剧 (2020)", "无关剧 S01E01.strm")
	writeFile(t, unrelatedPath, stableStrm(3102, 1, 1))
	env.seedEpisodeArtifact(t, 3102, 1, 1, unrelatedPath, "strm")

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if report.Dropped != 1 || report.EpisodesReset != 1 || report.Failed != 0 {
		t.Fatalf("counts = dropped:%d reset:%d failed:%d, want 1/1/0 (%+v)",
			report.Dropped, report.EpisodesReset, report.Failed, report.Actions)
	}
	if got := env.episodeState(t, 3101, 1, 2); got != "missing" {
		t.Fatalf("E02 state = %q, want missing", got)
	}
	if got := env.episodeState(t, 3101, 1, 1); got != "materialized" {
		t.Fatalf("E01 state = %q, want materialized (its file is intact)", got)
	}
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	paths := make(map[string]bool, len(artifacts))
	for _, artifact := range artifacts {
		if artifact.Path != nil {
			paths[*artifact.Path] = true
		}
	}
	if paths[missingPath] {
		t.Fatalf("registration for the missing file is still present: %+v", artifacts)
	}
	if !paths[keptPath] || !paths[unrelatedPath] {
		t.Fatalf("unrelated registrations were touched: %+v", artifacts)
	}
	// The files on disk were not touched (the missing one is still missing).
	if _, statErr := os.Stat(keptPath); statErr != nil {
		t.Fatalf("intact file disappeared: %v", statErr)
	}
	if _, statErr := os.Stat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("repair created the missing file without --rebuild: %v", statErr)
	}

	user, found, err := env.aux.GetUserState(ctx, 3101)
	if err != nil || !found || user.Favorited == nil || !*user.Favorited ||
		user.WatchedTo == nil || *user.WatchedTo != 1 {
		t.Fatalf("user_state changed: %+v found=%t err=%v", user, found, err)
	}
	sources, err := env.aux.ListSourcesByTitle(ctx, 3101)
	if err != nil || len(sources) != 1 {
		t.Fatalf("source rows = %d (err=%v), want the original one", len(sources), err)
	}
	if got := env.state(t, 3101); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (this command never writes title.state)", got)
	}
}

// TestLibraryRepairKeepsEpisodeMarkWhenAnotherArtifactIsValid: one episode may
// own an mp4 and a strm. Losing the strm is a registration correction, not a
// lost episode.
func TestLibraryRepairKeepsEpisodeMarkWhenAnotherArtifactIsValid(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 3201, registry.StateAvailable, "双产物剧")
	title := env.titleOf(t, 3201)
	env.seedEpisode(t, 3201, 1, 1, "materialized")

	realPath := filepath.Join(mediaRoot, "tv", "双产物剧 (2020)", "双产物剧 S01E01.mp4")
	writeFile(t, realPath, "real mp4 bytes")
	env.seedEpisodeArtifact(t, 3201, 1, 1, realPath, "mp4")
	strmPath := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 3201, 1, 1, strmPath, "strm")

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if report.Dropped != 1 || report.EpisodesReset != 0 {
		t.Fatalf("counts = dropped:%d reset:%d, want 1/0 (%+v)", report.Dropped, report.EpisodesReset, report.Actions)
	}
	if count := countActions(report, LibraryActionResetEpisode); count != 0 {
		t.Fatalf("reset actions = %d, want 0 (the same episode still has a valid mp4)", count)
	}
	if got := env.episodeState(t, 3201, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want materialized", got)
	}
	drop := findAction(report, LibraryActionDropMissing, 1)
	if drop == nil || !strings.Contains(drop.Reason, "Another valid artifact remains") {
		t.Fatalf("drop action = %+v, want the same-episode reason", drop)
	}
	if _, statErr := os.Stat(realPath); statErr != nil {
		t.Fatalf("the valid mp4 disappeared: %v", statErr)
	}
}

// TestLibraryRepairRegistersTrustedFileOnceAndConverges covers the write-then-
// register interruption: the file is on disk, the row is missing. The second run
// must not write a second row and must have nothing left to plan.
func TestLibraryRepairRegistersTrustedFileOnceAndConverges(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 3301, registry.StateAvailable, "重登剧")
	title := env.titleOf(t, 3301)
	env.seedEpisode(t, 3301, 1, 1, "materialized")
	path := expectedStrm(t, mediaRoot, title, 1, 1)
	writeFile(t, path, stableStrm(3301, 1, 1))
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	engine := env.newEngine()
	first, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("first ReconcileLibrary: %v", err)
	}
	if first.Registered != 1 || first.Dropped != 0 || first.EpisodesReset != 0 {
		t.Fatalf("first pass = %+v, want exactly one registration", first)
	}
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts after first pass = %d (err=%v), want 1", len(artifacts), err)
	}
	row := artifacts[0]
	if row.Path == nil || *row.Path != path || row.Kind == nil || *row.Kind != "strm" ||
		row.Season == nil || *row.Season != 1 || row.Episode == nil || *row.Episode != 1 {
		t.Fatalf("registered row = %+v", row)
	}
	// The command must not claim playback proof it does not have.
	if row.VerifiedAt != nil {
		t.Fatalf("verified_at = %d, want NULL (registration is not a playback check)", *row.VerifiedAt)
	}
	if row.WrittenAt == nil || *row.WrittenAt != before.ModTime().Unix() {
		t.Fatalf("written_at = %v, want the file mtime %d", row.WrittenAt, before.ModTime().Unix())
	}

	second, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("second ReconcileLibrary: %v", err)
	}
	if len(second.Actions) != 0 {
		t.Fatalf("second pass actions = %+v, want none (converged)", second.Actions)
	}
	if second.Registered != 0 || second.Duplicates != 0 || second.RemainingMissing != 0 || second.RemainingGaps != 0 {
		t.Fatalf("second pass counts = %+v, want a clean convergence", second)
	}
	artifacts, err = env.st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts after second pass = %d (err=%v), want still 1", len(artifacts), err)
	}
	body, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(body)) != strings.TrimSpace(stableStrm(3301, 1, 1)) {
		t.Fatalf("file content changed by the registration: %q err=%v", body, err)
	}
}

// TestLibraryRepairProtectsFilesItCannotProveAreRkOwned: an expected path that
// holds a real file, and a .strm with a non-rk body, are reported and left
// alone — no registration, no reset, no rewrite.
func TestLibraryRepairProtectsFilesItCannotProveAreRkOwned(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 3401, registry.StateAvailable, "保护剧")
	title := env.titleOf(t, 3401)

	// E01: a real file sits where the strm would be.
	env.seedEpisode(t, 3401, 1, 1, "materialized")
	realPath := expectedStrm(t, mediaRoot, title, 1, 1)
	writeFile(t, realPath, "REAL VIDEO DATA")
	// E02: a .strm-shaped file with a foreign body.
	env.seedEpisode(t, 3401, 1, 2, "materialized")
	foreignPath := expectedStrm(t, mediaRoot, title, 1, 2)
	writeFile(t, foreignPath, "https://other-tool.example/stream/42\n")

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if count := countActions(report, LibraryActionRegisterFile); count != 0 {
		t.Fatalf("register actions = %d, want 0 (%+v)", count, report.Actions)
	}
	if len(report.Unmanaged) != 2 {
		t.Fatalf("unmanaged notes = %d, want 2 (%+v)", len(report.Unmanaged), report.Unmanaged)
	}
	for _, note := range report.Unmanaged {
		if !strings.Contains(note.Reason, "skipping registration, overwrite and deletion") && !strings.Contains(note.Reason, "external file") {
			t.Fatalf("unmanaged note lacks a protection reason: %+v", note)
		}
	}
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 0 {
		t.Fatalf("artifacts = %d (err=%v), want none registered", len(artifacts), err)
	}
	for path, want := range map[string]string{realPath: "REAL VIDEO DATA", foreignPath: "https://other-tool.example/stream/42\n"} {
		body, readErr := os.ReadFile(path)
		if readErr != nil || string(body) != want {
			t.Fatalf("%s was modified: %q err=%v", path, body, readErr)
		}
	}
}

// TestLibraryRepairRefusesSuspiciousEmptyRoot: 466 missing rows are a mount
// problem, not a library-wide edit. --force is the explicit override.
func TestLibraryRepairRefusesSuspiciousEmptyRoot(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 3601, registry.StateAvailable, "挂载剧")
	title := env.titleOf(t, 3601)
	for episode := 1; episode <= 3; episode++ {
		env.seedEpisode(t, 3601, 1, episode, "materialized")
		env.seedEpisodeArtifact(t, 3601, 1, episode, expectedStrm(t, mediaRoot, title, 1, episode), "strm")
	}

	engine := env.newEngine()
	preview, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !preview.EmptyRootSuspected || !strings.Contains(preview.EmptyRootGuard, "may be empty") {
		t.Fatalf("empty-root guard not reported in the preview: %+v", preview)
	}

	report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
	if !errors.Is(err, ErrSuspiciousEmptyMediaRoot) {
		t.Fatalf("apply error = %v, want ErrSuspiciousEmptyMediaRoot", err)
	}
	if report == nil || report.Dropped != 0 || report.EpisodesReset != 0 {
		t.Fatalf("refused apply still wrote something: %+v", report)
	}
	artifacts, listErr := env.st.ListArtifacts(ctx, 0)
	if listErr != nil || len(artifacts) != 3 {
		t.Fatalf("artifacts = %d, want all 3 kept", len(artifacts))
	}
	for episode := 1; episode <= 3; episode++ {
		if got := env.episodeState(t, 3601, 1, episode); got != "materialized" {
			t.Fatalf("E%02d state = %q, want materialized after the refusal", episode, got)
		}
	}

	forced, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Force: true})
	if err != nil {
		t.Fatalf("forced apply: %v", err)
	}
	if !forced.Forced || forced.Dropped != 3 || forced.EpisodesReset != 3 {
		t.Fatalf("forced pass = %+v, want 3 drops and 3 resets", forced)
	}
}

// TestLibraryRepairRefusesMissingMediaRoot: an absent mount is never classified.
func TestLibraryRepairRefusesMissingMediaRoot(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 3701, registry.StateAvailable, "缺失根剧")
	missingRoot := filepath.Join(t.TempDir(), "not-mounted")
	if _, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: missingRoot, Apply: true, Force: true,
	}); err == nil {
		t.Fatal("ReconcileLibrary accepted a media root that does not exist")
	}
}

// TestLibraryRepairSkipsEscapingPath: a row outside media_root is never stat'ed
// and never removed, even though the file exists outside.
func TestLibraryRepairSkipsEscapingPath(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	base := t.TempDir()
	mediaRoot := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(mediaRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "逃逸 S01E01.strm")
	writeFile(t, outsideFile, stableStrm(3801, 1, 1))
	env.seedTitle(t, 3801, registry.StateAvailable, "逃逸剧")
	env.seedEpisode(t, 3801, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 3801, 1, 1, outsideFile, "strm")

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Force: true})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if report.Mismatch != 1 || report.Dropped != 0 || report.EpisodesReset != 0 {
		t.Fatalf("counts = %+v, want one mismatch and no writes", report)
	}
	skip := findSkipWithReason(report, "path outside root")
	if skip == nil {
		t.Fatalf("skip actions = %+v, want an escaping-path reason", report.Actions)
	}
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("escaping row was removed: %d (err=%v)", len(artifacts), err)
	}
	if _, statErr := os.Stat(outsideFile); statErr != nil {
		t.Fatalf("outside file was touched: %v", statErr)
	}
}

// TestLibraryRepairRebuildsThroughBackfillPath: with --rebuild the missing strm
// is recreated by RefreshSources + MaterializeMissing, and the title state is
// unchanged.
func TestLibraryRepairRebuildsThroughBackfillPath(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 3901, registry.StateAvailable, "重建剧")
	title := env.titleOf(t, 3901)
	env.seedEpisode(t, 3901, 1, 1, "materialized")
	missingPath := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 3901, 1, 1, missingPath, "strm")
	env.putUserState(t, 3901, boolPtr(true), nil, nil)

	finder := SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		season, episode := 1, 1
		return &SourceResult{Sources: []SourceCandidate{{
			Kind: "cms", Quality: "1080p", Locator: "siteA|42", Alive: boolPtr(true),
			Priority: intPtr(10), Season: &season, Episode: &episode,
		}}}, nil
	})
	materializer := MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		result := &MaterializeResult{Done: true}
		for _, ref := range req.Episodes {
			path := expectedStrm(t, mediaRoot, req.Title, ref.Season, ref.Episode)
			writeFile(t, path, stableStrm(req.Title.TMDBID, ref.Season, ref.Episode))
			tmdbID, season, episode, kind := req.Title.TMDBID, ref.Season, ref.Episode, "strm"
			writtenAt := int64(2)
			result.Artifacts = append(result.Artifacts, registry.Artifact{
				TMDBID: &tmdbID, Season: &season, Episode: &episode,
				Path: &path, Kind: &kind, WrittenAt: &writtenAt,
			})
			// The production materializer marks the episode row; the fake must do
			// the same or the rebuild would look like it left the mark wrong.
			if err := env.st.AdvanceEpisodeState(context.Background(), tmdbID, season, episode, "materialized"); err != nil {
				t.Fatalf("AdvanceEpisodeState after write: %v", err)
			}
		}
		result.Detail = "materializer wrote the missing episode"
		return result, nil
	})
	engine := env.newEngine(WithSourceFinder(finder), WithMaterializer(materializer))

	// Preview: the rebuild is planned, nothing is written.
	preview, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Rebuild: true})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if findAction(preview, LibraryActionRebuildStrm, 1) == nil {
		t.Fatalf("preview lacks a rebuild action: %+v", preview.Actions)
	}
	if _, statErr := os.Stat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("preview wrote the file: %v", statErr)
	}

	report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.TitlesRebuilt != 1 || report.RebuiltEpisodes != 1 || report.RebuildFailed != 0 ||
		report.Dropped != 0 || report.EpisodesReset != 0 {
		t.Fatalf("report = %+v, want one rebuilt episode and no drop/reset of the now-present file", report)
	}
	rebuild := findAction(report, LibraryActionRebuildStrm, 1)
	if rebuild == nil || !rebuild.Applied || !strings.Contains(rebuild.Detail, "rebuilt") {
		t.Fatalf("rebuild action = %+v, want applied", rebuild)
	}
	body, err := os.ReadFile(missingPath)
	if err != nil || strings.TrimSpace(string(body)) != strings.TrimSpace(stableStrm(3901, 1, 1)) {
		t.Fatalf("rebuilt file = %q err=%v", body, err)
	}
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts = %d (err=%v), want the rebuilt one only", len(artifacts), err)
	}
	if got := env.episodeState(t, 3901, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want materialized after the rebuild", got)
	}
	if got := env.state(t, 3901); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (rebuild must not move it)", got)
	}
	user, found, err := env.aux.GetUserState(ctx, 3901)
	if err != nil || !found || user.Favorited == nil || !*user.Favorited {
		t.Fatalf("favorite was lost by the rebuild: %+v found=%t err=%v", user, found, err)
	}

	// A second apply converges: nothing left to plan.
	again, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if len(again.Actions) != 0 || again.RemainingMissing != 0 || again.RemainingGaps != 0 {
		t.Fatalf("second apply = %+v, want convergence", again)
	}
}

// TestLibraryRepairReportsStaleTitleSupportBoundary: the repair never writes
// title.state, so a Stale title stays Stale and says so.
func TestLibraryRepairReportsStaleTitleSupportBoundary(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4001, registry.StateStale, "陈旧剧")
	title := env.titleOf(t, 4001)
	env.seedEpisode(t, 4001, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 4001, 1, 1, expectedStrm(t, mediaRoot, title, 1, 1), "strm")

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Force: true})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if got := env.state(t, 4001); got != registry.StateStale {
		t.Fatalf("title state = %s, want Stale (no Stale→Available edge)", got)
	}
	if len(report.Titles) != 1 || report.Titles[0].State != "Stale" ||
		!strings.Contains(report.Titles[0].Note, "cannot transition back to Available") {
		t.Fatalf("title notes = %+v, want the Stale support boundary", report.Titles)
	}
}

// TestLibraryRepairRechecksDiskBeforeApply pins the concurrency guard: the plan
// is not permission to write. A file that reappears is not unregistered, and a
// file whose content changed is not registered.
func TestLibraryRepairRechecksDiskBeforeApply(t *testing.T) {
	ctx := context.Background()
	mediaRoot := t.TempDir()
	path := filepath.Join(mediaRoot, "tv", "并发剧 (2020)", "并发剧 S01E01.strm")

	// Drop guard: the planner decided the file was missing, then it came back.
	reappeared := path + ".reappeared"
	writeFile(t, reappeared, stableStrm(1, 1, 1))
	deletions := 0
	guard, guardErr := newLibraryRootGuard(mediaRoot)
	if guardErr != nil {
		t.Fatalf("newLibraryRootGuard: %v", guardErr)
	}
	dropPlanner := &libraryRepairPlanner{
		mediaRoot: mediaRoot,
		report:    &LibraryRepairReport{},
		guard:     guard,
	}
	dropAction := LibraryRepairAction{
		Action: LibraryActionDropMissing, TMDBID: 1, Season: 1, Episode: 1,
		ArtifactID: 9, Path: reappeared,
	}
	dropPlanner.applyDrop(ctx, &dropAction, deleteFunc(func(context.Context, registry.Artifact) (bool, error) {
		deletions++
		return true, nil
	}))
	if deletions != 0 || dropAction.Applied {
		t.Fatalf("drop ran on a reappeared file: deletions=%d action=%+v", deletions, dropAction)
	}
	if !strings.Contains(dropAction.Detail, "reappeared") {
		t.Fatalf("drop detail = %q, want the concurrent-change reason", dropAction.Detail)
	}

	// Register guard: the planner saw an rk strm, then the content changed.
	changed := path + ".changed"
	writeFile(t, changed, "REAL VIDEO DATA")
	registerPlanner := &libraryRepairPlanner{
		mediaRoot: mediaRoot,
		report:    &LibraryRepairReport{},
		guard:     guard,
		engine:    &Engine{},
	}
	registerAction := LibraryRepairAction{
		Action: LibraryActionRegisterFile, TMDBID: 1, Season: 1, Episode: 1, Path: changed,
	}
	registerPlanner.applyRegister(ctx, &registerAction)
	if registerAction.Applied || registerPlanner.report.Registered != 0 {
		t.Fatalf("register ran on changed content: action=%+v", registerAction)
	}
	if !strings.Contains(registerAction.Detail, "changed after preview") {
		t.Fatalf("register detail = %q, want the concurrent-change reason", registerAction.Detail)
	}
}

type deleteFunc func(context.Context, registry.Artifact) (bool, error)

func (f deleteFunc) DeleteArtifactChecked(ctx context.Context, expected registry.Artifact) (bool, error) {
	return f(ctx, expected)
}

// TestLibraryRepairRebuildsEpisodeWithNoArtifactRow covers the other half of the
// 2026-10-28 shape: the episode says materialized, no artifact row and no file.
// The reset marks it missing, and --rebuild fills it through the same path.
func TestLibraryRepairRebuildsEpisodeWithNoArtifactRow(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4101, registry.StateAvailable, "无登记重建剧")
	title := env.titleOf(t, 4101)
	env.seedEpisode(t, 4101, 1, 1, "materialized")

	expected := expectedStrm(t, mediaRoot, title, 1, 1)
	finder := SourceFinderFunc(func(_ context.Context, _ SourceRequest) (*SourceResult, error) {
		season, episode := 1, 1
		return &SourceResult{Sources: []SourceCandidate{{
			Kind: "cms", Locator: "siteA|42", Alive: boolPtr(true), Priority: intPtr(10),
			Season: &season, Episode: &episode,
		}}}, nil
	})
	writes := 0
	materializer := MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		result := &MaterializeResult{Done: true}
		for _, ref := range req.Episodes {
			path := expectedStrm(t, mediaRoot, req.Title, ref.Season, ref.Episode)
			writeFile(t, path, stableStrm(req.Title.TMDBID, ref.Season, ref.Episode))
			tmdbID, season, episode, kind := req.Title.TMDBID, ref.Season, ref.Episode, "strm"
			writtenAt := int64(2)
			result.Artifacts = append(result.Artifacts, registry.Artifact{
				TMDBID: &tmdbID, Season: &season, Episode: &episode,
				Path: &path, Kind: &kind, WrittenAt: &writtenAt,
			})
			writes++
			if err := env.st.AdvanceEpisodeState(context.Background(), tmdbID, season, episode, "materialized"); err != nil {
				t.Fatalf("AdvanceEpisodeState: %v", err)
			}
		}
		return result, nil
	})
	engine := env.newEngine(WithSourceFinder(finder), WithMaterializer(materializer))

	report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.EpisodesReset != 0 || report.TitlesRebuilt != 1 || report.RebuildFailed != 0 {
		t.Fatalf("report = %+v, want one reset and one rebuilt title", report)
	}
	if writes != 1 {
		t.Fatalf("materializer writes = %d, want 1", writes)
	}
	if body, readErr := os.ReadFile(expected); readErr != nil || !strings.Contains(string(body), "tmdb=4101") {
		t.Fatalf("rebuilt file = %q err=%v", body, readErr)
	}
	if got := env.episodeState(t, 4101, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want materialized", got)
	}
}

// TestLibraryRepairNeverRebuildsATitleForAnMp4OnlyLoss: a missing mp4 is a
// registration/episode correction, not a reason to write cms strm for the whole
// title. The intersection of "planned rebuild" and "applied loss" enforces it.
func TestLibraryRepairNeverRebuildsATitleForAnMp4OnlyLoss(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4201, registry.StateAvailable, "落盘剧")
	env.seedEpisode(t, 4201, 1, 1, "materialized")
	mp4Path := filepath.Join(mediaRoot, "tv", "落盘剧 (2020)", "落盘剧 S01E01.mp4")
	env.seedEpisodeArtifact(t, 4201, 1, 1, mp4Path, "mp4")

	materialized := 0
	finder := SourceFinderFunc(func(_ context.Context, _ SourceRequest) (*SourceResult, error) {
		return &SourceResult{}, nil
	})
	materializer := MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
		materialized++
		return &MaterializeResult{Done: true}, nil
	})
	engine := env.newEngine(WithSourceFinder(finder), WithMaterializer(materializer))

	report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if materialized != 0 {
		t.Fatalf("materializer ran %d times for an mp4-only loss, want 0", materialized)
	}
	if report.Dropped != 1 || report.EpisodesReset != 1 || countActions(report, LibraryActionRebuildStrm) != 0 {
		t.Fatalf("report = %+v, want one drop/reset and no rebuild action", report)
	}
	if skip := findSkipWithReason(report, "rebuild supports CMS strm only"); skip == nil {
		t.Fatalf("report does not explain the missing mp4: %+v", report.Actions)
	}
}

// TestLibraryRepairLeavesPrunedTitlesAlone: Pruned is terminal and means "the
// eviction decision was made". Resurrecting a registration or resetting marks
// there would fight that decision; the leftover rows are for the cleanup task.
func TestLibraryRepairLeavesPrunedTitlesAlone(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4301, registry.StatePruned, "已淘汰剧")
	title := env.titleOf(t, 4301)
	env.seedEpisode(t, 4301, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 4301, 1, 1, expectedStrm(t, mediaRoot, title, 1, 1), "strm")

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Force: true})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if report.Dropped != 0 || report.EpisodesReset != 0 {
		t.Fatalf("pruned title was repaired: %+v", report)
	}
	skip := findSkipWithReason(report, "Pruned")
	if skip == nil {
		t.Fatalf("report does not explain the Pruned skip: %+v", report.Actions)
	}
	artifacts, err := env.st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifact row = %d (err=%v), want the pruned one left alone", len(artifacts), err)
	}
	if got := env.episodeState(t, 4301, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want it untouched for a Pruned title", got)
	}
}

// TestLibraryRepairGuardHasNoRowCountThreshold: one missing row on an empty
// mount is as suspicious as 466. The old checked>=3 threshold let a two-file
// registry be wiped.
func TestLibraryRepairGuardHasNoRowCountThreshold(t *testing.T) {
	ctx := context.Background()
	for _, rows := range []int{1, 2} {
		rows := rows
		t.Run(fmt.Sprintf("%d missing rows", rows), func(t *testing.T) {
			env := newTestEnv(t, defaultRules)
			mediaRoot := t.TempDir()
			env.seedTitle(t, 4401, registry.StateAvailable, "小库剧")
			title := env.titleOf(t, 4401)
			for episode := 1; episode <= rows; episode++ {
				env.seedEpisode(t, 4401, 1, episode, "materialized")
				env.seedEpisodeArtifact(t, 4401, 1, episode, expectedStrm(t, mediaRoot, title, 1, episode), "strm")
			}
			engine := env.newEngine()
			preview, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot})
			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			if !preview.EmptyRootSuspected {
				t.Fatalf("%d-row preview did not raise the guard: %+v", rows, preview)
			}
			report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
			if !errors.Is(err, ErrSuspiciousEmptyMediaRoot) {
				t.Fatalf("apply err = %v, want ErrSuspiciousEmptyMediaRoot", err)
			}
			if report.Dropped != 0 || report.EpisodesReset != 0 || report.Failed != 0 {
				t.Fatalf("refused apply changed something: %+v", report)
			}
			artifacts, listErr := env.st.ListArtifacts(ctx, 0)
			if listErr != nil || len(artifacts) != rows {
				t.Fatalf("artifacts = %d (err=%v), want %d kept", len(artifacts), listErr, rows)
			}
		})
	}

	t.Run("episode gaps on an empty root", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		mediaRoot := t.TempDir()
		env.seedTitle(t, 4402, registry.StateAvailable, "空根剧")
		env.seedEpisode(t, 4402, 1, 1, "materialized")
		engine := env.newEngine()
		preview, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		if !preview.EmptyRootSuspected {
			t.Fatalf("empty root with an episode gap was not guarded: %+v", preview)
		}
		if _, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true}); !errors.Is(err, ErrSuspiciousEmptyMediaRoot) {
			t.Fatalf("apply err = %v, want the guard", err)
		}
		if got := env.episodeState(t, 4402, 1, 1); got != "materialized" {
			t.Fatalf("refused apply reset the episode: %q", got)
		}
		forced, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Force: true})
		if err != nil {
			t.Fatalf("forced apply: %v", err)
		}
		if forced.EpisodesReset != 1 {
			t.Fatalf("forced apply = %+v, want one reset", forced)
		}
	})

	t.Run("episode gaps on a non-empty root are not a mount problem", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		mediaRoot := t.TempDir()
		writeFile(t, filepath.Join(mediaRoot, "movies", "unrelated.mp4"), "REAL")
		env.seedTitle(t, 4403, registry.StateAvailable, "非空根剧")
		env.seedEpisode(t, 4403, 1, 1, "materialized")
		report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true})
		if err != nil {
			t.Fatalf("apply: %v", err)
		}
		if report.EmptyRootSuspected {
			t.Fatalf("non-empty root was treated as a mount problem: %+v", report)
		}
		if report.EpisodesReset != 1 {
			t.Fatalf("report = %+v, want the gap episode reset", report)
		}
	})
}

// TestLibraryRepairAbortsWhenRootReplaced: a remount or directory swap between
// planning and apply must stop every write, even with --force.
func TestLibraryRepairAbortsWhenRootReplaced(t *testing.T) {
	ctx := context.Background()
	mediaRoot := t.TempDir()
	guard, err := newLibraryRootGuard(mediaRoot)
	if err != nil {
		t.Fatalf("newLibraryRootGuard: %v", err)
	}
	moved := mediaRoot + ".old"
	if err := os.Rename(mediaRoot, moved); err != nil {
		t.Fatalf("rename root: %v", err)
	}
	if err := os.Mkdir(mediaRoot, 0o755); err != nil {
		t.Fatalf("recreate root: %v", err)
	}
	if err := guard.Check(); !errors.Is(err, ErrMediaRootChanged) {
		t.Fatalf("guard.check = %v, want ErrMediaRootChanged", err)
	}

	deletions := 0
	planner := &libraryRepairPlanner{
		mediaRoot: mediaRoot,
		guard:     guard,
		report:    &LibraryRepairReport{},
	}
	action := LibraryRepairAction{
		Action: LibraryActionDropMissing, TMDBID: 1, Season: 1, Episode: 1,
		ArtifactID: 9, Path: filepath.Join(mediaRoot, "tv", "剧 (2020)", "剧 S01E01.strm"),
	}
	planner.report.Actions = []LibraryRepairAction{action}
	planner.applyDrops(ctx, deleteFunc(func(context.Context, registry.Artifact) (bool, error) {
		deletions++
		return true, nil
	}), nil)
	if deletions != 0 {
		t.Fatalf("a replaced root still allowed %d deletes", deletions)
	}
	applied := planner.report.Actions[0]
	if applied.Applied || planner.report.Failed != 1 {
		t.Fatalf("replaced root action = %+v failed=%d, want a failure", applied, planner.report.Failed)
	}
	if !strings.Contains(applied.Detail, "media_root guard") {
		t.Fatalf("detail = %q, want the media_root protection reason", applied.Detail)
	}
}

// TestLibraryRepairSymlinkedRootAndRelativePaths are valid library files, not
// missing ones: a mount alias or a relative registry path must not be
// misclassified as an absent file.
func TestLibraryRepairSymlinkedRootAndRelativePaths(t *testing.T) {
	ctx := context.Background()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realRoot := filepath.Join(base, "real-media")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(base, "media")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 4501, registry.StateAvailable, "链接根剧")
	title := env.titleOf(t, 4501)
	expected, err := libraryfile.ExpectedStrmPath(realRoot, title, 1, 1)
	if err != nil {
		t.Fatalf("ExpectedStrmPath: %v", err)
	}
	writeFile(t, expected, stableStrm(4501, 1, 1))
	env.seedEpisode(t, 4501, 1, 1, "materialized")
	// Stored with the resolved root spelling, not the configured symlink alias.
	env.seedEpisodeArtifact(t, 4501, 1, 1, expected, "strm")
	// A second row stored relative to the media root.
	env.seedEpisode(t, 4501, 1, 2, "materialized")
	relative := filepath.Join("tv", "链接根剧 (2020)", "链接根剧 S01E02.strm")
	writeFile(t, filepath.Join(realRoot, relative), stableStrm(4501, 1, 2))
	env.seedEpisodeArtifact(t, 4501, 1, 2, relative, "strm")

	third := expectedStrm(t, linkRoot, title, 1, 3)
	writeFile(t, third, stableStrm(4501, 1, 3))
	capacity, err := env.newEngine().LibraryCapacity(ctx, LibraryCapacityOptions{MediaRoot: linkRoot})
	if err != nil {
		t.Fatal(err)
	}
	if capacity.Unowned.Files != 1 {
		t.Errorf("unowned=%d, want 1 through the root alias", capacity.Unowned.Files)
	}
	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: linkRoot})
	if err != nil {
		t.Fatalf("ReconcileLibrary: %v", err)
	}
	if report.OK != 2 || report.Missing != 0 || report.Mismatch != 0 {
		t.Fatalf("counts = ok:%d missing:%d mismatch:%d, want 2/0/0 (%+v)",
			report.OK, report.Missing, report.Mismatch, report.Actions)
	}
	if len(report.Actions) != 1 || report.Actions[0].Action != LibraryActionRegisterFile || report.Actions[0].Path != third {
		t.Fatalf("registration actions=%v, want only S01E03", report.Actions)
	}
}

// TestLibraryRepairDuplicatePathRequiresSameCoordinates: artifact.path UNIQUE
// makes ErrExists ambiguous. It is convergence only when the existing row's
// coordinates match; otherwise it is a reported conflict.
func TestLibraryRepairDuplicatePathRequiresSameCoordinates(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4601, registry.StateAvailable, "同路径剧")
	env.seedTitle(t, 4602, registry.StateAvailable, "同路径剧")
	titleA := env.titleOf(t, 4601)
	titleB := env.titleOf(t, 4602)
	pathA := expectedStrm(t, mediaRoot, titleA, 1, 1)
	pathB := expectedStrm(t, mediaRoot, titleB, 1, 1)
	if pathA != pathB {
		t.Fatalf("fixture paths differ: %q vs %q", pathA, pathB)
	}
	writeFile(t, pathA, stableStrm(4602, 1, 1))
	env.seedEpisodeArtifact(t, 4601, 1, 1, pathA, "strm")
	env.seedEpisode(t, 4601, 1, 1, "sourced")
	env.seedEpisode(t, 4602, 1, 1, "sourced")

	guard, err := newLibraryRootGuard(mediaRoot)
	if err != nil {
		t.Fatalf("newLibraryRootGuard: %v", err)
	}
	planner := &libraryRepairPlanner{
		engine:    env.newEngine(),
		report:    &LibraryRepairReport{},
		mediaRoot: mediaRoot,
		guard:     guard,
	}
	conflict := LibraryRepairAction{
		Action: LibraryActionRegisterFile, TMDBID: 4602, Season: 1, Episode: 1,
		Path: pathA, Kind: "strm",
	}
	planner.applyRegister(ctx, &conflict)
	if conflict.Applied || planner.report.Failed != 1 || planner.report.Registered != 0 {
		t.Fatalf("conflict was treated as convergence: action=%+v report=%+v", conflict, planner.report)
	}
	if env.episodeState(t, 4602, 1, 1) != "sourced" || env.episodeState(t, 4601, 1, 1) != "sourced" {
		t.Fatal("conflict changed episode state")
	}
	if !strings.Contains(conflict.Detail, "different IDs") {
		t.Fatalf("conflict detail = %q, want the coordinate-conflict reason", conflict.Detail)
	}
	rows, listErr := env.st.ListArtifactsByPath(ctx, pathA)
	if listErr != nil || len(rows) != 1 || rows[0].TMDBID == nil || *rows[0].TMDBID != 4601 {
		t.Fatalf("conflict added/changed a row: %+v (err=%v)", rows, listErr)
	}

	// Same coordinates at the same path: idempotent convergence. The file now
	// carries A's coordinates, so the content check passes and ErrExists is the
	// only remaining question.
	writeFile(t, pathA, stableStrm(4601, 1, 1))
	same := LibraryRepairAction{
		Action: LibraryActionRegisterFile, TMDBID: 4601, Season: 1, Episode: 1,
		Path: pathA, Kind: "strm",
	}
	planner.applyRegister(ctx, &same)
	if env.episodeState(t, 4601, 1, 1) != "materialized" {
		t.Fatal("matching registration did not advance episode")
	}
	if !same.Applied || planner.report.Duplicates != 1 || planner.report.Failed != 1 {
		t.Fatalf("coordinate-equal duplicate = %+v / report=%+v, want convergence", same, planner.report)
	}
	if rows, listErr := env.st.ListArtifactsByPath(ctx, pathA); listErr != nil || len(rows) != 1 {
		t.Fatalf("rows = %d (err=%v), want still 1", len(rows), listErr)
	}
}

// cmsFinderFor returns a finder that reports one cms source per requested
// episode of a title.
func cmsFinderFor(episodes ...int) SourceFinder {
	return SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		result := &SourceResult{}
		for _, episode := range episodes {
			season, number := 1, episode
			result.Sources = append(result.Sources, SourceCandidate{
				Kind: "cms", Quality: "1080p", Locator: "siteA|42", Alive: boolPtr(true),
				Priority: intPtr(10), Season: &season, Episode: &number,
			})
		}
		return result, nil
	})
}

// writingMaterializer writes the requested episodes the way the production
// materializer does and reports what it wrote.
func writingMaterializer(t *testing.T, env *testEnv, mediaRoot string, record *[]EpisodeRef) Materializer {
	t.Helper()
	return MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		result := &MaterializeResult{Done: true}
		for _, ref := range req.Episodes {
			if record != nil {
				*record = append(*record, ref)
			}
			path := expectedStrm(t, mediaRoot, req.Title, ref.Season, ref.Episode)
			writeFile(t, path, stableStrm(req.Title.TMDBID, ref.Season, ref.Episode))
			tmdbID, season, episode, kind := req.Title.TMDBID, ref.Season, ref.Episode, "strm"
			writtenAt := int64(2)
			result.Artifacts = append(result.Artifacts, registry.Artifact{
				TMDBID: &tmdbID, Season: &season, Episode: &episode,
				Path: &path, Kind: &kind, WrittenAt: &writtenAt,
			})
			if err := env.st.AdvanceEpisodeState(context.Background(), tmdbID, season, episode, "materialized"); err != nil {
				t.Fatalf("AdvanceEpisodeState: %v", err)
			}
		}
		return result, nil
	})
}

// TestLibraryRepairRebuildOnlyPlannedEpisode: one episode is missing, another
// episode of the same title is occupied by an external file. The rebuild must
// write only the previewed episode and leave the other file plus all unrelated
// registry rows untouched.
func TestLibraryRepairRebuildOnlyPlannedEpisode(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4701, registry.StateAvailable, "窄重建剧")
	title := env.titleOf(t, 4701)

	// E01: registration exists but the file is gone.
	env.seedEpisode(t, 4701, 1, 1, "materialized")
	e01Path := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 4701, 1, 1, e01Path, "strm")
	// E02: materialized gap whose expected path holds the user's own file.
	env.seedEpisode(t, 4701, 1, 2, "materialized")
	e02Path := expectedStrm(t, mediaRoot, title, 1, 2)
	writeFile(t, e02Path, "USER FILE — MUST SURVIVE")

	env.putUserState(t, 4701, boolPtr(true), intPtr(1), int64Ptr(1700000000))
	kind, locator, priority := "cms", "manual|1", 5
	if _, err := env.st.UpsertSource(ctx, &registry.Source{
		TMDBID: int64Ptr(4701), Kind: &kind, Locator: &locator, Priority: &priority,
		Alive: boolPtr(true),
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	env.seedTitle(t, 4702, registry.StateAvailable, "无关剧")
	unrelatedPath := filepath.Join(mediaRoot, "tv", "无关剧 (2020)", "无关剧 S01E01.strm")
	writeFile(t, unrelatedPath, stableStrm(4702, 1, 1))
	env.seedEpisodeArtifact(t, 4702, 1, 1, unrelatedPath, "strm")

	var recorded []EpisodeRef
	engine := env.newEngine(
		WithSourceFinder(cmsFinderFor(1, 2)),
		WithMaterializer(writingMaterializer(t, env, mediaRoot, &recorded)),
	)
	report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.RebuiltEpisodes != 1 || report.RebuildFailed != 0 || report.TitlesRebuilt != 1 {
		t.Fatalf("report = %+v, want exactly one rebuilt episode", report)
	}
	if len(recorded) != 1 || recorded[0].Episode != 1 {
		t.Fatalf("materializer was asked to write %+v, want only S01E01", recorded)
	}
	body, readErr := os.ReadFile(e02Path)
	if readErr != nil || string(body) != "USER FILE — MUST SURVIVE" {
		t.Fatalf("the external file was overwritten: %q (err=%v)", body, readErr)
	}
	if _, statErr := os.Stat(e01Path); statErr != nil {
		t.Fatalf("the planned episode was not rebuilt: %v", statErr)
	}
	rows, listErr := env.aux.ListArtifactsByTitle(ctx, 4701)
	if listErr != nil {
		t.Fatal(listErr)
	}
	for _, row := range rows {
		if row.Season != nil && row.Episode != nil && *row.Episode == 2 {
			t.Fatalf("an artifact row was registered for the external file: %+v", row)
		}
	}
	if user, found, userErr := env.aux.GetUserState(ctx, 4701); userErr != nil || !found ||
		user.Favorited == nil || !*user.Favorited {
		t.Fatalf("favorite was lost: %+v found=%t err=%v", user, found, userErr)
	}
	sources, sourceErr := env.aux.ListSourcesByTitle(ctx, 4701)
	if sourceErr != nil {
		t.Fatal(sourceErr)
	}
	manualFound := false
	for _, source := range sources {
		if source.Locator != nil && *source.Locator == "manual|1" {
			manualFound = true
		}
	}
	if !manualFound {
		t.Fatalf("the pre-existing source row was lost: %+v", sources)
	}
	if _, statErr := os.Stat(unrelatedPath); statErr != nil {
		t.Fatalf("unrelated artifact disappeared: %v", statErr)
	}
}

// TestLibraryRepairRebuildNeedsSourceAndKeepsEvidence: a missing source must not
// count as a rebuilt episode. The missing row and the completion mark stay as
// the retry evidence, and the next run with a working source repairs exactly
// that episode.
func TestLibraryRepairRebuildNeedsSourceAndKeepsEvidence(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4801, registry.StateAvailable, "无源重建剧")
	title := env.titleOf(t, 4801)
	env.seedEpisode(t, 4801, 1, 1, "materialized")
	path := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 4801, 1, 1, path, "strm")

	writes := 0
	emptyFinder := SourceFinderFunc(func(context.Context, SourceRequest) (*SourceResult, error) {
		return &SourceResult{}, nil
	})
	failingMaterializer := MaterializerFunc(func(context.Context, MaterializeRequest) (*MaterializeResult, error) {
		writes++
		return &MaterializeResult{Done: true}, nil
	})
	firstEngine := env.newEngine(WithSourceFinder(emptyFinder), WithMaterializer(failingMaterializer))
	first, err := firstEngine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if writes != 0 {
		t.Fatalf("materializer ran %d times without a source", writes)
	}
	if first.RebuildFailed != 1 || first.RebuiltEpisodes != 0 || first.TitlesRebuilt != 0 {
		t.Fatalf("report = %+v, want a rebuild failure, not success", first)
	}
	if first.Dropped != 0 || first.EpisodesReset != 0 {
		t.Fatalf("failure removed the retry evidence: %+v", first)
	}
	rows, err := env.aux.ListArtifactsByTitle(ctx, 4801)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %d (err=%v), want the missing registration kept", len(rows), err)
	}
	if got := env.episodeState(t, 4801, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want materialized kept as evidence", got)
	}
	for _, action := range first.Actions {
		if action.Action == LibraryActionRebuildStrm && action.Applied {
			t.Fatalf("failed rebuild marked applied: %+v", action)
		}
	}

	// The next run with a usable source retries the same episode and succeeds.
	secondEngine := env.newEngine(
		WithSourceFinder(cmsFinderFor(1)),
		WithMaterializer(writingMaterializer(t, env, mediaRoot, nil)),
	)
	second, err := secondEngine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if second.RebuiltEpisodes != 1 || second.RebuildFailed != 0 || second.TitlesRebuilt != 1 {
		t.Fatalf("second report = %+v, want the retried episode rebuilt", second)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("retry did not write the file: %v", statErr)
	}
	third, err := secondEngine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("third apply: %v", err)
	}
	if len(third.Actions) != 0 {
		t.Fatalf("third run actions = %+v, want convergence", third.Actions)
	}
}

// TestLibraryRepairZeroWriteRebuildIsFailure: a materializer that reports Done
// but writes nothing must not become a successful rebuild.
func TestLibraryRepairZeroWriteRebuildIsFailure(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4901, registry.StateAvailable, "零写重建剧")
	title := env.titleOf(t, 4901)
	env.seedEpisode(t, 4901, 1, 1, "materialized")
	path := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 4901, 1, 1, path, "strm")

	zero := MaterializerFunc(func(context.Context, MaterializeRequest) (*MaterializeResult, error) {
		return &MaterializeResult{Done: true, Detail: "pretended to materialize"}, nil
	})
	engine := env.newEngine(WithSourceFinder(cmsFinderFor(1)), WithMaterializer(zero))
	report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.RebuiltEpisodes != 0 || report.TitlesRebuilt != 0 || report.RebuildFailed != 1 {
		t.Fatalf("report = %+v, want a zero-write rebuild failure", report)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("zero-write rebuild created a file: %v", statErr)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 4901); len(rows) != 1 {
		t.Fatalf("rows = %d, want the evidence row kept", len(rows))
	}
}

// TestLibraryRepairRebuildProtectsOccupiedExpectedPath: the old registration is
// missing, but the path a rebuild would use is occupied by an external file or a
// dangling symlink. Nothing may be written, and the evidence stays.
func TestLibraryRepairRebuildProtectsOccupiedExpectedPath(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		occupy   func(t *testing.T, path string)
		wantKind string
	}{
		{"real file", func(t *testing.T, path string) { writeFile(t, path, "USER FILE") }, "foreign"},
		{"dangling link", func(t *testing.T, path string) {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(filepath.Dir(path), "gone"), path); err != nil {
				t.Skipf("symlink unsupported: %v", err)
			}
		}, "dangling-link"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, defaultRules)
			mediaRoot := t.TempDir()
			env.seedTitle(t, 5001, registry.StateAvailable, "占用重建剧")
			title := env.titleOf(t, 5001)
			env.seedEpisode(t, 5001, 1, 1, "materialized")
			oldPath := filepath.Join(mediaRoot, "tv", "旧路径", "占用重建剧 S01E01.strm")
			env.seedEpisodeArtifact(t, 5001, 1, 1, oldPath, "strm")
			expected := expectedStrm(t, mediaRoot, title, 1, 1)
			tc.occupy(t, expected)

			var recorded []EpisodeRef
			engine := env.newEngine(
				WithSourceFinder(cmsFinderFor(1)),
				WithMaterializer(writingMaterializer(t, env, mediaRoot, &recorded)),
			)
			report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{
				MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
			})
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if report.RebuiltEpisodes != 0 || report.RebuildFailed != 1 || report.Dropped != 0 || report.EpisodesReset != 0 {
				t.Fatalf("report = %+v, want a protected failure with evidence", report)
			}
			if len(recorded) != 0 {
				t.Fatalf("materializer was called for an occupied path: %+v", recorded)
			}
			if tc.wantKind == "foreign" {
				if body, _ := os.ReadFile(expected); string(body) != "USER FILE" {
					t.Fatalf("occupied file changed: %q", body)
				}
			}
			if rows, _ := env.aux.ListArtifactsByTitle(ctx, 5001); len(rows) != 1 {
				t.Fatalf("rows = %d, want the old registration kept", len(rows))
			}
			if got := env.episodeState(t, 5001, 1, 1); got != "materialized" {
				t.Fatalf("episode state = %q, want materialized kept", got)
			}
		})
	}
}

// TestLibraryRepairInterruptedWriteThenRegisters: a crash after the file was
// written but before the registration leaves trusted file content, which the
// next run adopts instead of rewriting.
func TestLibraryRepairInterruptedWriteThenRegisters(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 5101, registry.StateAvailable, "中断重建剧")
	title := env.titleOf(t, 5101)
	env.seedEpisode(t, 5101, 1, 1, "materialized")
	expected := expectedStrm(t, mediaRoot, title, 1, 1)

	interrupted := MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		for _, ref := range req.Episodes {
			writeFile(t, expectedStrm(t, mediaRoot, req.Title, ref.Season, ref.Episode),
				stableStrm(req.Title.TMDBID, ref.Season, ref.Episode))
		}
		return &MaterializeResult{}, fmt.Errorf("simulated crash after write")
	})
	engine := env.newEngine(WithSourceFinder(cmsFinderFor(1)), WithMaterializer(interrupted))
	first, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if first.RebuildFailed != 1 || first.RebuiltEpisodes != 0 || first.EpisodesReset != 0 {
		t.Fatalf("first report = %+v, want a failure that kept evidence", first)
	}
	if _, statErr := os.Stat(expected); statErr != nil {
		t.Fatalf("the simulated write did not happen: %v", statErr)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 5101); len(rows) != 0 {
		t.Fatalf("rows = %d, want none (the crash happened before registration)", len(rows))
	}

	secondEngine := env.newEngine()
	second, err := secondEngine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Force: true,
	})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if second.Registered != 1 || second.Failed != 0 {
		t.Fatalf("second report = %+v, want the trusted file adopted", second)
	}
	rows, err := env.aux.ListArtifactsByTitle(ctx, 5101)
	if err != nil || len(rows) != 1 || rows[0].Path == nil || *rows[0].Path != expected {
		t.Fatalf("rows = %+v (err=%v), want one registration at %q", rows, err, expected)
	}
	if got := env.episodeState(t, 5101, 1, 1); got != "materialized" {
		t.Fatalf("episode state = %q, want materialized", got)
	}
	third, err := secondEngine.ReconcileLibrary(ctx, LibraryRepairOptions{MediaRoot: mediaRoot, Apply: true, Force: true})
	if err != nil {
		t.Fatalf("third apply: %v", err)
	}
	if len(third.Actions) != 0 {
		t.Fatalf("third run actions = %+v, want convergence", third.Actions)
	}
}

// TestLibraryRepairDropSkipsChangedRegistration: the checked DELETE must not
// remove a row whose stored identity changed after the preview.
func TestLibraryRepairDropSkipsChangedRegistration(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 5201, registry.StateAvailable, "并发删除剧")
	title := env.titleOf(t, 5201)
	path := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 5201, 1, 1, path, "strm")
	guard, err := newLibraryRootGuard(mediaRoot)
	if err != nil {
		t.Fatalf("newLibraryRootGuard: %v", err)
	}
	planner := &libraryRepairPlanner{
		engine:    env.newEngine(),
		report:    &LibraryRepairReport{},
		mediaRoot: mediaRoot,
		guard:     guard,
	}
	action := LibraryRepairAction{
		Action: LibraryActionDropMissing, TMDBID: 5201, Season: 1, Episode: 1,
		ArtifactID: 1, Path: path, RegistryPath: "/somewhere/else.strm",
		Kind: "strm",
	}
	planner.report.Actions = []LibraryRepairAction{action}
	planner.applyDrops(ctx, env.newEngine().store.(artifactDeleter), nil)
	if planner.report.Actions[0].Applied || planner.report.Dropped != 0 {
		t.Fatalf("changed registration was deleted: %+v", planner.report.Actions[0])
	}
	if !strings.Contains(planner.report.Actions[0].Detail, "concurrently") {
		t.Fatalf("detail = %q, want the concurrent-change reason", planner.report.Actions[0].Detail)
	}
	if rows, _ := env.aux.ListArtifactsByTitle(ctx, 5201); len(rows) != 1 {
		t.Fatalf("rows = %d, want the registration kept", len(rows))
	}
}

// TestLibraryRepairForceDoesNotWidenScope: --force only lifts the mount
// confirmation. It must still leave every row/filesystem fact it cannot verify
// alone (here: an escaping registration whose outside file exists).
func TestLibraryRepairForceDoesNotWidenScope(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	mediaRoot := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{mediaRoot, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 5301, registry.StateAvailable, "强制范围剧")
	title := env.titleOf(t, 5301)

	// E01: genuinely missing, repairable under --force.
	env.seedEpisode(t, 5301, 1, 1, "materialized")
	env.seedEpisodeArtifact(t, 5301, 1, 1, expectedStrm(t, mediaRoot, title, 1, 1), "strm")
	// E02: an escaping registration with a real file outside the media root.
	outsideFile := filepath.Join(outside, "逃逸 S01E02.strm")
	writeFile(t, outsideFile, stableStrm(5301, 1, 2))
	env.seedEpisodeArtifact(t, 5301, 1, 2, outsideFile, "strm")

	report, err := env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Force: true,
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !report.Forced || report.Dropped != 1 || report.EpisodesReset != 1 || report.Mismatch != 1 {
		t.Fatalf("report = %+v, want only the missing row repaired", report)
	}
	rows, listErr := env.aux.ListArtifactsByTitle(ctx, 5301)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(rows) != 1 || rows[0].Path == nil || *rows[0].Path != outsideFile {
		t.Fatalf("rows = %+v, want only the escaping registration left", rows)
	}
	if _, statErr := os.Stat(outsideFile); statErr != nil {
		t.Fatalf("outside file was touched: %v", statErr)
	}
}

// TestLibraryRepairRebuildStaysStreamingWhenRulesPreferDisk is the
// stream-repair-vs-download-permission contract at the repair entry: `rk library reconcile --rebuild` is an explicit
// stream repair, so it must probe cms (manual source step), hand only streaming
// rows to the shared materializer, and never take the automated rule's download
// path — even when that rule prefers pan and `download:` permits it.
func TestLibraryRepairRebuildStaysStreamingWhenRulesPreferDisk(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
lifecycle:
  prune:
    enabled: false
`)
	mediaRoot := t.TempDir()
	env.seedTitle(t, 4710, registry.StateAvailable, "规则偏向盘")
	title := env.titleOf(t, 4710)
	env.seedEpisode(t, 4710, 1, 1, "materialized")
	e01Path := expectedStrm(t, mediaRoot, title, 1, 1)
	env.seedEpisodeArtifact(t, 4710, 1, 1, e01Path, "strm")

	// A pan row that would win an automated round by priority.
	kind, locator, priority := "pan", "/vol02/mount/规则偏向盘", 1
	if _, err := env.st.UpsertSource(ctx, &registry.Source{
		TMDBID: int64Ptr(4710), Kind: &kind, Locator: &locator, Priority: &priority,
		Alive: boolPtr(true),
	}); err != nil {
		t.Fatalf("UpsertSource(pan): %v", err)
	}

	var sawUnrestricted bool
	finder := SourceFinderFunc(func(ctx context.Context, req SourceRequest) (*SourceResult, error) {
		sawUnrestricted = req.Unrestricted
		return cmsFinderFor(1).FindSources(ctx, req)
	})
	var recorded []EpisodeRef
	var got RouteCapture
	materializer := MaterializerFunc(func(ctx context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		got.Sources, got.Route = req.Sources, req.Route
		return writingMaterializer(t, env, mediaRoot, &recorded).Materialize(ctx, req)
	})
	downloads := 0
	engine := env.newEngine(
		WithSourceFinder(finder),
		WithMaterializer(materializer),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			downloads++
			return nil, errors.New("reconcile --rebuild must never download")
		})),
	)

	report, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{
		MediaRoot: mediaRoot, Apply: true, Rebuild: true, Force: true,
	})
	if err != nil {
		t.Fatalf("apply --rebuild: %v", err)
	}
	if downloads != 0 {
		t.Fatalf("downloader calls = %d, want 0 (an explicit repair streams)", downloads)
	}
	if !sawUnrestricted {
		t.Fatal("the rebuild used the policy-bound source step; an explicit repair probes every channel")
	}
	if len(recorded) != 1 || recorded[0].Season != 1 || recorded[0].Episode != 1 {
		t.Fatalf("materializer was asked to write %+v, want exactly S01E01", recorded)
	}
	for _, source := range got.Sources {
		if source.Kind == nil || *source.Kind != rules.SourceKindCMS {
			t.Fatalf("materializer source kind = %v, want only cms rows", source.Kind)
		}
	}
	if got.Route.Download || got.Route.Action != rules.ActionStream || got.Route.Denial != rules.DenialManualRepair {
		t.Fatalf("materializer route = %+v, want the stream-only manual-repair decision", got.Route)
	}
	if report.RebuiltEpisodes != 1 || report.RebuildFailed != 0 {
		t.Fatalf("report = %+v, want one rebuilt episode", report)
	}
	if _, statErr := os.Stat(e01Path); statErr != nil {
		t.Fatalf("the planned episode was not rebuilt: %v", statErr)
	}
}

// RouteCapture records what a materializer saw, for the repair contract tests.
type RouteCapture struct {
	Sources []registry.Source
	Route   rules.RouteDecision
}

func TestLibraryRepairTitlePathClaim(t *testing.T) {
	for _, duringRefresh := range []bool{false, true} {
		env := newTestEnv(t, defaultRules)
		root := t.TempDir()
		env.seedTitle(t, 11, registry.StateAvailable, "同名")
		env.seedTitle(t, 22, registry.StateAvailable, "同名")
		env.seedEpisode(t, 11, 1, 1, "materialized")
		target := expectedStrm(t, root, env.titleOf(t, 11), 1, 1)
		if !duringRefresh {
			env.seedEpisodeArtifact(t, 22, 1, 1, filepath.Join("/container", relativeKey(root, target)), "strm")
		}
		finder := SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
			if !duringRefresh {
				t.Fatal("已占用路径仍取源")
			}
			env.seedEpisodeArtifact(t, 22, 1, 1, target, "strm")
			return &SourceResult{Sources: []SourceCandidate{{Kind: "cms", Locator: "siteA|42", Alive: boolPtr(true), Season: intPtr(1), Episode: intPtr(1)}}}, nil
		})
		engine := env.newEngine(WithSourceFinder(finder), WithMaterializer(MaterializerFunc(func(context.Context, MaterializeRequest) (*MaterializeResult, error) {
			t.Fatal("写入了另一作品的路径")
			return nil, nil
		})))
		r, err := engine.ReconcileLibrary(context.Background(), LibraryRepairOptions{MediaRoot: root, StoredRoot: "/container", TMDBID: 11, Apply: true, Force: true, Rebuild: true})
		if err != nil || r.Checked != 0 || r.Dropped != 0 || r.EpisodesReset != 0 || r.RebuiltEpisodes != 0 || env.episodeState(t, 11, 1, 1) != "materialized" {
			t.Fatalf("%+v %v", r, err)
		}
		if duringRefresh && (r.RebuildFailed != 1 || !strings.Contains(r.Actions[len(r.Actions)-1].Detail, "target path registered with different IDs")) || !duringRefresh && r.RebuildTargets != 0 {
			t.Fatalf("%+v", r.Actions)
		}
		rows, err := env.st.ListArtifacts(context.Background(), 0)
		if err != nil || len(rows) != 1 || *rows[0].TMDBID != 22 {
			t.Fatalf("%+v %v", rows, err)
		}
	}
}

func TestLibraryRepairRebuildSelectedTitleOnly(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	root := t.TempDir()
	for id, name := range map[int64]string{1: "第一部", 2: "第二部"} {
		env.seedTitle(t, id, registry.StateAvailable, name)
		env.seedEpisode(t, id, 1, 1, "materialized")
		env.seedEpisodeArtifact(t, id, 1, 1, expectedStrm(t, root, env.titleOf(t, id), 1, 1), "strm")
	}
	other := env.titleOf(t, 2)
	existing := expectedStrm(t, root, other, 1, 2)
	writeFile(t, existing, stableStrm(2, 1, 2))
	var refs []EpisodeRef
	engine := env.newEngine(WithSourceFinder(cmsFinderFor(1)), WithMaterializer(writingMaterializer(t, env, root, &refs)))
	ctx := context.Background()
	r, err := engine.ReconcileLibrary(ctx, LibraryRepairOptions{TMDBID: 1, MediaRoot: root, Apply: true, Force: true, Rebuild: true})
	if err != nil || r.Checked != 1 || r.RebuiltEpisodes != 1 || r.Registered != 0 || r.RemainingMissing != 0 || len(refs) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := os.Stat(expectedStrm(t, root, other, 1, 1)); !os.IsNotExist(err) {
		t.Fatalf("第二部被重建: %v", err)
	}
	rows, err := env.aux.ListArtifactsByTitle(ctx, 2)
	if err != nil || len(rows) != 1 || *rows[0].Episode != 1 || env.episodeState(t, 2, 1, 1) != "materialized" {
		t.Fatalf("%+v %v", rows, err)
	}
	sources, err := env.aux.ListSourcesByTitle(ctx, 2)
	if err != nil || len(sources) != 0 {
		t.Fatalf("%+v %v", sources, err)
	}
}
