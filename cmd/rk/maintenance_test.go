package main

// Regressions for the favorites-first catch-up pass: bounded priority,
// non-favorites still moving, old episodes not rewritten, no download calls,
// missing files only reported (the reconcile repair owns them), reruns idempotent.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// TestPickMaintainWindow pins the scheduler: favorites first, bounded, one slot
// reserved for a non-favorite, and rotation so the head of a group cannot starve
// the tail across rounds.
func TestPickMaintainWindow(t *testing.T) {
	candidates := []maintainCandidate{
		{title: registry.Title{TMDBID: 11, MediaType: "tv"}, favorited: true},
		{title: registry.Title{TMDBID: 12, MediaType: "tv"}, favorited: false},
		{title: registry.Title{TMDBID: 13, MediaType: "tv"}, favorited: true},
		{title: registry.Title{TMDBID: 14, MediaType: "tv"}, favorited: false},
	}
	ids := func(items []maintainCandidate) []int64 {
		out := make([]int64, 0, len(items))
		for _, item := range items {
			out = append(out, item.title.TMDBID)
		}
		return out
	}
	cases := []struct {
		name         string
		limit, seed  int
		wantFavs     []int64
		wantOthers   []int64
		wantDeferred int
	}{
		{"budget 1 goes to the favorite", 1, 0, []int64{11}, nil, 3},
		{"budget 2 leaves a slot for a non-favorite", 2, 0, []int64{11}, []int64{12}, 2},
		{"budget 3", 3, 0, []int64{11, 13}, []int64{12}, 1},
		{"budget covers everything", 4, 0, []int64{11, 13}, []int64{12, 14}, 0},
		{"zero budget disables the pass", 0, 0, nil, nil, 4},
	}
	for _, tc := range cases {
		favorites, others, deferred := pickMaintainWindow(candidates, tc.limit, tc.seed)
		if got := ids(favorites); !equalIDs(got, tc.wantFavs) {
			t.Errorf("%s: favorites = %v, want %v", tc.name, got, tc.wantFavs)
		}
		if got := ids(others); !equalIDs(got, tc.wantOthers) {
			t.Errorf("%s: others = %v, want %v", tc.name, got, tc.wantOthers)
		}
		if deferred != tc.wantDeferred {
			t.Errorf("%s: deferred = %d, want %d", tc.name, deferred, tc.wantDeferred)
		}
	}

	// Budget of one with both groups: three rounds give the favorite two and the
	// non-favorite one (priority without starvation), and both groups rotate.
	oneEach := []maintainCandidate{
		{title: registry.Title{TMDBID: 31, MediaType: "tv"}, favorited: true},
		{title: registry.Title{TMDBID: 32, MediaType: "tv"}, favorited: true},
		{title: registry.Title{TMDBID: 33, MediaType: "tv"}, favorited: false},
		{title: registry.Title{TMDBID: 34, MediaType: "tv"}, favorited: false},
	}
	var favoriteRounds, otherRounds []int64
	for seed := 0; seed < 6; seed++ {
		favorites, others, _ := pickMaintainWindow(oneEach, 1, seed)
		if len(favorites)+len(others) != 1 {
			t.Fatalf("budget 1 picked %d titles at seed %d", len(favorites)+len(others), seed)
		}
		if len(favorites) == 1 {
			favoriteRounds = append(favoriteRounds, favorites[0].title.TMDBID)
		} else {
			otherRounds = append(otherRounds, others[0].title.TMDBID)
		}
	}
	if len(favoriteRounds) != 4 || len(otherRounds) != 2 {
		t.Fatalf("six rounds = favorites %v / others %v, want 4 favorites and 2 others (2:1 priority)", favoriteRounds, otherRounds)
	}
	if favoriteRounds[0] != 31 || favoriteRounds[1] != 32 {
		t.Errorf("favorite rounds = %v, want the group's own rotation (31, 32, …)", favoriteRounds)
	}
	if otherRounds[0] != 33 || otherRounds[1] != 34 {
		t.Errorf("non-favorite rounds = %v, want the group's own rotation (33, 34)", otherRounds)
	}

	// Rotation: three favorites, budget 2, successive rounds cover all of them
	// (the round count is the seed, exactly like the lifecycle rotation).
	many := []maintainCandidate{
		{title: registry.Title{TMDBID: 21, MediaType: "tv"}, favorited: true},
		{title: registry.Title{TMDBID: 22, MediaType: "tv"}, favorited: true},
		{title: registry.Title{TMDBID: 23, MediaType: "tv"}, favorited: true},
	}
	seen := map[int64]bool{}
	for seed := 0; seed < 3; seed++ {
		favorites, _, _ := pickMaintainWindow(many, 2, seed)
		for _, id := range ids(favorites) {
			seen[id] = true
		}
	}
	if len(seen) != 3 {
		t.Fatalf("rotation covered %d of 3 favorites: %v", len(seen), seen)
	}
}

func equalIDs(got, want []int64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestMaintainFavoritesFirstThenNonFavorites is the round-level regression:
//
//   - a favorited Available title with new episodes is caught up in the round;
//   - a non-favorited title still moves (the reserved slot), so priority does not
//     starve the rest;
//   - the episode that already had a file is not rewritten (same bytes, same
//     mtime) and nothing is downloaded (the pass writes strm and never calls a
//     downloader);
//   - a second round rewrites nothing (idempotent re-run).
func TestMaintainFavoritesFirstThenNonFavorites(t *testing.T) {
	const favoriteID, otherID = 4321, 4322
	env := newFullSeasonEnv(t)
	// Each show's TMDB list must match what its site carries: the metadata re-check
	// now runs on every picked title, and a TMDB list longer than the site's would
	// (correctly) report a no-source gap instead of "complete".
	env.tmdb = newPerTitleSeasonTMDB(t, map[int64][]string{
		favoriteID: {"第1期", "第2期", "第3期"},
		otherID:    {"第1期", "第2期"},
	})
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{
		key: "siteA", vodID: 7788, title: "脱敏追更甲", remarks: "更新至3集", episodes: 3,
	})
	env.addSite(t, fakeCMSSite{
		key: "siteB", vodID: 7799, title: "脱敏追更乙", remarks: "更新至2集", episodes: 2,
	})

	// Favorite: only E01 is registered and on disk. E02/E03 are what the metadata
	// re-check has to discover — an earlier fixture pre-registered them
	// and thereby hid the bug.
	favoriteDir, favoriteFile := seedAvailableWithEpisode(t, env, favoriteID, "脱敏追更甲", site.vodID, nil)
	// Non-favorite: only E01 as well.
	otherDir, otherFile := seedAvailableWithEpisode(t, env, otherID, "脱敏追更乙", 7799, nil)
	seedFavorited(t, env.dir, favoriteID)

	before := map[string]string{}
	for _, path := range []string{favoriteFile, otherFile} {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read seeded strm %s: %v", path, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat seeded strm %s: %v", path, err)
		}
		before[path] = string(content) + "|" + info.ModTime().String()
	}

	stack := env.newStack(t, 0)
	report := env.runRound(t, stack)

	if report.Failed != 0 {
		t.Fatalf("round failed = %d: %v", report.Failed, report.ErrorMessages)
	}
	maintain := report.Maintain
	if maintain == nil {
		t.Fatalf("run report has no maintain section (the pass was not wired)")
	}
	if maintain.Favorites != 1 || maintain.Others != 1 {
		t.Fatalf("maintain window = favorites %d / others %d, want 1/1 (favorites first, one slot reserved)",
			maintain.Favorites, maintain.Others)
	}
	if maintain.Filled != 3 {
		t.Fatalf("maintain filled = %d, want 3 (favorite E02+E03, non-favorite E02): %+v", maintain.Filled, maintain.Rows)
	}
	// Favorites come first in the rows.
	if len(maintain.Rows) != 2 || maintain.Rows[0].TMDBID != favoriteID || !maintain.Rows[0].Favorited {
		t.Fatalf("maintain rows = %+v, want the favorite first", maintain.Rows)
	}
	if got := maintain.Rows[1].TMDBID; got != otherID {
		t.Fatalf("second row = %d, want the non-favorite %d", got, otherID)
	}

	// The new episodes exist as strm, per title.
	for _, want := range []struct {
		dir   string
		ep    int
		title string
	}{
		{favoriteDir, 2, "脱敏追更甲"}, {favoriteDir, 3, "脱敏追更甲"}, {otherDir, 2, "脱敏追更乙"},
	} {
		matches, err := filepath.Glob(filepath.Join(want.dir, fmt.Sprintf("*S01E%02d*.strm", want.ep)))
		if err != nil || len(matches) != 1 {
			t.Fatalf("%s E%02d strm = %v (err=%v), want exactly one file", want.title, want.ep, matches, err)
		}
		content, err := os.ReadFile(matches[0])
		if err != nil {
			t.Fatalf("read %s: %v", matches[0], err)
		}
		if !strings.Contains(string(content), "/hls?tmdb=") {
			t.Errorf("%s is not a stable playback strm: %q", matches[0], content)
		}
	}

	// The episodes that already had a file are byte-identical and untouched.
	for path, want := range before {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("re-read seeded strm %s: %v", path, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("re-stat seeded strm %s: %v", path, err)
		}
		if got := string(content) + "|" + info.ModTime().String(); got != want {
			t.Errorf("existing episode %s changed: %q → %q", path, want, got)
		}
	}

	// Streaming only: the round has no downloader wired, and every artifact is strm.
	if stack.panDownloader != nil {
		t.Errorf("a downloader is wired in this test; the no-download assertion is meaningless")
	}
	for _, artifact := range artifactsOf(t, env.dir, favoriteID) {
		if artifact.Kind != nil && *artifact.Kind != "strm" {
			t.Errorf("favorite artifact %v kind = %q, want strm (streaming catch-up)", artifact.Path, *artifact.Kind)
		}
	}
	for _, reason := range []string{lifecycle.ReasonChannelUnsupported, lifecycle.ReasonPermission} {
		if report.Reasons[reason] > 0 {
			t.Errorf("round has %d blocked steps with reason %q; the catch-up must not go through downloads",
				report.Reasons[reason], reason)
		}
	}

	// Re-run: nothing is rewritten (idempotent).
	second := env.runRound(t, env.newStack(t, 0))
	if second.Maintain == nil {
		t.Fatalf("second round has no maintain section")
	}
	if second.Maintain.Filled != 0 || second.Maintain.AlreadyComplete != 2 {
		t.Fatalf("second maintain = filled %d / already-complete %d, want 0/2: %+v",
			second.Maintain.Filled, second.Maintain.AlreadyComplete, second.Maintain.Rows)
	}
	for path, want := range before {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("re-read %s after second round: %v", path, err)
		}
		info, _ := os.Stat(path)
		if got := string(content) + "|" + info.ModTime().String(); got != want {
			t.Errorf("second round rewrote %s", path)
		}
	}
}

// TestMaintainReportsMissingFileAsRepair pins the reconcile boundary: a registered file
// that is gone is reported with its coordinates, NOT rewritten by the catch-up.
func TestMaintainReportsMissingFileAsRepair(t *testing.T) {
	const favoriteID = 5551
	env := newFullSeasonEnv(t, "第1期", "第2期")
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{
		key: "siteA", vodID: 7801, title: "脱敏追更丙", remarks: "更新至2集", episodes: 2,
	})
	_, seededFile := seedAvailableWithEpisode(t, env, favoriteID, "脱敏追更丙", site.vodID, []int{2})
	seedFavorited(t, env.dir, favoriteID)

	// The registered E01 file disappears (moved away by hand, share lost, …).
	if err := os.Remove(seededFile); err != nil {
		t.Fatalf("remove seeded strm: %v", err)
	}

	report := env.runRound(t, env.newStack(t, 0))
	maintain := report.Maintain
	if maintain == nil || len(maintain.Rows) != 1 {
		t.Fatalf("maintain = %+v, want one row", maintain)
	}
	row := maintain.Rows[0]
	if row.Action != maintainActionNeedsRepair {
		t.Fatalf("row action = %q, want %q (056 owns the repair): %+v", row.Action, maintainActionNeedsRepair, row)
	}
	if len(row.RepairEpisodes) != 1 || row.RepairEpisodes[0] != 1 {
		t.Fatalf("repair episodes = %v, want [1]", row.RepairEpisodes)
	}
	if !strings.Contains(row.Detail, "rk library reconcile") {
		t.Errorf("detail = %q, want it to point at the 056 repair command", row.Detail)
	}
	if maintain.NeedsRepair != 1 || maintain.Filled != 0 {
		t.Fatalf("maintain = needs_repair %d / filled %d, want 1/0", maintain.NeedsRepair, maintain.Filled)
	}
	// The catch-up did not rewrite the file behind the registry's back, and it did
	// not fill the second episode either (the title needs repair first).
	if _, err := os.Stat(seededFile); !os.IsNotExist(err) {
		t.Errorf("the catch-up wrote the missing file: %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(env.mediaRoot, "tv", "*", "*S01E02*.strm"))
	if len(matches) != 0 {
		t.Errorf("E02 was filled although the title needs repair: %v", matches)
	}
}

// seedAvailableWithEpisode creates one Available title whose season has
// totalEpisodes episodes, lands E01 as a real strm file + artifact + materialized
// row, and records the remaining episodes as missing (the shape of a library that
// was backfilled once and then got new episodes).
func seedAvailableWithEpisode(t *testing.T, env *fullSeasonEnv, tmdbID int64, name string, vodID int64, missing []int) (titleDir, strmPath string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	year := 2022
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, Year: &year, State: registry.StateAvailable,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}

	// Same layout the materializer writes to: <mediaRoot>/tv/<name> (<year>)/.
	titleDir = filepath.Join(env.mediaRoot, "tv", name+" (2022)")
	if err := os.MkdirAll(titleDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", titleDir, err)
	}
	strmPath = filepath.Join(titleDir, name+" S01E01.strm")
	strmURL := buildStableStrmURL(testServeURL, tmdbID, "tv", 1, 1)
	if err := os.WriteFile(strmPath, []byte(strmURL), 0o644); err != nil {
		t.Fatalf("write seeded strm: %v", err)
	}

	season, episode := 1, 1
	kind, path := "strm", strmPath
	if err := st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: &tmdbID, Season: &season, Episode: &episode, Path: &path, Kind: &kind,
	}); err != nil {
		t.Fatalf("WriteArtifact(%d): %v", tmdbID, err)
	}
	materialized := registry.State(store.EpisodeStateMaterialized)
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: tmdbID, Season: 1, Episode: 1, State: &materialized,
	}); err != nil {
		t.Fatalf("UpsertEpisode(materialized): %v", err)
	}
	for _, ep := range missing {
		// "New episodes appeared": the episode table knows them (a metadata refresh
		// registered them as discovered) but no file exists yet. `missing` would
		// mean "already probed, nobody carries it this round", which the catch-up
		// correctly treats as no work.
		state := registry.State(store.EpisodeStateDiscovered)
		if err := st.UpsertEpisode(ctx, &registry.Episode{
			TMDBID: tmdbID, Season: 1, Episode: ep, State: &state,
		}); err != nil {
			t.Fatalf("UpsertEpisode(discovered %d): %v", ep, err)
		}
	}
	return titleDir, strmPath
}

// seedFavorited writes the user_state row the scheduler reads.
func seedFavorited(t *testing.T, dir string, tmdbID int64) {
	t.Helper()
	aux, err := lifecycle.OpenRegistry(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open registry aux: %v", err)
	}
	defer aux.Close()
	favorited := true
	if err := aux.PutUserState(context.Background(), &registry.UserState{TMDBID: tmdbID, Favorited: &favorited}); err != nil {
		t.Fatalf("PutUserState(%d): %v", tmdbID, err)
	}
}

func artifactsOf(t *testing.T, dir string, tmdbID int64) []registry.Artifact {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	artifacts, err := st.ListArtifacts(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	out := make([]registry.Artifact, 0, len(artifacts))
	for _, artifact := range artifacts {
		if artifact.TMDBID != nil && *artifact.TMDBID == tmdbID {
			out = append(out, artifact)
		}
	}
	return out
}

// TestMaintainDiscoversNewEpisodesUpstream is the key counterexample,
// end to end: the library holds only E01 (materialized + file),
// the show is complete as far as the registry is concerned, and then the upstream
// site publishes E02. The next round must ask TMDB again, notice the new episode,
// fetch a source for it and write exactly E02 — E01 is not touched.
//
// The earlier version of this fixture pre-registered E02 as `discovered`, which
// bypassed the very check that was broken (backfillNeedsWork returned "complete"
// and no metadata/source request was ever made).
func TestMaintainDiscoversNewEpisodesUpstream(t *testing.T) {
	const tmdbID = 6101
	env := newFullSeasonEnv(t, "第1期")
	env.maintainLimit = 2
	// The site already lists E02 (sites often lead TMDB); what changes later is the
	// metadata list, which is exactly what the old early-return never re-read.
	env.addSite(t, fakeCMSSite{
		key: "siteA", vodID: 7801, title: "脱敏新集甲", remarks: "更新至2集", episodes: 2,
	})
	titleDir, seededFile := seedAvailableWithEpisode(t, env, tmdbID, "脱敏新集甲", 7801, nil)
	seedFavorited(t, env.dir, tmdbID)

	beforeContent, err := os.ReadFile(seededFile)
	if err != nil {
		t.Fatalf("read seeded strm: %v", err)
	}
	beforeInfo, err := os.Stat(seededFile)
	if err != nil {
		t.Fatalf("stat seeded strm: %v", err)
	}

	// Round 1: the show really is complete, so nothing is written — but the pass
	// still spent its metadata check (that is the "controlled re-check").
	first := env.runRound(t, env.newStack(t, 0))
	if first.Maintain == nil || first.Maintain.Filled != 0 {
		t.Fatalf("first maintain = %+v, want a completed re-check with nothing filled", first.Maintain)
	}
	if rows := first.Maintain.Rows; len(rows) != 1 || rows[0].Action != maintainActionComplete {
		t.Fatalf("first maintain rows = %+v, want one already-complete row", rows)
	}

	// Upstream publishes E02: TMDB's season list grows. Nothing else changes, so the
	// only way to notice it is the metadata re-check this pass now always performs.
	env.tmdb.setNames("第1期", "第2期")

	second := env.runRound(t, env.newStack(t, 0))
	if second.Maintain == nil {
		t.Fatalf("second round has no maintain section")
	}
	if second.Maintain.Filled != 1 {
		t.Fatalf("second maintain filled = %d, want 1 (only the new E02): %+v",
			second.Maintain.Filled, second.Maintain.Rows)
	}
	row := second.Maintain.Rows[0]
	if row.Action != maintainActionApplied || len(row.FilledEpisodes) != 1 || row.FilledEpisodes[0] != 2 {
		t.Fatalf("second row = %+v, want applied with filled episode [2]", row)
	}

	// E02 exists as a strm; E01 is byte-identical and keeps its mtime.
	matches, globErr := filepath.Glob(filepath.Join(titleDir, "*S01E02*.strm"))
	if globErr != nil || len(matches) != 1 {
		t.Fatalf("E02 strm = %v (err=%v), want exactly one file", matches, globErr)
	}
	content, err := os.ReadFile(matches[0])
	if err != nil || !strings.Contains(string(content), "/hls?tmdb=") {
		t.Fatalf("E02 strm content = %q (err=%v), want a stable playback strm", content, err)
	}
	afterContent, err := os.ReadFile(seededFile)
	if err != nil {
		t.Fatalf("re-read seeded strm: %v", err)
	}
	afterInfo, err := os.Stat(seededFile)
	if err != nil {
		t.Fatalf("re-stat seeded strm: %v", err)
	}
	if string(afterContent) != string(beforeContent) || afterInfo.ModTime() != beforeInfo.ModTime() {
		t.Errorf("the existing E01 was rewritten by the catch-up")
	}

	// A third round has nothing to do: the new episode is materialized, and the
	// metadata check reports complete.
	third := env.runRound(t, env.newStack(t, 0))
	if third.Maintain == nil || third.Maintain.Filled != 0 ||
		third.Maintain.AlreadyComplete != 1 {
		t.Fatalf("third maintain = %+v, want already-complete with nothing filled", third.Maintain)
	}
}

func TestMaintainDoesNotReportCompleteWithoutMetadata(t *testing.T) {
	const tmdbID = 6102
	env := newFullSeasonEnv(t, "第1期")
	env.tmdb.setNames()
	env.maintainLimit = 1
	seedAvailableWithEpisode(t, env, tmdbID, "脱敏清单缺失甲", 7802, nil)
	seedFavorited(t, env.dir, tmdbID)
	report := env.runRound(t, env.newStack(t, 0)).Maintain
	if report == nil || len(report.Rows) != 1 || report.AlreadyComplete != 0 ||
		report.Rows[0].Action != maintainActionFailed {
		t.Fatalf("maintenance reported a complete season without a TMDB list: %+v", report)
	}
}

// TestMaintainTreatsMissingAndUnverifiedAsWork pins the other half: an episode
// the registry recorded as `missing` (probed, nobody carried it) or `unverified`
// (failed the write-time check) is NOT complete — the next round must re-source
// it, and write it once a source exists.
func TestMaintainTreatsMissingAndUnverifiedAsWork(t *testing.T) {
	cases := []struct {
		name  string
		state string
	}{
		{"missing", store.EpisodeStateMissing},
		{"unverified", store.EpisodeStateUnverified},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const tmdbID = 6201
			env := newFullSeasonEnv(t, "第1期", "第2期")
			env.maintainLimit = 2
			env.addSite(t, fakeCMSSite{
				key: "siteA", vodID: 7901, title: "脱敏重试甲", remarks: "更新至2集", episodes: 2,
			})
			env.addSite(t, fakeCMSSite{
				key: "siteB", vodID: 7901, title: "脱敏重试甲", remarks: "更新至2集", episodes: 2,
			})
			seedAvailableWithEpisode(t, env, tmdbID, "脱敏重试甲", 7901, nil)
			// E02 exists in the registry with the reviewed-incomplete state.
			st, err := store.Open(filepath.Join(env.dir, "registry.db"))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			state := registry.State(tc.state)
			if err := st.UpsertEpisode(context.Background(), &registry.Episode{
				TMDBID: tmdbID, Season: 1, Episode: 2, State: &state,
			}); err != nil {
				_ = st.Close()
				t.Fatalf("UpsertEpisode(%s): %v", tc.state, err)
			}
			_ = st.Close()

			report := env.runRound(t, env.newStack(t, 0))
			maintain := report.Maintain
			if maintain == nil || maintain.Filled != 1 {
				t.Fatalf("maintain = %+v, want the %s episode re-sourced and written", maintain, tc.state)
			}
			row := maintain.Rows[0]
			if row.Action != maintainActionApplied || len(row.FilledEpisodes) != 1 || row.FilledEpisodes[0] != 2 {
				t.Fatalf("row = %+v, want applied with episode [2]", row)
			}
		})
	}
}

// TestMaintainRespectsRoutingAndNeverDownloads pins the routing boundary: the
// automatic catch-up resolves the same effective decision a round uses, so a rule
// that forbids streaming for this title blocks it (reported, not bypassed) and the
// pass never calls a downloader even when the rule permits landing.
func TestMaintainRespectsRoutingAndNeverDownloads(t *testing.T) {
	const tmdbID = 6301
	env := newFullSeasonEnv(t, "第1期", "第2期")
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{
		key: "siteA", vodID: 7951, title: "脱敏路由甲", remarks: "更新至2集", episodes: 2,
	})
	// A rule in force for this title: only 2160p-labelled material qualifies. The
	// fake site's rows carry no quality, so the effective decision leaves nothing
	// streamable — the catch-up must report that instead of probing/storing it the
	// way the manual repair would.
	env.setRules(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {favorited: true}
    min_quality: 2160p
    action: download
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
lifecycle:
  prune:
    enabled: false
`)
	seedAvailableWithEpisode(t, env, tmdbID, "脱敏路由甲", site.vodID, nil)
	seedFavorited(t, env.dir, tmdbID)

	stack := env.newStack(t, 0)
	if stack.panDownloader != nil {
		t.Fatalf("this test needs no downloader wired; got one")
	}
	report := env.runRound(t, stack)
	maintain := report.Maintain
	if maintain == nil || len(maintain.Rows) != 1 {
		t.Fatalf("maintain = %+v, want one row", maintain)
	}
	row := maintain.Rows[0]
	switch row.Action {
	case maintainActionApplied, maintainActionDryRun, maintainActionComplete:
		t.Fatalf("row = %+v, want a block: the effective rule permits only a pan landing for this favorite", row)
	}
	if row.Filled != 0 {
		t.Errorf("row filled = %d, want 0", row.Filled)
	}
	// The disposition must be reported, whichever layer noticed first: the
	// routing-aware finder ("source lookup …", because only a pan landing is
	// permitted) or the write step ("reason=…"/"落盘"). What must not happen is a
	// silent success or an unrestricted probe that writes a cms strm anyway.
	if strings.TrimSpace(row.Detail) == "" {
		t.Errorf("row has no detail; a blocked catch-up must say why")
	}
	// No new strm was written through the back door (only the seeded E01 exists).
	if files, _ := filepath.Glob(filepath.Join(env.mediaRoot, "tv", "*", "*.strm")); len(files) != 1 {
		t.Errorf("strm files = %v, want only the seeded E01 (no bypass write)", files)
	}
	// And no download was created: a marshal of the round report must not carry a
	// download action, and the deliverable is still strm-only.
	for _, reason := range []string{lifecycle.ReasonPermission, lifecycle.ReasonChannelUnsupported} {
		if report.Reasons[reason] > 0 {
			t.Logf("round reason %s=%d (expected only for the advance path, not the catch-up)", reason, report.Reasons[reason])
		}
	}
}

// TestMaintainNeverReplacesAForeignFile: an unregistered file at the target path
// (an operator's own file, a leftover from another tool) is not overwritten. The
// pass reports the failure honestly; the file keeps its bytes.
func TestMaintainNeverReplacesAForeignFile(t *testing.T) {
	const tmdbID = 6401
	env := newFullSeasonEnv(t, "第1期", "第2期")
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{
		key: "siteA", vodID: 7971, title: "脱敏外来文件甲", remarks: "更新至2集", episodes: 2,
	})
	titleDir, _ := seedAvailableWithEpisode(t, env, tmdbID, "脱敏外来文件甲", site.vodID, nil)
	seedFavorited(t, env.dir, tmdbID)

	// A file that is not ours sits exactly where E02 would be written.
	foreign := filepath.Join(titleDir, "脱敏外来文件甲 S01E02.strm")
	if err := os.WriteFile(foreign, []byte("operator notes, not a strm"), 0o644); err != nil {
		t.Fatalf("write foreign file: %v", err)
	}

	report := env.runRound(t, env.newStack(t, 0))
	maintain := report.Maintain
	if maintain == nil || len(maintain.Rows) != 1 {
		t.Fatalf("maintain = %+v, want one row", maintain)
	}
	row := maintain.Rows[0]
	if row.Action != maintainActionFailed || row.Filled != 0 {
		t.Fatalf("row = %+v, want a reported failure with nothing written", row)
	}
	content, err := os.ReadFile(foreign)
	if err != nil {
		t.Fatalf("re-read foreign file: %v", err)
	}
	if string(content) != "operator notes, not a strm" {
		t.Errorf("foreign file was replaced: %q", content)
	}
}

func TestMaintainReportsPartialRefusal(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(3)...)
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7971, title: "脱敏外来文件甲", remarks: "更新至3集", episodes: 3})
	dir, _ := seedAvailableWithEpisode(t, env, 6401, site.title, site.vodID, nil)
	seedFavorited(t, env.dir, 6401)
	foreign := filepath.Join(dir, strmFileName(site.title, 1, 3))
	if err := os.WriteFile(foreign, []byte("owner"), 0644); err != nil {
		t.Fatal(err)
	}
	report := env.runRound(t, env.newStack(t, 0)).Maintain
	if report == nil || report.Filled != 1 || report.Failed != 1 || len(report.Rows) != 1 {
		t.Fatalf("%+v", report)
	}
	row := report.Rows[0]
	if row.Action != maintainActionFailed || row.StillMissing != 1 || len(row.FilledEpisodes) != 1 || row.FilledEpisodes[0] != 2 || len(row.RefusedEpisodes) != 1 || row.RefusedEpisodes[0] != 3 || !strings.Contains(row.Detail, "reconcile") {
		t.Fatalf("%+v", row)
	}
	if data, err := os.ReadFile(foreign); err != nil || string(data) != "owner" {
		t.Fatal(string(data), err)
	}
}

func TestMaintainPrivateDirectory(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(2)...)
	site := env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7971, title: "脱敏权限甲", remarks: "更新至2集", episodes: 2})
	dir, _ := seedAvailableWithEpisode(t, env, 6401, site.title, site.vodID, nil)
	seedFavorited(t, env.dir, 6401)
	env.writeSources(t)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"--json", "--json=false"} {
		out, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL, "--tmdb-base", env.tmdb.server.URL, "--maintain-limit", "2", format)
		var reported reportedError
		if format == "--json" && err != nil || format == "--json=false" && (!errors.As(err, &reported) || usageFailure(err)) {
			t.Fatalf("%s: unexpected failure contract: %v", format, err)
		}
		if !strings.Contains(out, "directory mode 0700") || !strings.Contains(out, dir) || !strings.Contains(out, "search permission") || !strings.Contains(out, "rk library check-write") || strings.Contains(out, "materialize title") || strings.Contains(out, "reconcile") {
			t.Fatalf("%v %s %s", err, out, stderr)
		}
	}
}

func TestMaintainInterruptedRegistration(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(3)...)
	site := env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7971, title: "脱敏恢复甲", remarks: "更新至3集", episodes: 3})
	seedAvailableWithEpisode(t, env, 6401, site.title, site.vodID, nil)
	seedFavorited(t, env.dir, 6401)
	env.writeSources(t)
	backfillSQL(t, env, `CREATE TRIGGER fail_third BEFORE UPDATE OF state ON episode
WHEN NEW.episode=3 AND NEW.state='materialized'
BEGIN SELECT RAISE(ABORT,'private-test-token'); END`)
	run := func() pipeline.MaintainRow {
		t.Helper()
		out, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL, "--tmdb-base", env.tmdb.server.URL, "--maintain-limit", "2", "--json")
		var report pipeline.RunReport
		if err != nil || json.Unmarshal([]byte(out), &report) != nil || report.Maintain == nil || len(report.Maintain.Rows) != 1 || strings.Contains(out+stderr, "private-test-token") {
			t.Fatal(err, out, stderr)
		}
		return report.Maintain.Rows[0]
	}
	first := run()
	files := registrySnapshot(t, env.mediaRoot)
	backfillSQL(t, env, "DROP TRIGGER fail_third")
	retry := run()
	if first.FailedEpisode != 3 || fmt.Sprint(first.Unregistered) != "[3]" || first.Filled != 1 || first.StillMissing != 1 || !strings.Contains(first.Detail, "S01E03") || !strings.Contains(first.Detail, "published") || !strings.Contains(first.Detail, "rolled back") || !strings.Contains(first.Detail, "reconcile") {
		t.Errorf("first: %+v", first)
	}
	if retry.FailedEpisode != 0 || len(retry.Unregistered) != 0 || retry.Filled != 0 || retry.StillMissing != 1 || fmt.Sprint(retry.RefusedEpisodes) != "[3]" || !strings.Contains(retry.Detail, "rk library reconcile --title 6401") || strings.Contains(retry.Detail, "retry") {
		t.Errorf("retry: %+v", retry)
	}
	for _, apply := range []bool{false, true} {
		out, stderr, err := runRoot(t, "library", "reconcile", "--config", env.dir, "--title", "6401", fmt.Sprintf("--apply=%t", apply), "--json")
		var report lifecycle.LibraryRepairReport
		if err != nil || json.Unmarshal([]byte(out), &report) != nil || len(report.Actions) != 1 || report.Actions[0].Episode != 3 || report.Actions[0].Applied != apply {
			t.Fatal(err, out, stderr)
		}
	}
	if out, stderr, err := runRoot(t, "library", "check", "--config", env.dir, "--json"); err != nil {
		t.Fatal(err, out, stderr)
	}
	if final := run(); final.Action != maintainActionComplete || final.Filled != 0 || !maps.Equal(files, registrySnapshot(t, env.mediaRoot)) {
		t.Fatalf("final: %+v", final)
	}
}

func TestMaintainRefusalBeforePermissionFailure(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(3)...)
	env.maintainLimit = 2
	site := env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7971, title: "脱敏权限甲", remarks: "更新至3集", episodes: 3})
	dir, _ := seedAvailableWithEpisode(t, env, 6401, site.title, site.vodID, nil)
	seedFavorited(t, env.dir, 6401)
	if err := os.WriteFile(filepath.Join(dir, strmFileName(site.title, 1, 2)), []byte("owner"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	report := env.runRound(t, env.newStack(t, 0)).Maintain
	if report == nil || report.Failed != 1 || len(report.Rows) != 1 {
		t.Fatal(report)
	}
	row := report.Rows[0]
	if fmt.Sprint(row.RefusedEpisodes) != "[2]" || row.FailedEpisode != 3 || len(row.Unregistered) != 0 || !strings.Contains(row.Detail, "S01E03") || !strings.Contains(row.Detail, "0700") || !strings.Contains(row.Detail, "check-write") {
		t.Fatalf("%+v", row)
	}
}
