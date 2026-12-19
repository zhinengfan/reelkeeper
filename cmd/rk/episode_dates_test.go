package main

// cmd-side regressions for the variety-show date coordinate:
//   - one `rk auto` round writes TMDB air_date into the episode table (old
//     databases get filled by this step);
//   - the backfill budget is independent of the materialization cap: dates
//     cover the whole season, not just the first N materialized episodes;
//   - `rk episode dates` is dry-run by default, writes only with --apply, and
//     reruns do not change values already written;
//   - a missing TMDB key or TMDB error fails explicitly, never silently
//     treated as "no date".
// Everything uses t.TempDir() + httptest; sanitized samples, no real sites or NAS.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// TestAutoRoundPersistsAirDates: one real round writes the broadcast dates into
// the episode table, which is what makes date-named 综艺 lines locatable at play
// time. Without this step the registry would stay at "no air_date" forever.
func TestAutoRoundPersistsAirDates(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(3)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, title: "脱敏综艺甲", remarks: "更新至3集", episodes: 3})
	seedMatchedTitle(t, env.dir, tmdbID, "脱敏综艺甲", 2022)

	report := env.runRound(t, env.newStack(t, 0))
	if report.Failed != 0 {
		t.Fatalf("failed = %d: %v", report.Failed, report.ErrorMessages)
	}
	rows := env.episodeRows(t, tmdbID, 1)
	if len(rows) != 3 {
		t.Fatalf("episode rows = %d, want 3", len(rows))
	}
	for _, row := range rows {
		if row.RuntimeMinutes == nil || *row.RuntimeMinutes != 47 {
			t.Errorf("episode %d runtime = %v, want 47", row.Episode, row.RuntimeMinutes)
		}
		want := fmt.Sprintf("202212%02d", row.Episode)
		if row.AirDate == nil || *row.AirDate != want {
			t.Errorf("episode %d air_date = %v, want %q (from TMDB, stored as YYYYMMDD)", row.Episode, row.AirDate, want)
		}
	}
}

// TestAirDateRefreshBudgetIsIndependentOfTheMaterializeCap is the "物化预算独立"
// half: with limits.max_episodes_per_title = 2, only two episodes are sourced and
// written, but the whole season still gets its date — because the date refresh
// has its own budget (airDateRefreshLimit), not the materialize cap.
func TestAirDateRefreshBudgetIsIndependentOfTheMaterializeCap(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(6)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, title: "脱敏综艺甲", remarks: "更新至6集", episodes: 6})
	env.setRules(t, `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
limits:
  max_episodes_per_title: 2
`)
	seedMatchedTitle(t, env.dir, tmdbID, "脱敏综艺甲", 2022)

	stack := env.newStack(t, 0)
	for ep := 3; ep <= 6; ep++ {
		if err := stack.store.UpsertEpisode(context.Background(), &registry.Episode{TMDBID: tmdbID, Season: 1, Episode: ep}); err != nil {
			t.Fatal(err)
		}
	}
	report := env.runRound(t, stack)
	if report.Failed != 0 {
		t.Fatalf("failed = %d: %v", report.Failed, report.ErrorMessages)
	}
	// The cap is honoured for materialization...
	if files := env.strmFiles(t); len(files) != 2 {
		t.Fatalf("strm files = %d, want 2 (limits.max_episodes_per_title)", len(files))
	}
	// ... but every registered episode still has its date.
	rows := env.episodeRows(t, tmdbID, 1)
	withDate := 0
	for _, row := range rows {
		if row.AirDate != nil && *row.AirDate != "" {
			withDate++
		}
	}
	if len(rows) != 6 || withDate != 6 {
		t.Fatalf("episode rows = %d with %d dates, want 6/6: the date refresh must not share the materialize cap", len(rows), withDate)
	}
}

// TestRefreshEpisodeAirDatesFillsOldRows pins the refresh function itself: it
// fills existing rows (a library written before the column), creates rows for
// episodes the registry never registered, respects its own limit, and reports
// TMDB episodes that carry no date.
func TestRefreshEpisodeAirDatesFillsOldRows(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Two rows from before dates existed: no air_date, one already materialized.
	materialized := registry.State(store.EpisodeStateMaterialized)
	for episode := 1; episode <= 2; episode++ {
		if err := st.UpsertEpisode(ctx, &registry.Episode{
			TMDBID: 5092, Season: 1, Episode: episode, State: &materialized,
		}); err != nil {
			t.Fatalf("seed episode %d: %v", episode, err)
		}
	}

	episodes := []tmdb.Episode{
		{Number: 1, AirDate: "2015-10-03"},
		{Number: 2, AirDate: "2015-10-10"},
		{Number: 3, AirDate: "2015-10-17"}, // not registered yet
		{Number: 4, AirDate: ""},           // TMDB has no date (unaired / unknown)
	}

	// Dry run: reports, writes nothing.
	dry := refreshEpisodeAirDates(ctx, st, 5092, 1, episodes, airDateRefreshOptions{Limit: 10, Apply: false})
	if !dry.DryRun || dry.Filled != 3 || dry.WithoutDate != 1 {
		t.Fatalf("dry run = %+v, want dry_run with filled 3 and 1 episode without a date", dry)
	}
	if got, _ := st.EpisodeAirDate(ctx, 5092, 1, 1); got != "" {
		t.Fatalf("dry run wrote air_date %q, want nothing written", got)
	}

	// Apply with a limit of 2: two rows filled, one deferred.
	applied := refreshEpisodeAirDates(ctx, st, 5092, 1, episodes, airDateRefreshOptions{Limit: 2, Apply: true})
	if applied.Filled != 2 || applied.Deferred != 1 {
		t.Fatalf("apply(limit=2) = %+v, want filled 2 and deferred 1", applied)
	}
	if got, _ := st.EpisodeAirDate(ctx, 5092, 1, 1); got != "20151003" {
		t.Errorf("episode 1 air_date = %q, want 20151003", got)
	}
	if row, _ := st.EpisodeAirDate(ctx, 5092, 1, 3); row != "" {
		t.Errorf("deferred episode 3 air_date = %q, want still empty", row)
	}

	// A second pass finishes the deferred work and registers episode 3; the
	// materialized state of the old rows is untouched.
	rest := refreshEpisodeAirDates(ctx, st, 5092, 1, episodes, airDateRefreshOptions{Limit: 10, Apply: true})
	if rest.Filled != 1 || rest.Deferred != 0 || rest.Unchanged != 2 {
		t.Fatalf("second apply = %+v, want filled 1 (the deferred episode 3), unchanged 2, no deferral", rest)
	}
	rows, err := st.ListEpisodes(ctx, 5092, 1, 0)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("episode rows = %d, want 3 (episode 4 has no date and is not invented)", len(rows))
	}
	if rows[0].State == nil || string(*rows[0].State) != store.EpisodeStateMaterialized {
		t.Errorf("episode 1 state = %v, want the pre-existing materialized state", rows[0].State)
	}
}

// TestEpisodeDatesCommandDryRunThenApply drives the CLI: default dry-run must
// leave the registry alone, --apply fills the dates, and a re-run is idempotent.
func TestEpisodeDatesCommandDryRunThenApply(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "episode-dates-test-key")
	dir := writeCLIConfigDir(t)
	stub := newFakeSeasonTMDB(t, "第1期", "第2期")
	seedAirDateTitle(t, dir, 5092, "脱敏综艺乙")

	// Dry run: reports 2 rows, writes none.
	stdout, stderr, err := runRoot(t, "--config", dir, "episode", "dates",
		"--title", "5092", "--tmdb-base", stub.server.URL, "--json")
	if err != nil {
		t.Fatalf("episode dates (dry-run) = %v (stderr: %s)", err, stderr)
	}
	if !strings.Contains(stdout, `"dry_run": true`) || !strings.Contains(stdout, `"filled": 2`) {
		t.Fatalf("dry-run output = %s, want dry_run with filled 2", stdout)
	}
	if got := airDateInRegistry(t, dir, 5092, 1); got != "" {
		t.Fatalf("dry-run wrote air_date %q", got)
	}

	// Apply: both dates land.
	if _, stderr, err = runRoot(t, "--config", dir, "episode", "dates",
		"--title", "脱敏综艺乙", "--tmdb-base", stub.server.URL, "--apply"); err != nil {
		t.Fatalf("episode dates --apply = %v (stderr: %s)", err, stderr)
	}
	if got := airDateInRegistry(t, dir, 5092, 1); got != "20221201" {
		t.Fatalf("episode 1 air_date = %q, want 20221201", got)
	}
	if got := airDateInRegistry(t, dir, 5092, 2); got != "20221202" {
		t.Fatalf("episode 2 air_date = %q, want 20221202", got)
	}

	// Re-run is a no-op for values (no drift, no error).
	before := airDateInRegistry(t, dir, 5092, 1)
	if _, stderr, err = runRoot(t, "--config", dir, "episode", "dates",
		"--title", "5092", "--tmdb-base", stub.server.URL, "--apply"); err != nil {
		t.Fatalf("second --apply = %v (stderr: %s)", err, stderr)
	}
	if after := airDateInRegistry(t, dir, 5092, 1); after != before {
		t.Fatalf("second --apply changed air_date %q → %q", before, after)
	}
}

// TestEpisodeDatesDryRunIsReadOnly pins boundary 2: a dry run is a preview. It
// must not create a registry, must not migrate an old one, and must say which of
// the two it is instead of silently doing either.
func TestEpisodeDatesDryRunIsReadOnly(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "episode-dates-test-key")
	dir := writeCLIConfigDir(t)
	dbPath := filepath.Join(dir, "registry.db")
	stub := newFakeSeasonTMDB(t, "第1期")

	// (a) No registry at all: a preview never conjures one.
	_, _, err := runRoot(t, "--config", dir, "episode", "dates", "--json")
	if err == nil {
		t.Fatal("dry-run on a missing registry succeeded, want a refusal")
	}
	if !strings.Contains(err.Error(), "read-only") || !strings.Contains(err.Error(), "cannot create") {
		t.Errorf("error = %v, want it to say the preview does not create the registry", err)
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run created %s (stat error: %v)", dbPath, statErr)
	}

	// (b) An old registry (no episode.air_date): report that an explicit migration
	// is needed and leave the file byte-identical.
	seedAirDateTitle(t, dir, 5094, "脱敏综艺丁")
	dropColumn(t, dbPath, "episode", "air_date")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version=0"); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	raw.Close()
	before := readFileBytes(t, dbPath)

	_, _, err = runRoot(t, "--config", dir, "episode", "dates", "--json", "--tmdb-base", stub.server.URL)
	if err == nil {
		t.Fatal("dry-run on an old registry succeeded, want ErrSchemaIncompatible")
	}
	if !strings.Contains(err.Error(), "air_date") {
		t.Errorf("error = %v, want it to require an explicit migration", err)
	}
	if after := readFileBytes(t, dbPath); string(before) != string(after) {
		t.Fatalf("the read-only preview changed the registry (%d → %d bytes)", len(before), len(after))
	}
	if hasColumnInFile(t, dbPath, "episode", "air_date") {
		t.Fatal("the preview migrated episode.air_date into the file")
	}

	if _, _, err := runRoot(t, "--config", dir, "episode", "dates",
		"--title", "5094", "--tmdb-base", stub.server.URL, "--apply"); !errors.Is(err, store.ErrSchemaIncompatible) {
		t.Fatalf("apply with an incompatible registry: %v", err)
	}
	if hasColumnInFile(t, dbPath, "episode", "air_date") {
		t.Fatal("apply added a column to an incompatible registry")
	}
}

// TestAirDateWindowIDs pins the rotation that replaces the old
// `ORDER BY tmdb_id LIMIT n` query: a keyset cursor, wrap-around, and a seeded
// start when no cursor is given (the lifecycle engine's selectAdvanceWindow
// shape). Without it, a title whose TMDB has no dates would sit at the head of
// every call forever.
func TestAirDateWindowIDs(t *testing.T) {
	ids := []int64{100, 200, 300, 400, 500}
	cases := []struct {
		name    string
		after   int64
		seed    int
		quota   int
		want    []int64
		next    int64
		wrapped bool
	}{
		{"head", 0, 0, 2, []int64{100, 200}, 200, false},
		{"keyset resume", 200, 0, 2, []int64{300, 400}, 400, false},
		{"keyset wrap", 400, 0, 2, []int64{500, 100}, 100, true},
		{"cursor past the end wraps", 999, 0, 2, []int64{100, 200}, 200, true},
		{"seeded rotation", 0, 2, 2, []int64{500, 100}, 100, true},
		{"seeded rotation in the middle", 0, 1, 2, []int64{300, 400}, 400, false},
		{"everything", 0, 0, 0, []int64{100, 200, 300, 400, 500}, 500, false},
		{"quota larger than the list", 0, 0, 10, []int64{100, 200, 300, 400, 500}, 500, false},
	}
	for _, tc := range cases {
		got, next, wrapped := airDateWindowIDs(ids, tc.after, tc.seed, tc.quota)
		if len(got) != len(tc.want) || next != tc.next || wrapped != tc.wrapped {
			t.Errorf("%s: window = %v next=%d wrapped=%t, want %v next=%d wrapped=%t",
				tc.name, got, next, wrapped, tc.want, tc.next, tc.wrapped)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s: window = %v, want %v", tc.name, got, tc.want)
				break
			}
		}
	}
	if page, next, wrapped := airDateWindowIDs(nil, 0, 0, 2); page != nil || next != 0 || wrapped {
		t.Errorf("empty list = (%v, %d, %t), want (nil, 0, false)", page, next, wrapped)
	}
}

// TestEpisodeDatesRotatesPastUndatedTitles covers the undated boundary: one
// title whose TMDB never returns a date must not block the others. The window
// moves on with the cursor, so the later titles get refreshed while the undated
// one stays visible in the missing count.
func TestEpisodeDatesRotatesPastUndatedTitles(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "episode-dates-test-key")
	dir := writeCLIConfigDir(t)
	stub := newPerTitleSeasonTMDB(t, map[int64][]string{
		6001: nil,                          // TMDB never dates this one
		6002: {"2024-12-29", "2025-01-05"}, // cross-year, no gap
		6003: {"2025-01-12", "2025-01-19"},
	})
	seedAirDateTitle(t, dir, 6001, "脱敏综艺戊")
	seedAirDateTitle(t, dir, 6002, "脱敏综艺己")
	seedAirDateTitle(t, dir, 6003, "脱敏综艺庚")

	first, _, err := runRoot(t, "--config", dir, "episode", "dates",
		"--limit", "2", "--tmdb-base", stub.server.URL, "--json", "--apply")
	if err != nil {
		t.Fatalf("first run = %v", err)
	}
	if !strings.Contains(first, `"next_after": 6002`) {
		t.Fatalf("first run window/cursor = %s, want it to stop at 6002", first)
	}
	// 6001 has no dates, 6002 got both.
	if got := airDateInRegistry(t, dir, 6002, 2); got != "20250105" {
		t.Fatalf("6002 episode 2 air_date = %q, want 20250105", got)
	}
	if got := airDateInRegistry(t, dir, 6001, 1); got != "" {
		t.Fatalf("6001 got a date out of nowhere: %q", got)
	}
	if got := airDateInRegistry(t, dir, 6003, 1); got != "" {
		t.Fatalf("6003 was refreshed before its window: %q", got)
	}

	// Continuing with the reported cursor reaches 6003 even though 6001 is still
	// undated forever.
	second, _, err := runRoot(t, "--config", dir, "episode", "dates",
		"--limit", "2", "--after", "6002", "--tmdb-base", stub.server.URL, "--json", "--apply")
	if err != nil {
		t.Fatalf("second run = %v", err)
	}
	if got := airDateInRegistry(t, dir, 6003, 1); got != "20250112" {
		t.Fatalf("6003 episode 1 air_date = %q, want 20250112 (the cursor must move past an undated title)", got)
	}
	if !strings.Contains(second, `"wrapped": true`) {
		t.Errorf("second run = %s, want the wrap flag (6002 → 6003 → 6001)", second)
	}
	// 6001 is still in the missing set: it is retried, not dropped.
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ids, err := st.ListTitlesMissingAirDate(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListTitlesMissingAirDate: %v", err)
	}
	if len(ids) != 1 || ids[0] != 6001 {
		t.Fatalf("missing titles = %v, want [6001] (undated titles stay visible, not silently dropped)", ids)
	}
}

// newPerTitleSeasonTMDB is a TMDB stub whose season dates differ per show: an
// empty list means "TMDB has the show but no dates", which is the shape that used
// to block every later title.
func newPerTitleSeasonTMDB(t *testing.T, datesByID map[int64][]string) *fakeSeasonTMDB {
	t.Helper()
	fake := &fakeSeasonTMDB{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.requestPaths = append(fake.requestPaths, r.URL.Path)
		fake.mu.Unlock()
		var id int64
		fmt.Sscanf(r.URL.Path, "/tv/%d/season/1", &id)
		if id == 0 {
			http.NotFound(w, r)
			return
		}
		dates := datesByID[id]
		episodes := make([]map[string]any, 0, len(dates))
		for i, date := range dates {
			episodes = append(episodes, map[string]any{
				"episode_number": i + 1,
				"name":           fmt.Sprintf("第%d期", i+1),
				"air_date":       date,
				"season_number":  1,
			})
		}
		writeSeasonJSON(w, map[string]any{"season_number": 1, "name": "第1季", "episodes": episodes})
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// dropColumn removes one column from the registry file (SQLite 3.35+).
func dropColumn(t *testing.T, path, table, column string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec("ALTER TABLE " + table + " DROP COLUMN " + column); err != nil {
		t.Fatalf("drop %s.%s: %v", table, column, err)
	}
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

// hasColumnInFile reports whether table.column exists in the file at path.
func hasColumnInFile(t *testing.T, path, table, column string) bool {
	t.Helper()
	raw, err := sql.Open("sqlite", path+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw ro: %v", err)
	}
	defer raw.Close()
	rows, err := raw.Query(`PRAGMA table_info("` + table + `")`)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name       string
			ctype      string
			notNull    int
			defaultV   any
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &defaultV, &primaryKey); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		if name == column {
			return true
		}
	}
	return false
}

// TestEpisodeDatesCommandRejectsMovie: a movie has no episode coordinate, so the
// command says so instead of asking TMDB for a season that cannot exist.
func TestEpisodeDatesCommandRejectsMovie(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "episode-dates-test-key")
	dir := writeCLIConfigDir(t)
	stub := newFakeSeasonTMDB(t)
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	name := "脱敏电影"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: 8080, MediaType: "movie", NameZH: &name, State: registry.StateAvailable,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	_ = st.Close()

	_, _, err = runRoot(t, "--config", dir, "episode", "dates", "--title", "8080", "--tmdb-base", stub.server.URL)
	if err == nil || !strings.Contains(err.Error(), "not a series") {
		t.Fatalf("episode dates(movie) = %v, want a clear refusal", err)
	}
	if season, show := stub.calls(); season+show != 0 {
		t.Errorf("TMDB calls for a movie = season %d show %d, want 0/0", season, show)
	}
}

// TestEpisodeDatesCommandWithoutTMDBKeyFails: a missing key must be loud. The
// alternative — reporting "0 dates to fill" — would look like a finished library.
func TestEpisodeDatesCommandWithoutTMDBKeyFails(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "")
	dir := writeCLIConfigDir(t)
	seedAirDateTitle(t, dir, 5093, "脱敏综艺丙")

	_, _, err := runRoot(t, "--config", dir, "episode", "dates", "--title", "5093", "--apply")
	if err == nil {
		t.Fatal("episode dates without TMDB_API_KEY succeeded, want a failure")
	}
	if !strings.Contains(err.Error(), "TMDB_API_KEY") {
		t.Fatalf("error = %v, want it to name the missing TMDB_API_KEY", err)
	}
	if got := airDateInRegistry(t, dir, 5093, 1); got != "" {
		t.Fatalf("air_date written without a TMDB key: %q", got)
	}
}

// seedAirDateTitle registers one tv title with one undated episode row.
func seedAirDateTitle(t *testing.T, dir string, tmdbID int64, name string) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	year := 2015
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, Year: &year, State: registry.StateAvailable,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	state := registry.State(store.EpisodeStateDiscovered)
	for _, episode := range []int{1, 2} {
		if err := st.UpsertEpisode(ctx, &registry.Episode{
			TMDBID: tmdbID, Season: 1, Episode: episode, State: &state,
		}); err != nil {
			t.Fatalf("UpsertEpisode: %v", err)
		}
	}
}

// airDateInRegistry reads one persisted date straight from the registry file.
func airDateInRegistry(t *testing.T, dir string, tmdbID int64, episode int) string {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	date, err := st.EpisodeAirDate(context.Background(), tmdbID, 1, episode)
	if err != nil {
		t.Fatalf("EpisodeAirDate: %v", err)
	}
	return date
}

// setRules rewrites rules.yaml with the given body, keeping the data dir usable.
func (env *fullSeasonEnv) setRules(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(env.dir, "rules.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write rules.yaml: %v", err)
	}
}

var _ = config.DefaultMaxEpisodesPerTitle
var _ = tmdb.New

func TestAutoEpisodeDatesContinueAfterTheRefreshBudget(t *testing.T) {
	st := newCheckEnv(t).st
	const total = airDateRefreshLimit + 2
	list := make([]tmdb.Episode, total)
	for i := range list {
		list[i] = tmdb.Episode{Number: i + 1, AirDate: "2022-12-01", RuntimeMinutes: 47}
	}
	finder := autoSourceFinder{episodeList: airDateEpisodes{episodes: list}, episodeRows: st, maxEpisodes: 2}
	title := &registry.Title{TMDBID: 501, MediaType: "tv"}
	for _, wantDates := range []int{airDateRefreshLimit, total} {
		var problems, notes []string
		targets, ok := finder.expectedEpisodes(context.Background(), title, 1, &problems, &notes)
		if !ok || len(targets) != 2 || len(problems) != 0 {
			t.Fatalf("targets=%d verified=%v problems=%v", len(targets), ok, problems)
		}
		rows, err := st.ListEpisodes(context.Background(), title.TMDBID, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		dates := 0
		for _, row := range rows {
			if row.AirDate != nil {
				dates++
			}
		}
		if len(rows) != total || dates != wantDates {
			t.Fatalf("registered=%d dated=%d, want %d and %d", len(rows), dates, total, wantDates)
		}
		if runtime := rows[total-1].RuntimeMinutes; runtime == nil || *runtime != 47 {
			t.Fatalf("tail episode runtime = %v, want 47", runtime)
		}
		list[total-1].RuntimeMinutes = 0 // An incomplete later TMDB response keeps the known duration.

	}
}
