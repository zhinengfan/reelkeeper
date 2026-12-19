package main

// Acceptance tests for the per-title episode cap, the one remaining content
// hard ceiling (limits.max_episodes_per_title). The discover/tv genre filter
// and the whole-title skip were removed.
//
// Hermetic like the full-season suite: fake TMDB and CMS via httptest, registry and
// media library in t.TempDir(). The real TMDB was only used by hand, read-only,
// to confirm the genre ids; nothing here touches it.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// setEpisodeCap rewrites <dir>/rules.yaml with the limits block. The
// rest of the document mirrors the one newFullSeasonEnv writes, so only the hard
// ceiling changes between cases.
func setEpisodeCap(t *testing.T, dir string, maxEpisodes int) {
	t.Helper()
	body := fmt.Sprintf(`match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
limits:
  max_episodes_per_title: %d
`, maxEpisodes)
	if err := os.WriteFile(filepath.Join(dir, "rules.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write rules.yaml (cap=%d): %v", maxEpisodes, err)
	}
}

// artifactRows reads the whole artifact table, sorted by path.
func artifactRows(t *testing.T, dir string) []registry.Artifact {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	rows, err := st.ListArtifacts(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	sort.Slice(rows, func(i, j int) bool {
		left, right := "", ""
		if rows[i].Path != nil {
			left = *rows[i].Path
		}
		if rows[j].Path != nil {
			right = *rows[j].Path
		}
		return left < right
	})
	return rows
}

// TestEpisodeCapWritesOnlyFirst60Of828: TMDB says 828
// episodes, limits.max_episodes_per_title is 60 → exactly 60 strm files, 60
// artifact rows, and the remaining 768 episode rows are `missing`. The title
// reaches Available (never Failed).
func TestEpisodeCapWritesOnlyFirst60Of828(t *testing.T) {
	const tmdbID = 136283
	const total, cap = 828, 60
	env := newFullSeasonEnv(t, episodeNames(total)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至828集", episodes: total})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)
	setEpisodeCap(t, env.dir, cap)

	report := env.runRound(t, env.newStack(t, 0))
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0 (errors: %v)", report.Failed, report.ErrorMessages)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (the cap must never fail the title)", got)
	}

	files := env.strmFiles(t)
	if len(files) != cap {
		t.Fatalf("strm files = %d, want %d: %v", len(files), cap, files)
	}
	for episode := 1; episode <= cap; episode++ {
		name := fmt.Sprintf("黑暗荣耀 S01E%02d.strm", episode)
		found := false
		for _, file := range files {
			if filepath.Base(file) == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing %s", name)
		}
	}

	artifacts := artifactRows(t, env.dir)
	if len(artifacts) != cap {
		t.Fatalf("artifact rows = %d, want %d", len(artifacts), cap)
	}
	for _, artifact := range artifacts {
		if artifact.Episode == nil || *artifact.Episode > cap {
			t.Fatalf("artifact = %+v, want episode <= %d", artifact, cap)
		}
	}

	episodes := env.episodeRows(t, tmdbID, 1)
	if len(episodes) != total {
		t.Fatalf("episode rows = %d, want %d (the table keeps the real total)", len(episodes), total)
	}
	missing := 0
	for _, episode := range episodes {
		state := ""
		if episode.State != nil {
			state = string(*episode.State)
		}
		switch {
		case episode.Episode <= cap && state != store.EpisodeStateMaterialized:
			t.Errorf("episode %d state = %q, want %q", episode.Episode, state, store.EpisodeStateMaterialized)
		case episode.Episode > cap && state != store.EpisodeStateMissing:
			t.Errorf("episode %d state = %q, want %q (beyond the cap)", episode.Episode, state, store.EpisodeStateMissing)
		}
		if episode.Episode > cap {
			missing++
		}
	}
	if missing != total-cap {
		t.Errorf("episodes beyond the cap = %d, want %d marked missing", missing, total-cap)
	}

	// Acceptance item 7: the warning and the materialize Detail both name the cap.
	joinedWarnings := strings.Join(env.warnings, "\n")
	if !strings.Contains(joinedWarnings, "capped at 60 of 828 episodes") {
		t.Errorf("warnings = %q, want \"capped at 60 of 828 episodes\"", joinedWarnings)
	}
	if !strings.Contains(joinedWarnings, "黑暗荣耀") {
		t.Errorf("warnings = %q, want the title name", joinedWarnings)
	}
	details := strings.Join(stepDetails(report), "\n")
	if !strings.Contains(details, "capped at 60 of 828 episodes") {
		t.Errorf("materialize step details = %q, want \"capped at 60 of 828 episodes\"", details)
	}
}

// TestEpisodeCapZeroWritesEveryEpisode: 0 = unlimited, so
// the same 828-episode show lands all 828 files and no cap line anywhere.
func TestEpisodeCapZeroWritesEveryEpisode(t *testing.T) {
	const tmdbID = 136283
	const total = 828
	env := newFullSeasonEnv(t, episodeNames(total)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至828集", episodes: total})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)
	setEpisodeCap(t, env.dir, 0)

	report := env.runRound(t, env.newStack(t, 0))
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0 (errors: %v)", report.Failed, report.ErrorMessages)
	}
	if files := env.strmFiles(t); len(files) != total {
		t.Fatalf("strm files = %d, want %d (0 = unlimited)", len(files), total)
	}
	if artifacts := artifactRows(t, env.dir); len(artifacts) != total {
		t.Fatalf("artifact rows = %d, want %d", len(artifacts), total)
	}
	if episodes := env.episodeRows(t, tmdbID, 1); len(episodes) != total {
		t.Fatalf("episode rows = %d, want %d", len(episodes), total)
	}
	if joined := strings.Join(env.warnings, "\n"); strings.Contains(joined, "capped at") {
		t.Errorf("warnings = %q, want no cap line when max_episodes_per_title=0", joined)
	}
	if details := strings.Join(stepDetails(report), "\n"); strings.Contains(details, "capped at") {
		t.Errorf("step details = %q, want no cap line when max_episodes_per_title=0", details)
	}
}

// TestEpisodeCapSecondCallSkipsExisting: after the first 60
// files exist, the second materialize call (the engine passes them as Existing)
// writes nothing — no new file, no new artifact, and the mtimes stay untouched.
func TestEpisodeCapSecondCallSkipsExisting(t *testing.T) {
	tmdbID := int64(136283)
	const total, cap = 828, 60
	ctx := context.Background()

	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	// The episode table as expectedEpisodes leaves it: 60 materialized, 768 missing.
	for episode := 1; episode <= total; episode++ {
		state := store.EpisodeStateMissing
		if episode <= cap {
			state = store.EpisodeStateMaterialized
		}
		name := fmt.Sprintf("第%d集", episode)
		if err := st.UpsertEpisode(ctx, &registry.Episode{
			TMDBID: tmdbID, Season: 1, Episode: episode, Name: &name,
			State: episodeRowStatePtr(state),
		}); err != nil {
			t.Fatalf("UpsertEpisode(S01E%02d): %v", episode, err)
		}
	}

	year := 2022
	name := "黑暗荣耀"
	title := &registry.Title{TMDBID: tmdbID, MediaType: "tv", NameZH: &name, Year: &year}
	now := time.Now().Unix()
	sources := make([]registry.Source, 0, cap)
	requested := make([]lifecycle.EpisodeRef, 0, cap)
	for episode := 1; episode <= cap; episode++ {
		season, number := 1, episode
		locator := "siteA|7788"
		sources = append(sources, registry.Source{
			TMDBID: &tmdbID, Season: &season, Episode: &number,
			Kind: stringPointerForTest("cms"), Locator: &locator,
			Alive: boolPointerForTest(true), CheckedAt: &now,
		})
		requested = append(requested, lifecycle.EpisodeRef{Season: season, Episode: number})
	}

	mediaRoot := t.TempDir()
	materializer := &autoMaterializer{
		mediaRoot:   mediaRoot,
		serveURL:    writeSetting{Value: "http://rk.test:7570", Valid: true},
		episodeRows: st,
		maxEpisodes: cap,
	}

	first, err := materializer.Materialize(ctx, lifecycle.MaterializeRequest{
		Title: title, Sources: sources, Episodes: requested,
	})
	if err != nil {
		t.Fatalf("first Materialize: %v", err)
	}
	if len(first.Artifacts) != cap {
		t.Fatalf("first call wrote %d artifacts, want %d", len(first.Artifacts), cap)
	}
	before := fileState(t, mediaRoot)
	if len(before) != cap {
		t.Fatalf("files after the first call = %d, want %d", len(before), cap)
	}

	// The second request keeps the same 60 episodes and passes what already has
	// an artifact as Existing — exactly what lifecycle.materializeScope returns on
	// the next round.
	second, err := materializer.Materialize(ctx, lifecycle.MaterializeRequest{
		Title: title, Sources: sources, Episodes: requested, Existing: requested,
	})
	if err != nil {
		t.Fatalf("second Materialize: %v", err)
	}
	if len(second.Artifacts) != 0 {
		t.Fatalf("second call wrote %d artifacts, want 0 (all 60 already exist)", len(second.Artifacts))
	}
	if !strings.Contains(second.Detail, "already materialized") {
		t.Errorf("second Detail = %q, want an \"already materialized\" note", second.Detail)
	}
	if !strings.Contains(second.Detail, "capped at 60 of 828 episodes") {
		t.Errorf("second Detail = %q, want the cap note", second.Detail)
	}
	after := fileState(t, mediaRoot)
	if len(after) != cap {
		t.Fatalf("files after the second call = %d, want %d", len(after), cap)
	}
	for path, beforeState := range before {
		afterState, ok := after[path]
		if !ok {
			t.Errorf("%s disappeared on the second call", path)
			continue
		}
		if !afterState.ModTime().Equal(beforeState.ModTime()) || afterState.Size() != beforeState.Size() {
			t.Errorf("%s was rewritten on the second call (mtime %s → %s)",
				path, beforeState.ModTime(), afterState.ModTime())
		}
	}
}

// TestEpisodeCapSecondRoundSkipsWrittenEpisodes is the round-level companion of
// the test above: a batch-limited first round writes episodes 1–30 and keeps the
// title in Sourced; the next round only writes 31–60, leaving the first 30 files
// untouched.
func TestEpisodeCapSecondRoundSkipsWrittenEpisodes(t *testing.T) {
	const tmdbID = 136283
	const total, cap = 828, 60
	env := newFullSeasonEnv(t, episodeNames(total)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至828集", episodes: total})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)
	setEpisodeCap(t, env.dir, cap)
	stack := env.newStack(t, 30)

	first := env.runRound(t, stack)
	if first.Failed != 0 {
		t.Fatalf("first round failed = %d (errors: %v)", first.Failed, first.ErrorMessages)
	}
	if files := env.strmFiles(t); len(files) != 30 {
		t.Fatalf("files after round 1 = %d, want 30 (batch-limited)", len(files))
	}
	if got := env.titleState(t, tmdbID); got != registry.StateSourced {
		t.Fatalf("title state after round 1 = %s, want Sourced (30 episodes still pending)", got)
	}
	before := fileState(t, env.mediaRoot)

	second := env.runRound(t, stack)
	if second.Failed != 0 {
		t.Fatalf("second round failed = %d (errors: %v)", second.Failed, second.ErrorMessages)
	}
	files := env.strmFiles(t)
	if len(files) != cap {
		t.Fatalf("files after round 2 = %d, want %d (never more than the cap)", len(files), cap)
	}
	after := fileState(t, env.mediaRoot)
	for path, beforeState := range before {
		afterState, ok := after[path]
		if !ok {
			t.Errorf("%s disappeared on round 2", path)
			continue
		}
		if !afterState.ModTime().Equal(beforeState.ModTime()) {
			t.Errorf("%s was rewritten on round 2 (mtime %s → %s)",
				path, beforeState.ModTime(), afterState.ModTime())
		}
	}
}

// fileState maps each strm path to its FileInfo for mtime comparisons.
func fileState(t *testing.T, mediaRoot string) map[string]os.FileInfo {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(mediaRoot, "tv", "*", "*.strm"))
	if err != nil {
		t.Fatalf("glob strm: %v", err)
	}
	state := make(map[string]os.FileInfo, len(files))
	for _, file := range files {
		info, statErr := os.Stat(file)
		if statErr != nil {
			t.Fatalf("stat %s: %v", file, statErr)
		}
		state[file] = info
	}
	return state
}

// TestEpisodeCapConfigLoadsIntoRules keeps the local helper honest: the YAML it
// writes is what config.LoadRules reads as 60.
func TestEpisodeCapConfigLoadsIntoRules(t *testing.T) {
	dir := t.TempDir()
	setEpisodeCap(t, dir, 60)
	rules, err := config.LoadRules(filepath.Join(dir, "rules.yaml"))
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if got := rules.Limits.MaxEpisodesPerTitle; got != 60 {
		t.Errorf("max_episodes_per_title = %d, want 60", got)
	}
}
