package main

// the registry-side consistency check used when rebuilding the test
// library. The 2026-10-28 incident (artifact rows deleted by hand, episode rows
// left at materialized) is the exact shape this must catch.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// checkEnv is a temp data dir with one registry the test writes directly.
type checkEnv struct {
	dir string
	st  *store.Store
}

func newCheckEnv(t *testing.T) *checkEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &checkEnv{dir: dir, st: st}
}

func (e *checkEnv) addTitle(t *testing.T, tmdbID int64, name string) {
	t.Helper()
	now := int64(1)
	if err := e.st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name,
		State: registry.StateAvailable, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

func (e *checkEnv) addEpisode(t *testing.T, tmdbID int64, season, episode int, state string) {
	t.Helper()
	episodeState := registry.State(state)
	if err := e.st.UpsertEpisode(context.Background(), &registry.Episode{
		TMDBID: tmdbID, Season: season, Episode: episode, State: &episodeState,
	}); err != nil {
		t.Fatalf("UpsertEpisode(%d S%dE%d): %v", tmdbID, season, episode, err)
	}
}

func (e *checkEnv) addArtifact(t *testing.T, tmdbID int64, season, episode int, path string) {
	t.Helper()
	tmdb, s, ep := tmdbID, season, episode
	kind := "strm"
	if err := e.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Season: &s, Episode: &ep, Path: &path, Kind: &kind,
	}); err != nil {
		t.Fatalf("WriteArtifact(%s): %v", path, err)
	}
}

// TestLibraryCheckFindsArtifactEpisodeDrift is the regression test for the
// 2026-10-28 pitfall: an artifact deleted without resetting episode.state.
func TestLibraryCheckFindsArtifactEpisodeDrift(t *testing.T) {
	env := newCheckEnv(t)
	env.addTitle(t, 100, "黑暗荣耀")
	// E01: consistent (artifact + materialized row).
	env.addEpisode(t, 100, 1, 1, store.EpisodeStateMaterialized)
	env.addArtifact(t, 100, 1, 1, filepath.Join(env.dir, "media", "S01E01.strm"))
	// E02: artifact exists but the episode row claims something else.
	env.addEpisode(t, 100, 1, 2, store.EpisodeStateSourced)
	env.addArtifact(t, 100, 1, 2, filepath.Join(env.dir, "media", "S01E02.strm"))
	// E03: the artifact was deleted by hand, episode still says materialized.
	env.addEpisode(t, 100, 1, 3, store.EpisodeStateMaterialized)
	// E04: artifact with no episode row at all.
	env.addArtifact(t, 100, 1, 4, filepath.Join(env.dir, "media", "S01E04.strm"))

	report, err := auditLibrary(context.Background(), env.st)
	if err != nil {
		t.Fatalf("auditLibrary: %v", err)
	}
	if report.Artifacts != 3 {
		t.Errorf("artifacts = %d, want 3", report.Artifacts)
	}
	if report.Problems != 3 {
		t.Fatalf("problems = %d, want 3 (%+v / %+v)", report.Problems, report.ArtifactGap, report.EpisodeGap)
	}

	if report.ArtifactGap[0].TitleName != "黑暗荣耀" || report.EpisodeGap[0].TitleName != "黑暗荣耀" {
		t.Fatalf("缺少作品名: %+v", report)
	}
	reasons := map[string]int{}
	for _, row := range report.ArtifactGap {
		reasons[row.Reason]++
	}
	if reasons["episode_not_materialized"] != 1 {
		t.Errorf("episode_not_materialized = %d, want 1 (S01E02)", reasons["episode_not_materialized"])
	}
	if reasons["episode_missing"] != 1 {
		t.Errorf("episode_missing = %d, want 1 (S01E04)", reasons["episode_missing"])
	}
	if len(report.EpisodeGap) != 1 || report.EpisodeGap[0].Episode != 3 ||
		report.EpisodeGap[0].Reason != "artifact_missing" {
		t.Errorf("episode gaps = %+v, want S01E03 artifact_missing", report.EpisodeGap)
	}

	// The CLI renders the same report and exits non-zero on problems.
	out, _, err := runRoot(t, "library", "check", "--config", env.dir)
	if err == nil {
		t.Fatal("library check exited 0 although the registry is inconsistent")
	}
	if !strings.Contains(out, "artifact_missing") || !strings.Contains(out, "episode_not_materialized") {
		t.Errorf("text report does not name the problems:\n%s", out)
	}
}

// TestLibraryCheckCleanRegistry passes when everything agrees (including an
// episode that is only discovered: it has no artifact yet by design).
func TestLibraryCheckCleanRegistry(t *testing.T) {
	env := newCheckEnv(t)
	env.addTitle(t, 200, "黑暗荣耀")
	env.addEpisode(t, 200, 1, 1, store.EpisodeStateMaterialized)
	env.addArtifact(t, 200, 1, 1, filepath.Join(env.dir, "media", "S01E01.strm"))
	env.addEpisode(t, 200, 1, 2, store.EpisodeStateDiscovered)

	report, err := auditLibrary(context.Background(), env.st)
	if err != nil {
		t.Fatalf("auditLibrary: %v", err)
	}
	if report.Problems != 0 {
		t.Fatalf("problems = %d, want 0 (%+v / %+v)", report.Problems, report.ArtifactGap, report.EpisodeGap)
	}

	out, stderr, err := runRoot(t, "library", "check", "--config", env.dir)
	if err != nil {
		t.Fatalf("library check on a clean registry: %v\n%s%s", err, out, stderr)
	}
	if !strings.Contains(out, "records agree") {
		t.Errorf("text report does not say the registry is consistent:\n%s", out)
	}
}

// TestLibraryCheckJSON pins the machine-readable shape an agent consumes.
func TestLibraryCheckJSON(t *testing.T) {
	env := newCheckEnv(t)
	env.addTitle(t, 300, "黑暗荣耀")
	env.addEpisode(t, 300, 1, 1, store.EpisodeStateMaterialized)

	out, stderr, err := runRoot(t, "library", "check", "--config", env.dir, "--json")
	if err == nil {
		t.Fatalf("expected a non-zero exit for an inconsistent registry (stderr=%s)", stderr)
	}
	var report libraryCheckReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("--json output is not JSON: %v\n%s", err, out)
	}
	if report.Problems != 1 || len(report.EpisodeGap) != 1 {
		t.Fatalf("report = %+v, want one episode gap", report)
	}
	if report.Registry == "" {
		t.Error("report does not name the registry it read")
	}
}

// TestLibraryCheckAcceptsDesignNormalStates is the regression from the
// independent review: a movie artifact has no (season, episode) by design, and
// `sourced` / `missing` / `unverified` episodes legitimately have no artifact.
// Reporting them made a normal library look broken, so `problems = 0` was never
// achievable on a real library with a movie or a not-yet-complete season.
func TestLibraryCheckAcceptsDesignNormalStates(t *testing.T) {
	env := newCheckEnv(t)
	// TV title: one materialized episode with its artifact, plus the states that
	// do not claim a file.
	env.addTitle(t, 400, "黑暗荣耀")
	env.addEpisode(t, 400, 1, 1, store.EpisodeStateMaterialized)
	env.addArtifact(t, 400, 1, 1, filepath.Join(env.dir, "media", "S01E01.strm"))
	env.addEpisode(t, 400, 1, 2, store.EpisodeStateMissing)
	env.addEpisode(t, 400, 1, 3, store.EpisodeStateSourced)
	env.addEpisode(t, 400, 1, 4, store.EpisodeStateUnverified)

	// Movie title: artifact without coordinates is the designed shape.
	env.addMovieTitle(t, 401, "黑暗荣耀 电影版")
	env.addMovieArtifact(t, 401, filepath.Join(env.dir, "movies", "黑暗荣耀 电影版.mp4"))

	report, err := auditLibrary(context.Background(), env.st)
	if err != nil {
		t.Fatalf("auditLibrary: %v", err)
	}
	if report.Problems != 0 {
		t.Fatalf("problems = %d, want 0; artifact gaps = %+v, episode gaps = %+v",
			report.Problems, report.ArtifactGap, report.EpisodeGap)
	}

	out, stderr, err := runRoot(t, "library", "check", "--config", env.dir)
	if err != nil {
		t.Fatalf("library check on a normal registry: %v\n%s%s", err, out, stderr)
	}
	if !strings.Contains(out, "records agree") {
		t.Errorf("text report does not say the registry is consistent:\n%s", out)
	}
}

// TestLibraryCheckStillFlagsRealDrift keeps the check useful: a materialized
// episode without an artifact and a tv artifact without coordinates are still
// problems.
func TestLibraryCheckStillFlagsRealDrift(t *testing.T) {
	env := newCheckEnv(t)
	env.addTitle(t, 402, "黑暗荣耀")
	// materialized but no artifact: the 2026-10-28 shape.
	env.addEpisode(t, 402, 1, 1, store.EpisodeStateMaterialized)
	// artifact without (season, episode) on a tv title: cannot be matched.
	tmdbID := int64(402)
	path := filepath.Join(env.dir, "media", "uncoordinated.strm")
	kind := "strm"
	if err := env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdbID, Path: &path, Kind: &kind,
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}

	report, err := auditLibrary(context.Background(), env.st)
	if err != nil {
		t.Fatalf("auditLibrary: %v", err)
	}
	if report.Problems != 2 {
		t.Fatalf("problems = %d, want 2 (%+v / %+v)", report.Problems, report.ArtifactGap, report.EpisodeGap)
	}
	reasons := map[string]bool{}
	for _, row := range report.ArtifactGap {
		reasons[row.Reason] = true
	}
	for _, row := range report.EpisodeGap {
		reasons[row.Reason] = true
	}
	if !reasons["no_coordinates"] || !reasons["artifact_missing"] {
		t.Errorf("reasons = %v, want no_coordinates and artifact_missing", reasons)
	}
}

// addMovieTitle inserts a movie title (no episodes).
func (e *checkEnv) addMovieTitle(t *testing.T, tmdbID int64, name string) {
	t.Helper()
	now := int64(1)
	if err := e.st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: tmdbID, MediaType: "movie", NameZH: &name,
		State: registry.StateAvailable, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

// addMovieArtifact inserts the movie-shaped artifact (NULL season/episode).
func (e *checkEnv) addMovieArtifact(t *testing.T, tmdbID int64, path string) {
	t.Helper()
	tmdb, kind := tmdbID, "mp4"
	if err := e.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Path: &path, Kind: &kind,
	}); err != nil {
		t.Fatalf("WriteArtifact(%s): %v", path, err)
	}
}
