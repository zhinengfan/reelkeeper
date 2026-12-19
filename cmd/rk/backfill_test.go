package main

// Acceptance tests for backfill: fill the missing episodes of titles that are
// already past Sourced, without moving their lifecycle state. Everything is
// hermetic: the CMS site and TMDB are httptest servers, the registry and the
// media library live in t.TempDir(), and no test touches the real TMDB, a real
// CMS, the NAS or Docker. The fakes (newFullSeasonEnv, addSite, episodeNames,
// seed* helpers, the strm/state/row readers) come from auto_full_season_test.go:
// backfill is supposed to run the *same* source planner as `rk auto`, so the
// tests drive it against the same fakes.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// seedLandedTitle creates the production shape backfill is about: a title already
// in a late state with exactly one artifact and one strm file for S01E01, staged
// 24 hours in the past so a rewrite is visible in the mtime.
func seedLandedTitle(t *testing.T, env *fullSeasonEnv, tmdbID int64, name string, year int, state registry.State) string {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	now := time.Now().Unix()
	from := "test"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, Year: &year,
		State: state, DiscoveredFrom: &from, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}

	dir := filepath.Join(env.mediaRoot, "tv", mediaDirName(name, strconv.Itoa(year)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	path := filepath.Join(dir, strmFileName(name, 1, 1))
	if err := os.WriteFile(path, []byte("http://old/strm\n"), 0o644); err != nil {
		t.Fatalf("write old strm: %v", err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("age strm: %v", err)
	}
	season, episode := 1, 1
	if err := st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdbID, Season: &season, Episode: &episode,
		Path: &path, Kind: stringPointerForTest("strm"), WrittenAt: &now,
	}); err != nil {
		t.Fatalf("WriteArtifact(%d S01E01): %v", tmdbID, err)
	}
	return path
}

// runBackfill executes `rk episode backfill` against the env's fakes.
func (env *fullSeasonEnv) runBackfill(t *testing.T, sourcesPath string, args ...string) (string, string, error) {
	t.Helper()
	base := []string{
		"episode", "backfill",
		"--config", env.dir,
		"--sources", sourcesPath,
		"--media-root", env.mediaRoot,
		"--serve-url", "http://rk.test:7570",
		"--tmdb-base", env.tmdb.server.URL,
	}
	return runRoot(t, append(base, args...)...)
}

// runBackfillJSON runs the command with --json and decodes the report.
func (env *fullSeasonEnv) runBackfillJSON(t *testing.T, sourcesPath string, args ...string) *episodeBackfillReport {
	t.Helper()
	stdout, stderr, err := env.runBackfill(t, sourcesPath, append(args, "--json")...)
	if err != nil {
		t.Fatalf("episode backfill %v: %v (stderr: %s)", args, err, stderr)
	}
	var report episodeBackfillReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode backfill --json: %v\n%s", err, stdout)
	}
	return &report
}

// rowByID returns one title row from a report.
func rowByID(t *testing.T, report *episodeBackfillReport, tmdbID int64) episodeBackfillTitle {
	t.Helper()
	for _, row := range report.Rows {
		if row.TMDBID == tmdbID {
			return row
		}
	}
	t.Fatalf("report has no row for tmdb %d (rows: %+v)", tmdbID, report.Rows)
	return episodeBackfillTitle{}
}

// mtimeOf reads a file's modification time.
func mtimeOf(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.ModTime()
}

func registrySnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// Directory mtimes catch SQLite sidecars removed before the command exits.
		files[path] = fmt.Sprint(info.Mode(), " ", info.ModTime())
		if !entry.IsDir() {
			files[path] += " " + hashFile(t, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// expectEpisodesRange asserts an episode list is exactly from..to.
func expectEpisodesRange(t *testing.T, got []int, from, to int, context string) {
	t.Helper()
	want := make([]int, 0, to-from+1)
	for episode := from; episode <= to; episode++ {
		want = append(want, episode)
	}
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", context, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", context, got, want)
		}
	}
}

// addMultiTitleSite registers one fake CMS site whose search answer carries one
// item per show. A single site carrying a whole library is the normal shape, and
// the selector's title gate is what keeps each show's episode list separate.
func (env *fullSeasonEnv) addMultiTitleSite(t *testing.T, key string, items ...fakeCMSSite) {
	t.Helper()
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if item.title == "" {
			t.Fatalf("addMultiTitleSite(%s): item without a title", key)
		}
		if item.year == "" {
			item.year = "2022"
		}
		if item.remarks == "" {
			item.remarks = "更新至16集 1080P"
		}
		if item.actor == "" {
			item.actor = "宋慧乔"
		}
		playURL := ""
		if item.episodes > 0 {
			segments := make([]string, 0, item.episodes)
			for number := 1; number <= item.episodes; number++ {
				segments = append(segments, fmt.Sprintf("第%02d集$%s/cdn/%s/%d/e%d.m3u8",
					number, env.cms.URL, key, item.vodID, number))
			}
			playURL = strings.Join(segments, "#")
		}
		parts = append(parts, fmt.Sprintf(
			`{"vod_id":%d,"vod_name":%q,"vod_year":%q,"vod_area":"韩国","vod_class":"韩剧","vod_remarks":%q,"vod_play_from":"主线","vod_play_url":%q,"vod_actor":%q}`,
			item.vodID, item.title, item.year, item.remarks, playURL, item.actor))
	}
	env.sites = append(env.sites, &fakeCMSSite{key: key, title: key})
	path := "/" + key + "/api.php/provide/vod/"
	env.mu.Lock()
	env.bodies[path] = `{"code":1,"list":[` + strings.Join(parts, ",") + `]}`
	// L1 resolves a single item by id at write time; register every item
	// so one site carrying several shows can answer a detail request.
	env.details[path] = make(map[string]string, len(items))
	for index, item := range items {
		env.details[path][strconv.FormatInt(item.vodID, 10)] = parts[index]
	}
	env.mu.Unlock()
}

// sourceRowCount counts the recorded source rows of a title.
func (env *fullSeasonEnv) sourceRowCount(t *testing.T, tmdbID int64) int {
	t.Helper()
	return len(env.sourceRows(t, tmdbID))
}

func TestBackfillPreviewRegistry(t *testing.T) {
	const tmdbID = 136283
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{"missing", os.ErrNotExist},
		{"incompatible", store.ErrSchemaIncompatible},
		{"read-only", nil},
		{"writable", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFullSeasonEnv(t, episodeNames(2)...)
			env.mediaRoot = filepath.Join(env.dir, "media")
			env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
			sourcesPath := env.writeSources(t)
			if err := os.Remove(filepath.Join(env.dir, "corrections.yaml")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(env.dir, "registry.db")
			if tc.wantErr == nil {
				seedLandedTitle(t, env, tmdbID, "黑暗荣耀", 2022, registry.StateAvailable)
			}
			switch tc.name {
			case "incompatible":
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec("CREATE TABLE artifact (id INTEGER PRIMARY KEY, path TEXT)")
				if err := errors.Join(err, db.Close()); err != nil {
					t.Fatal(err)
				}
			case "read-only":
				if err := os.Chmod(path, 0o444); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(env.dir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(env.dir, 0o755) })
			}

			before := registrySnapshot(t, env.dir)
			stdout, stderr, err := env.runBackfill(t, sourcesPath, "--json")
			if after := registrySnapshot(t, env.dir); !maps.Equal(before, after) {
				t.Errorf("preview changed files: before=%v after=%v", before, after)
			}
			if !strings.Contains(stderr, "corrections.yaml") {
				t.Errorf("missing configuration warning on stderr: %q", stderr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("preview error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if stdout != "" {
					t.Errorf("unexpected stdout on registry error: %q", stdout)
				}
				return
			}
			var report episodeBackfillReport
			if err := json.Unmarshal([]byte(stdout), &report); err != nil {
				t.Fatalf("invalid JSON on stdout: %v\n%s", err, stdout)
			}
			row := rowByID(t, &report, tmdbID)
			if !report.DryRun || row.Action != backfillActionDryRun || row.Have != 1 || row.Fillable != 1 {
				t.Fatalf("expected a read-only preview of E02: %+v", report)
			}
			expectEpisodesRange(t, row.MissingEpisodes, 2, 2, "missing_episodes")
		})
	}
}

func TestBackfillPreviewKeepsArtifactsScopedToTitle(t *testing.T) {
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, episodes: 2})
	seedLandedTitle(t, env, 18, "黑暗荣耀", 2022, registry.StateAvailable)
	seedSourcedTitle(t, env.dir, 19, "另一部剧", 2022, nil, []int{2}, env.mediaRoot)

	sources := env.writeSources(t)
	for _, args := range [][]string{{"--title", "0"}, {"--title", "-1"}, {"--title", " "}, {"--season", "2"}} {
		if _, _, err := env.runBackfill(t, sources, args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	report := env.runBackfillJSON(t, sources, "--title", "18")
	if row := rowByID(t, report, 18); row.Have != 1 {
		t.Fatalf("expected only this title's E01, got %+v", row)
	}
}

// TestBackfillDryRunReportsMissingEpisodesAndWritesNothing:
// an Available title holding only S01E01 is reported as "would fill E02..E16",
// and neither the media library nor the registry is touched.
func TestBackfillDryRunReportsMissingEpisodesAndWritesNothing(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至16集 1080P", episodes: 16})
	episodeOne := seedLandedTitle(t, env, tmdbID, "黑暗荣耀", 2022, registry.StateAvailable)
	sourcesPath := env.writeSources(t)

	before := mtimeOf(t, episodeOne)
	report := env.runBackfillJSON(t, sourcesPath, "--dry-run") // explicit; it is also the default

	if !report.DryRun {
		t.Fatalf("report.DryRun = false, want true")
	}
	if report.Matched != 1 || report.Processed != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 matched / 1 processed / 0 failed", report)
	}
	row := rowByID(t, report, tmdbID)
	if row.Action != backfillActionDryRun {
		t.Fatalf("action = %q, want %q", row.Action, backfillActionDryRun)
	}
	if row.Target != 16 || row.Have != 1 || row.Missing != 15 {
		t.Fatalf("target/have/missing = %d/%d/%d, want 16/1/15", row.Target, row.Have, row.Missing)
	}
	if row.Filled != 0 || row.StillMissing != 15 {
		t.Fatalf("filled/still_missing = %d/%d, want 0/15", row.Filled, row.StillMissing)
	}
	if row.Fillable != 15 || row.NoSource != 0 {
		t.Fatalf("fillable/no_source = %d/%d, want 15/0", row.Fillable, row.NoSource)
	}
	expectEpisodesRange(t, row.MissingEpisodes, 2, 16, "missing_episodes")

	// Zero library changes: the one file, byte-identical, same mtime.
	files := env.strmFiles(t)
	if len(files) != 1 || files[0] != episodeOne {
		t.Fatalf("strm files = %v, want only %s", files, episodeOne)
	}
	if got := mtimeOf(t, episodeOne); !got.Equal(before) {
		t.Fatalf("E01 mtime changed during dry-run: %s → %s", before, got)
	}
	if body, err := os.ReadFile(episodeOne); err != nil || string(body) != "http://old/strm\n" {
		t.Fatalf("E01 content = %q (err %v), want the untouched old strm", body, err)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (a dry-run must not move it)", got)
	}

	// Zero registry changes: the read-only finder has no episode-table writer, and
	// no source row is upserted either.
	if rows := env.episodeRows(t, tmdbID, 1); len(rows) != 0 {
		t.Fatalf("episode rows = %d, want 0 after a dry-run", len(rows))
	}
	if rows := env.sourceRowCount(t, tmdbID); rows != 0 {
		t.Fatalf("source rows = %d, want 0 after a dry-run", rows)
	}
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if n, err := st.CountEventsByTopic(context.Background(), "title.materialized"); err != nil || n != 0 {
		t.Fatalf("title.materialized events = %d (err %v), want 0: a dry-run writes no transition", n, err)
	}
}

// ---------------------------------------------------------------------------
// --apply fills the season, E01 stays untouched, rerun is a no-op
// ---------------------------------------------------------------------------

// TestBackfillApplyFillsTheSeasonAndKeepsEpisodeOne:
// --apply writes E02..E16, episode 1's mtime does not change, the title stays
// Available, and a second --apply writes not a single byte.
func TestBackfillApplyFillsTheSeasonAndKeepsEpisodeOne(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至16集 1080P", episodes: 16})
	episodeOne := seedLandedTitle(t, env, tmdbID, "黑暗荣耀", 2022, registry.StateAvailable)
	sourcesPath := env.writeSources(t)

	before := mtimeOf(t, episodeOne)
	report := env.runBackfillJSON(t, sourcesPath, "--apply")
	if report.DryRun {
		t.Fatalf("report.DryRun = true, want false with --apply")
	}
	row := rowByID(t, report, tmdbID)
	if row.Action != backfillActionApplied || row.Filled != 15 || row.StillMissing != 0 {
		t.Fatalf("row = %+v, want applied / filled 15 / still 0", row)
	}

	files := env.strmFiles(t)
	if len(files) != 16 {
		t.Fatalf("strm files = %d, want 16: %v", len(files), files)
	}
	if got := mtimeOf(t, episodeOne); !got.Equal(before) {
		t.Fatalf("E01 mtime changed by --apply: %s → %s (existing episodes must never be rewritten)", before, got)
	}
	if body, err := os.ReadFile(episodeOne); err != nil || string(body) != "http://old/strm\n" {
		t.Fatalf("E01 content = %q (err %v), want the untouched old strm", body, err)
	}
	contents := env.strmContents(t)
	for episode := 2; episode <= 16; episode++ {
		name := strmFileName("黑暗荣耀", 1, episode)
		// backfill writes the same stable address as rk auto.
		want := "http://rk.test:7570/hls?tmdb=" + strconv.FormatInt(tmdbID, 10) +
			"&type=tv&season=1&ep=" + strconv.Itoa(episode) + "\n"
		if contents[name] != want {
			t.Errorf("%s = %q, want %q", name, contents[name], want)
		}
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (backfill must not migrate it)", got)
	}

	// Episode-level progress lives in the episode table.
	rows := env.episodeRows(t, tmdbID, 1)
	if len(rows) != 16 {
		t.Fatalf("episode rows = %d, want 16", len(rows))
	}
	for _, episode := range rows {
		if episode.State == nil || string(*episode.State) != store.EpisodeStateMaterialized {
			t.Fatalf("episode %d state = %v, want %q", episode.Episode, episode.State, store.EpisodeStateMaterialized)
		}
	}

	// Idempotence: a second --apply hears "already complete" from the registry and
	// writes nothing — every mtime, not just E01's, is unchanged.
	mtimes := make(map[string]time.Time, len(files))
	for _, file := range files {
		mtimes[file] = mtimeOf(t, file)
	}
	second := env.runBackfillJSON(t, sourcesPath, "--apply")
	secondRow := rowByID(t, second, tmdbID)
	if secondRow.Filled != 0 || second.Filled != 0 {
		t.Fatalf("second run filled = %d / %d, want 0 (idempotent)", secondRow.Filled, second.Filled)
	}
	if secondRow.Action != backfillActionComplete {
		t.Fatalf("second run action = %q, want %q", secondRow.Action, backfillActionComplete)
	}
	if second.Processed != 0 {
		t.Fatalf("second run processed = %d, want 0 (nothing left to search)", second.Processed)
	}
	for file, before := range mtimes {
		if got := mtimeOf(t, file); !got.Equal(before) {
			t.Fatalf("%s mtime changed on the idempotent second run: %s → %s", file, before, got)
		}
	}
	if files := env.strmFiles(t); len(files) != 16 {
		t.Fatalf("strm files after second run = %d, want 16", len(files))
	}
}

// ---------------------------------------------------------------------------
// Watching titles are backfilled too
// ---------------------------------------------------------------------------

// TestBackfillCoversWatchingTitles: the show
// the user is following is the one that most needs its remaining episodes.
func TestBackfillCoversWatchingTitles(t *testing.T) {
	const tmdbID = 152281
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 8899, remarks: "更新至16集", episodes: 16})
	seedLandedTitle(t, env, tmdbID, "黑暗荣耀", 2022, registry.StateWatching)
	sourcesPath := env.writeSources(t)

	report := env.runBackfillJSON(t, sourcesPath, "--apply")
	row := rowByID(t, report, tmdbID)
	if row.State != string(registry.StateWatching) {
		t.Fatalf("reported state = %q, want Watching", row.State)
	}
	if row.Filled != 15 {
		t.Fatalf("filled = %d, want 15", row.Filled)
	}
	if files := env.strmFiles(t); len(files) != 16 {
		t.Fatalf("strm files = %d, want 16", len(files))
	}
	if got := env.titleState(t, tmdbID); got != registry.StateWatching {
		t.Fatalf("title state = %s, want Watching (backfill must not migrate it)", got)
	}
}

// ---------------------------------------------------------------------------
// --limit processes a batch and the next run continues
// ---------------------------------------------------------------------------

// TestBackfillLimitProcessesABatchAndContinues: --limit caps
// how many titles are searched, the JSON says how many are left, and a second run
// continues with the ones that still need work instead of re-searching the head.
func TestBackfillLimitProcessesABatchAndContinues(t *testing.T) {
	shows := []struct {
		tmdbID int64
		name   string
		vodID  int64
	}{
		{4101, "黑暗荣耀", 7001},
		{4102, "信号", 7002},
		{4103, "秘密森林", 7003},
	}
	env := newFullSeasonEnv(t, episodeNames(16)...)
	items := make([]fakeCMSSite, 0, len(shows))
	for _, show := range shows {
		items = append(items, fakeCMSSite{vodID: show.vodID, title: show.name, year: "2022", remarks: "更新至16集", episodes: 16})
	}
	env.addMultiTitleSite(t, "siteA", items...)
	for _, show := range shows {
		seedLandedTitle(t, env, show.tmdbID, show.name, 2022, registry.StateAvailable)
	}
	sourcesPath := env.writeSources(t)

	first := env.runBackfillJSON(t, sourcesPath, "--apply", "--limit", "2")
	if first.Matched != 3 || first.Processed != 2 || first.Remaining != 1 {
		t.Fatalf("first run = matched %d / processed %d / remaining %d, want 3 / 2 / 1",
			first.Matched, first.Processed, first.Remaining)
	}
	filled := 0
	for _, row := range first.Rows {
		filled += row.Filled
	}
	if filled != 30 {
		t.Fatalf("first run filled = %d, want 30 (two seasons of 15 missing episodes)", filled)
	}
	if files := env.strmFiles(t); len(files) != 1+16+16 {
		t.Fatalf("strm files after first run = %d, want 33 (two seasons backfilled, one untouched)", len(files))
	}

	second := env.runBackfillJSON(t, sourcesPath, "--apply", "--limit", "2")
	if second.Processed != 1 || second.Remaining != 0 || second.Skipped != 2 {
		t.Fatalf("second run = processed %d / remaining %d / skipped %d, want 1 / 0 / 2",
			second.Processed, second.Remaining, second.Skipped)
	}
	secondRow := rowByID(t, second, shows[2].tmdbID)
	if secondRow.Filled != 15 {
		t.Fatalf("second run filled %d episodes of %s, want 15", secondRow.Filled, shows[2].name)
	}
	if files := env.strmFiles(t); len(files) != 48 {
		t.Fatalf("strm files after second run = %d, want 48 (three complete seasons)", len(files))
	}
	for _, show := range shows {
		if got := env.titleState(t, show.tmdbID); got != registry.StateAvailable {
			t.Fatalf("%s state = %s, want Available", show.name, got)
		}
	}
}

// ---------------------------------------------------------------------------
// cap at what the site really carries (no 404s)
// ---------------------------------------------------------------------------

// TestBackfillCapsAtTheSiteEpisodeCount: TMDB says 16 but the
// site only carries 8, so only up to episode 8 is written and the remaining 8 are
// reported as no-source (writing E09 would 404 at play time).
func TestBackfillCapsAtTheSiteEpisodeCount(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至8集", episodes: 8})
	seedLandedTitle(t, env, tmdbID, "黑暗荣耀", 2022, registry.StateAvailable)
	sourcesPath := env.writeSources(t)

	report := env.runBackfillJSON(t, sourcesPath, "--apply")
	row := rowByID(t, report, tmdbID)
	if row.Target != 16 || row.Have != 1 || row.Missing != 15 {
		t.Fatalf("target/have/missing = %d/%d/%d, want 16/1/15", row.Target, row.Have, row.Missing)
	}
	if row.Filled != 7 || row.StillMissing != 8 {
		t.Fatalf("filled/still_missing = %d/%d, want 7/8", row.Filled, row.StillMissing)
	}
	if row.NoSource != 8 {
		t.Fatalf("no_source = %d, want 8 (E09..E16)", row.NoSource)
	}
	expectEpisodesRange(t, row.NoSourceEpisodes, 9, 16, "no_source_episodes")

	files := env.strmFiles(t)
	if len(files) != 8 {
		t.Fatalf("strm files = %d, want 8 (E01 already landed + E02..E08)", len(files))
	}
	for _, file := range files {
		if strings.Contains(filepath.Base(file), "S01E09") {
			t.Fatalf("wrote %s although the site only carries 8 episodes", file)
		}
	}
	rows := env.episodeRows(t, tmdbID, 1)
	if len(rows) != 16 {
		t.Fatalf("episode rows = %d, want 16 (TMDB's list)", len(rows))
	}
	states := make(map[int]string, len(rows))
	for _, episode := range rows {
		state := ""
		if episode.State != nil {
			state = string(*episode.State)
		}
		states[episode.Episode] = state
	}
	for episode := 1; episode <= 8; episode++ {
		if states[episode] != store.EpisodeStateMaterialized {
			t.Errorf("E%02d state = %q, want materialized", episode, states[episode])
		}
	}
	for episode := 9; episode <= 16; episode++ {
		if states[episode] != store.EpisodeStateMissing {
			t.Errorf("E%02d state = %q, want missing (no site carries it)", episode, states[episode])
		}
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available", got)
	}
}

// ---------------------------------------------------------------------------
// one implementation of the target list + per-episode selection
// ---------------------------------------------------------------------------

// TestBackfillReusesTheSharedEpisodePlanner, made checkable by
// grep: the target-episode list and the per-episode multi-site selection exist
// once (internal/source + autoSourceFinder), and the write step exists
// once (internal/lifecycle's materializeScope / materializeSourced). backfill.go
// must call them instead of re-implementing any of it.
func TestBackfillReusesTheSharedEpisodePlanner(t *testing.T) {
	files := make(map[string]string)
	for _, dir := range []string{".", filepath.Join("..", "..", "internal", "lifecycle")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatalf("read %s: %v", entry.Name(), err)
			}
			files[filepath.Join(dir, entry.Name())] = string(body)
		}
	}

	singleDefinitions := []string{
		"func (f *autoSourceFinder) expectedEpisodes(",
		"func (f *autoSourceFinder) cmsEpisodeSources(",
		"func cmsEpisodeCapacity(",
		"func (e *Engine) materializeScope(",
		"func (e *Engine) materializeSourced(",
		"func (e *Engine) MaterializeMissing(",
		"func (e *Engine) refreshSources(",
	}
	for _, want := range singleDefinitions {
		count := 0
		for _, body := range files {
			count += strings.Count(body, want)
		}
		if count != 1 {
			t.Errorf("%q is defined %d times, want exactly 1 (the backfill command must share it, not copy it)", want, count)
		}
	}

	backfill, err := os.ReadFile("backfill.go")
	if err != nil {
		t.Fatalf("read backfill.go: %v", err)
	}
	source := string(backfill)
	for _, forbidden := range []string{
		"EpisodesOfSeason(",        // TMDB season list: lives behind autoSourceFinder.expectedEpisodes
		"selector.Rank(",           // per-episode site selection
		"EpisodeCountFromRemarks(", // CMS capacity cap
		"materializeScope(",        // the engine's pending/existing scope
		"MaterializeRequest{",      // the one materializer call site
	} {
		if strings.Contains(source, forbidden) {
			t.Errorf("backfill.go contains %q: the shared task-040 path must be called, not re-implemented", forbidden)
		}
	}
	for _, required := range []string{
		"RefreshSourcesManual(ctx", // the source step advanceMatched uses, minus the channel policy
		"MaterializeMissing(ctx",   // the write step advanceSourced shares
		"FindSources(ctx",          // dry-run: the same finder, read-only
	} {
		if !strings.Contains(source, required) {
			t.Errorf("backfill.go does not call %q", required)
		}
	}
}

// ---------------------------------------------------------------------------
// production shape: 29 Available titles with one episode each
// ---------------------------------------------------------------------------

// TestBackfillDryRunOnProductionShape runs the default dry-run (no --dry-run flag,
// no --apply) against the exact production shape named in the docs: 29 Available
// titles, each holding a single S01E01. It logs the human output so the docs can
// quote a real run instead of a sketch.
//
// The data is rebuilt in t.TempDir(); the real registry and the NAS are never
// touched, and --apply is never used here.
func TestBackfillDryRunOnProductionShape(t *testing.T) {
	const titles = 29
	const episodesPerTitle = 16

	env := newFullSeasonEnv(t, episodeNames(episodesPerTitle)...)
	items := make([]fakeCMSSite, 0, titles)
	for i := 1; i <= titles; i++ {
		name := fmt.Sprintf("测试剧%02d", i)
		items = append(items, fakeCMSSite{
			vodID: int64(8000 + i), title: name, year: "2022",
			remarks: "更新至16集 1080P", episodes: episodesPerTitle,
		})
	}
	env.addMultiTitleSite(t, "siteA", items...)
	for i := 1; i <= titles; i++ {
		seedLandedTitle(t, env, int64(500000+i), fmt.Sprintf("测试剧%02d", i), 2022, registry.StateAvailable)
	}
	sourcesPath := env.writeSources(t)

	// Human output first, so the logged table is exactly what an operator sees.
	stdout, stderr, err := env.runBackfill(t, sourcesPath)
	if err != nil {
		t.Fatalf("episode backfill (default dry-run): %v (stderr: %s)", err, stderr)
	}
	t.Logf("production shape (29 Available × 1 episode), default dry-run:\n%s", stdout)

	report := env.runBackfillJSON(t, sourcesPath)
	if !report.DryRun || report.Matched != titles || report.Processed != titles {
		t.Fatalf("report = dry_run %v / matched %d / processed %d, want true / %d / %d",
			report.DryRun, report.Matched, report.Processed, titles, titles)
	}
	if report.Filled != 0 {
		t.Fatalf("dry-run filled = %d, want 0", report.Filled)
	}
	if report.StillMissing != titles*(episodesPerTitle-1) {
		t.Fatalf("dry-run still_missing = %d, want %d", report.StillMissing, titles*(episodesPerTitle-1))
	}
	for _, row := range report.Rows {
		if row.State != string(registry.StateAvailable) {
			t.Fatalf("%s state = %q, want Available", row.Name, row.State)
		}
		if row.Target != episodesPerTitle || row.Have != 1 || row.Missing != episodesPerTitle-1 {
			t.Fatalf("%s target/have/missing = %d/%d/%d, want %d/1/%d",
				row.Name, row.Target, row.Have, row.Missing, episodesPerTitle, episodesPerTitle-1)
		}
		if row.Fillable != episodesPerTitle-1 || row.NoSource != 0 {
			t.Fatalf("%s fillable/no_source = %d/%d, want %d/0",
				row.Name, row.Fillable, row.NoSource, episodesPerTitle-1)
		}
	}
	if files := env.strmFiles(t); len(files) != titles {
		t.Fatalf("strm files after dry-run = %d, want %d (one per title, untouched)", len(files), titles)
	}
	for i := 1; i <= titles; i++ {
		if rows := env.episodeRows(t, int64(500000+i), 1); len(rows) != 0 {
			t.Fatalf("dry-run wrote %d episode rows for title %d, want 0", len(rows), i)
		}
	}

	// Sanity: the dry-run really would have filled the rest.
	sort.Ints(report.Rows[0].MissingEpisodes)
	if len(report.Rows[0].MissingEpisodes) != episodesPerTitle-1 {
		t.Fatalf("first title missing episodes = %v, want 15", report.Rows[0].MissingEpisodes)
	}
	// Log one real --json row, trimmed, so the docs can show the shape without
	// a hand-written sketch.
	first, err := json.MarshalIndent(report.Rows[0], "  ", "  ")
	if err != nil {
		t.Fatalf("marshal first row: %v", err)
	}
	t.Logf("first --json row:\n%s", first)
}

func backfillSQL(t *testing.T, env *fullSeasonEnv, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func TestBackfillMixedHistoryAndWithdrawals(t *testing.T) {
	env := newFullSeasonEnv(t)
	env.tmdb = newPerTitleSeasonTMDB(t, map[int64][]string{20: {"", "2022-12-02", "", "", "2999-01-01", "", "", "2022-12-08"}})
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至8集", episodes: 8})
	seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateWatching)
	sources := env.writeSources(t)
	backfillSQL(t, env, `
 INSERT INTO title(tmdb_id,media_type,name_zh,state) VALUES(10,'tv','历史','Available'),(30,'tv','黑暗荣耀','Finished');
 INSERT INTO episode(tmdb_id,season,episode,state,air_date) VALUES
 (10,1,1,'missing',NULL),(20,1,2,'missing',NULL),(20,1,3,'unverified',NULL),
 (20,1,4,'materialized',NULL),(20,1,5,'discovered','29990101'),(20,1,6,NULL,NULL),
 (20,1,7,'sourced',NULL),(20,1,8,'discovered','29990101'),(20,2,6,'sourced',NULL);
 INSERT INTO artifact(tmdb_id,season,episode,kind) VALUES (20,2,6,'strm'),(20,1,1,'mp4'),(10,1,6,'mp4');
 INSERT INTO withdrawal(tmdb_id,scope,season,episode,created_at,updated_at) VALUES
 (20,'title',NULL,NULL,1,1),(20,'episode',1,4,2,2),(20,'episode',1,7,3,3);
 `)
	if _, _, err := env.runBackfill(t, sources, "--title", "黑暗荣耀"); err == nil {
		t.Fatal("accepted ambiguous name")
	}
	blocked := env.runBackfillJSON(t, sources, "--title", "20", "--apply")
	if blocked.Processed != 0 || blocked.Filled != 0 || env.searchCount("siteA") != 0 {
		t.Fatal(blocked)
	}
	backfillSQL(t, env, "UPDATE withdrawal SET restored_at=4 WHERE scope='title'")
	preview := env.runBackfillJSON(t, sources, "--limit", "1")
	row := rowByID(t, preview, 20)
	if preview.Processed != 1 || preview.Remaining != 0 || rowByID(t, preview, 10).Action != "skipped" || row.Fillable != 2 || row.Have != 1 || row.Missing != 4 {
		t.Fatalf("%+v %+v", preview, row)
	}
	applied := env.runBackfillJSON(t, sources, "--limit", "1", "--apply")
	if got := fmt.Sprint(rowByID(t, applied, 20).FilledEpisodes); got != "[6 8]" {
		t.Fatal(got)
	}
	if second := env.episodeRows(t, 20, 2); len(second) != 1 || *second[0].State != "sourced" {
		t.Fatalf("S2 changed: %+v", second)
	}
	backfillSQL(t, env, "UPDATE withdrawal SET restored_at=5 WHERE episode=4")
	if got := env.runBackfillJSON(t, sources); got.Processed != 0 || rowByID(t, got, 20).StillMissing != 3 {
		t.Fatal(got)
	}
	if got := rowByID(t, env.runBackfillJSON(t, sources, "--retry-missing"), 20); got.Fillable != 3 {
		t.Fatal(got)
	}
	retry := env.runBackfillJSON(t, sources, "--title", "20", "--apply")
	if got := fmt.Sprint(rowByID(t, retry, 20).FilledEpisodes); got != "[2 3 4]" {
		t.Fatal(got)
	}
}

func TestBackfillRefusesOccupiedPathAndReportsVerification(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(4)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至4集", episodes: 4})
	first := seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateAvailable)
	path := filepath.Join(filepath.Dir(first), strmFileName("黑暗荣耀", 1, 2))
	if err := os.WriteFile(path, []byte("owner"), 0644); err != nil {
		t.Fatal(err)
	}
	env.badPlaylists["/cdn/siteA/7788/e3.m3u8"] = struct{}{}
	sources := env.writeSources(t)
	preview := rowByID(t, env.runBackfillJSON(t, sources), 20)
	if preview.Fillable != 2 || len(preview.Refused) != 1 {
		t.Fatal(preview)
	}
	out, stderr, err := env.runBackfill(t, sources, "--apply", "--json")
	var report episodeBackfillReport
	if err == nil || json.Unmarshal([]byte(out), &report) != nil {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	row := rowByID(t, &report, 20)
	if row.Filled != 1 || row.StillMissing != 2 || len(row.Refused) != 1 || len(row.Unverified) != 1 || row.Unverified[0].Episode != 3 || !strings.Contains(row.Refused[0].Reason, "reconcile") {
		t.Fatalf("%+v", row)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "owner" {
		t.Fatalf("%s %v", b, err)
	}
}

func TestBackfillEmptyPlanIgnoresHistoricalCMS(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(3)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至1集", episodes: 1})
	seedSourcedTitle(t, env.dir, 20, "黑暗荣耀", 2022, []int{2, 3}, []int{1}, env.mediaRoot)
	backfillSQL(t, env, `INSERT INTO episode(tmdb_id,season,episode,state) VALUES
 (20,1,2,'discovered'),(20,1,3,'unverified')`)
	sources := env.writeSources(t)
	t.Setenv("RK_SERVE_URL", "")
	if _, _, err := env.runBackfill(t, sources, "--apply", "--serve-url", ""); err == nil || env.searchCount("siteA") != 0 || env.tmdb.seasonCalls != 0 {
		t.Fatalf("preflight: %v", err)
	}
	for _, args := range [][]string{nil, {"--apply"}} {
		row := rowByID(t, env.runBackfillJSON(t, sources, args...), 20)
		if row.Action != backfillActionNoSource || row.NoSource != 1 || row.NoSourceEpisodes[0] != 2 || row.Filled != 0 || row.StillMissing != 2 || len(env.strmFiles(t)) != 1 {
			t.Fatalf("%+v", row)
		}
	}
}

type registerDuringVerification struct{ st *store.Store }

func (v registerDuringVerification) Verify(ctx context.Context, id int64, _ string, _ int64, season, ep int) (time.Duration, error) {
	return 0, v.st.WriteArtifact(ctx, &registry.Artifact{TMDBID: &id, Season: &season, Episode: &ep, Kind: stringPointerForTest("mp4")})
}

func TestBackfillRegistrationDuringVerification(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(2)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateAvailable)
	stack := env.newStack(t, 0)
	stack.materializer.exclusiveCreate = true
	stack.materializer.verifier = registerDuringVerification{stack.store}
	ctx := context.Background()
	items, err := stack.store.Inventory(ctx, "20", false)
	if err != nil {
		t.Fatal(err)
	}
	stack.materializer.rootGuard, err = libraryfile.NewRootGuard(env.mediaRoot)
	if err != nil {
		t.Fatal(err)
	}
	run := backfillRun{stack: stack, apply: true}
	row := rowByID(t, run.run(ctx, items), 20)
	if row.Action != "skipped" || row.Filled != 0 || row.StillMissing != 0 || len(env.strmFiles(t)) != 1 {
		t.Fatalf("%+v", row)
	}
}

func TestBackfillRescheduledEpisodes(t *testing.T) {
	env := newFullSeasonEnv(t)
	env.tmdb = newPerTitleSeasonTMDB(t, map[int64][]string{20: {"", "2022-12-02", "2099-12-03", "", "2022-02-30"}})
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至5集", episodes: 5})
	seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateWatching)
	sources := env.writeSources(t)
	backfillSQL(t, env, `INSERT INTO episode(tmdb_id,season,episode,state,air_date) VALUES
 (20,1,2,'discovered','29990101'),(20,1,3,'sourced','20221203'),
 (20,1,4,'discovered','29990104'),(20,1,5,'discovered','29990105')`)
	before := registrySnapshot(t, env.dir)
	preview := rowByID(t, env.runBackfillJSON(t, sources, "--title", "20"), 20)
	if preview.Fillable != 1 || fmt.Sprint(preview.MissingEpisodes) != "[2]" || !maps.Equal(before, registrySnapshot(t, env.dir)) {
		t.Fatalf("%+v", preview)
	}
	applied := rowByID(t, env.runBackfillJSON(t, sources, "--title", "20", "--apply"), 20)
	if fmt.Sprint(applied.FilledEpisodes) != "[2]" || len(env.strmFiles(t)) != 2 {
		t.Fatalf("%+v", applied)
	}
	out, stderr, err := runRoot(t, "library", "show", "--config", env.dir, "--title", "20", "--json")
	var detail inventoryDetail
	if err != nil || json.Unmarshal([]byte(out), &detail) != nil || len(detail.Episodes) != 5 {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	for i, want := range []string{"20221202", "20991203", "29990104", "29990105"} {
		e := detail.Episodes[i+1]
		if e.AirDate == nil || *e.AirDate != want || (i == 0 && e.Availability != "registered") || (i > 0 && e.Availability != "unaired") {
			t.Fatalf("%s", out)
		}
	}
	if next := env.runBackfillJSON(t, sources); next.Processed != 0 {
		t.Fatal(next)
	}
}

func TestBackfillInterruptedRegistration(t *testing.T) {
	for code, trigger := range map[string]string{
		"registration":  "BEFORE INSERT ON artifact WHEN NEW.episode=3",
		"episode_state": "BEFORE UPDATE OF state ON episode WHEN NEW.episode=3 AND NEW.state='materialized'",
	} {
		t.Run(code, func(t *testing.T) {
			env := newFullSeasonEnv(t, episodeNames(4)...)
			env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至4集", episodes: 4})
			first := seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateAvailable)
			sources := env.writeSources(t)
			backfillSQL(t, env, "INSERT INTO episode(tmdb_id,season,episode,state) VALUES(20,1,1,'materialized'),(20,1,2,'discovered'); CREATE TRIGGER fail_third "+trigger+" BEGIN SELECT RAISE(ABORT,'private-test-token'); END")
			apply := func() episodeBackfillTitle {
				out, stderr, err := env.runBackfill(t, sources, "--title", "20", "--apply", "--json")
				var report episodeBackfillReport
				if err == nil || json.Unmarshal([]byte(out), &report) != nil || strings.Contains(out+stderr, "private-test-token") {
					t.Fatalf("%v %s %s", err, out, stderr)
				}
				return rowByID(t, &report, 20)
			}
			row := apply()
			if fmt.Sprint(row.FilledEpisodes) != "[2]" || row.FailedEpisode != 3 || fmt.Sprint(row.Unregistered) != "[3]" || fmt.Sprint(row.NotAttempted) != "[4]" || row.Episodes[2].Code != code || row.StillMissing != 2 {
				t.Fatalf("%+v", row)
			}
			if env.episodeState(t, 20, 2) != "materialized" || env.episodeState(t, 20, 3) == "materialized" || len(env.strmFiles(t)) != 3 {
				t.Fatal(row)
			}
			if out, stderr, err := runRoot(t, "library", "check", "--config", env.dir, "--json"); err != nil {
				t.Fatalf("%v %s %s", err, out, stderr)
			}
			path := filepath.Join(filepath.Dir(first), strmFileName("黑暗荣耀", 1, 3))
			before := mtimeOf(t, path)
			backfillSQL(t, env, "DROP TRIGGER fail_third")
			retry := apply()
			if fmt.Sprint(retry.FilledEpisodes) != "[4]" || len(retry.Refused) != 1 || retry.Refused[0].Episode != 3 || !before.Equal(mtimeOf(t, path)) {
				t.Fatalf("%+v", retry)
			}
		})
	}
}

func TestBackfillPreviewCategories(t *testing.T) {
	env := newFullSeasonEnv(t)
	dates := make([]string, 40)
	dates[34], dates[35] = "2999-01-01", "2999-01-02"
	env.tmdb = newPerTitleSeasonTMDB(t, map[int64][]string{20: dates})
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至34集", episodes: 34})
	seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateAvailable)
	sources := env.writeSources(t)
	backfillSQL(t, env, `WITH RECURSIVE nums(n) AS (VALUES(2) UNION ALL SELECT n+1 FROM nums WHERE n<32)
	INSERT INTO artifact(tmdb_id,season,episode,kind) SELECT 20,1,n,'strm' FROM nums`)
	before := registrySnapshot(t, env.dir)
	files := registrySnapshot(t, env.mediaRoot)
	out, stderr, err := env.runBackfill(t, sources, "--title", "20")
	if err != nil || strings.Contains(out, "written=") || !maps.Equal(before, registrySnapshot(t, env.dir)) || !maps.Equal(files, registrySnapshot(t, env.mediaRoot)) {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	for _, want := range []string{"planned=2", "plan=33-34", "unaired=35-36", "no-source=37-40"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
}

func TestBackfillPrivateDirectory(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(3)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至3集", episodes: 3})
	first := seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateAvailable)
	dir := filepath.Dir(first)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sources := env.writeSources(t)
	for _, format := range []string{"--json", "--json=false"} {
		out, stderr, err := env.runBackfill(t, sources, "--title", "20", "--apply", format)
		if err == nil || !strings.Contains(out, "directory mode 0700") || !strings.Contains(out, dir) || !strings.Contains(out, "search permission") || !strings.Contains(out+stderr, "rk library check-write") || !strings.Contains(out+stderr, "--subdir") || strings.Contains(out+stderr, "reconcile") || strings.Contains(out+stderr, "umask") {
			t.Fatalf("%v %s %s", err, out, stderr)
		}
		if format == "--json" {
			var report episodeBackfillReport
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatal(err)
			}
			row := rowByID(t, &report, 20)
			if row.FailedEpisode != 0 || row.Episodes[1].Code != "permission" || row.Episodes[1].Status != "blocked" || row.Episodes[2].Status != "blocked" || row.Fillable != 0 || len(row.PlannedEpisodes) != 0 || len(row.NotAttempted) != 0 || row.Filled != 0 || row.StillMissing != 2 {
				t.Fatalf("%+v", row)
			}
		}
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 || len(env.strmFiles(t)) != 1 || len(artifactRows(t, env.dir)) != 1 {
		t.Fatalf("private directory changed: %v %v", info, err)
	}
	if out, stderr, err := runRoot(t, "library", "check-write", "--config", env.dir, "--json"); err != nil || !strings.Contains(out, filepath.Join(env.mediaRoot, "tv")) {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if got := env.runBackfillJSON(t, sources, "--title", "20", "--apply"); got.Filled != 2 || got.StillMissing != 0 {
		t.Fatal(got)
	}
}

func TestBackfillWrappedPermission(t *testing.T) {
	p := backfillPlan{results: map[int]backfillEpisode{}}
	err := fmt.Errorf("https://user:private-test-token@site.invalid/path?token=private-test-token: %w", os.ErrPermission)
	p.fail(1, err, false)
	failure := describeStrmFailure(err, false)
	if !errors.Is(failure, os.ErrPermission) || strings.Contains(failure.Error(), "site.invalid") {
		t.Fatal(failure)
	}
	if e := p.results[1]; e.Code != "permission" || !strings.Contains(e.Next, "rk library check-write") || strings.Contains(e.Reason+e.Next, "private-test-token") {
		t.Fatal(e)
	}
}

func TestBackfillReconcileInterruptedWrite(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(3)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至3集", episodes: 3})
	first := seedLandedTitle(t, env, 20, "黑暗荣耀", 2022, registry.StateAvailable)
	sources := env.writeSources(t)
	backfillSQL(t, env, `
INSERT INTO episode(tmdb_id,season,episode,state) VALUES(20,1,1,'materialized'),(20,1,2,'discovered');
INSERT INTO title(tmdb_id,media_type,name_zh,year,state) VALUES(30,'tv','邻居',2022,'Available');
INSERT INTO episode(tmdb_id,season,episode,state) VALUES(30,1,1,'sourced');
CREATE TRIGGER fail_third BEFORE UPDATE OF state ON episode WHEN NEW.episode=3 AND NEW.state='materialized'
BEGIN SELECT RAISE(ABORT,'private-test-token'); END`)
	other := filepath.Join(env.mediaRoot, "tv", mediaDirName("邻居", "2022"))
	if err := os.MkdirAll(other, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, strmFileName("邻居", 1, 1)), []byte(stableStrm(30, 1, 1)), 0644); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := env.runBackfill(t, sources, "--title", "20", "--apply", "--json")
	var report episodeBackfillReport
	if err == nil || json.Unmarshal([]byte(out), &report) != nil || report.Filled != 1 || fmt.Sprint(rowByID(t, &report, 20).Unregistered) != "[3]" {
		t.Fatal(err, out, stderr)
	}
	path := filepath.Join(filepath.Dir(first), strmFileName("黑暗荣耀", 1, 3))
	files := registrySnapshot(t, env.mediaRoot)
	reconcile := func(apply bool) lifecycle.LibraryRepairReport {
		t.Helper()
		out, stderr, err := runRoot(t, "library", "reconcile", "--config", env.dir, "--title", "20", fmt.Sprintf("--apply=%t", apply), "--json")
		var r lifecycle.LibraryRepairReport
		if err != nil || json.Unmarshal([]byte(out), &r) != nil || r.TMDBID != 20 || r.DryRun == apply {
			t.Fatal(err, out, stderr)
		}
		return r
	}
	out, stderr, err = runRoot(t, "library", "reconcile", "--config", env.dir, "--title", "20", "--apply", "--json")
	if err == nil || !strings.Contains(out, "rolled back") || strings.Contains(out+stderr, "private-test-token") || len(artifactRows(t, env.dir)) != 2 {
		t.Fatal(err, out, stderr)
	}
	backfillSQL(t, env, "DROP TRIGGER fail_third")
	if r := reconcile(false); len(r.Actions) != 1 || r.Actions[0].Action != lifecycle.LibraryActionRegisterFile || r.Actions[0].Path != path || len(artifactRows(t, env.dir)) != 2 || env.episodeState(t, 20, 3) != "sourced" {
		t.Fatalf("%+v", r)
	}
	if r := reconcile(true); r.Registered != 1 || r.Failed != 0 {
		t.Fatalf("%+v", r)
	}
	if out, stderr, err := runRoot(t, "library", "check", "--config", env.dir, "--json"); err != nil {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	rows := artifactRows(t, env.dir)
	if len(rows) != 3 || rows[2].Path == nil || *rows[2].Path != path || rows[2].VerifiedAt != nil || rows[2].Scanned != nil || env.episodeState(t, 20, 3) != "materialized" || env.episodeState(t, 30, 1) != "sourced" {
		t.Fatalf("%+v", rows)
	}
	if r := reconcile(true); r.Registered != 0 || len(r.Actions) != 0 || !reflect.DeepEqual(rows, artifactRows(t, env.dir)) || !maps.Equal(files, registrySnapshot(t, env.mediaRoot)) {
		t.Fatalf("%+v", r)
	}
}

func TestBackfillCompactPreview(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(40)...)
	env.addSite(t, fakeCMSSite{key: "siteA", title: "古乐", vodID: 7788, remarks: "更新至34集", episodes: 34})
	first := seedLandedTitle(t, env, 20, "古乐", 2022, registry.StateAvailable)
	backfillSQL(t, env, `WITH RECURSIVE nums(n) AS (VALUES(2) UNION ALL SELECT n+1 FROM nums WHERE n<32)
    INSERT INTO artifact(tmdb_id,season,episode,kind) SELECT 20,1,n,'strm' FROM nums`)
	if err := os.WriteFile(filepath.Join(env.dir, "selection.pan.yaml"), []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	sources := env.writeSources(t)
	for _, flag := range []string{"--verbose=false", "-v", "--verbose"} {
		out, stderr, err := env.runBackfill(t, sources, "--title", "20", flag)
		if err != nil || !strings.Contains(out, "registered=32/40  plan=33-34  no-source=35-40") || strings.Contains(out, "S01E01 skipped") != (flag != "--verbose=false") || strings.Contains(stderr, "pan") {
			t.Fatal(err, out, stderr)
		}
	}
	if err := os.Chmod(filepath.Dir(first), 0700); err != nil {
		t.Fatal(err)
	}
	before := registrySnapshot(t, env.dir)
	report := env.runBackfillJSON(t, sources, "--title", "20")
	if report.Planned != 0 || report.Failed != 1 || report.Rows[0].Episodes[32].Status != "blocked" || !maps.Equal(before, registrySnapshot(t, env.dir)) {
		t.Fatal(report)
	}
}
