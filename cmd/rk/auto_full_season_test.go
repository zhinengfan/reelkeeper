package main

// Acceptance tests for the full-season path: TMDB episode list → one source row
// per episode across all alive CMS sites → one strm per episode.
//
// Every test is hermetic: the CMS sites and TMDB are httptest servers, the
// registry and the media library live in t.TempDir(). Nothing here touches the
// real TMDB, a real CMS, the NAS or Docker.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// ---------------------------------------------------------------------------
// fake TMDB
// ---------------------------------------------------------------------------

// fakeSeasonTMDB answers /tv/{id}/season/1 with a configurable episode list and
// /tv/{id} with the show-level counts. It counts calls so a test can prove how
// many requests one round really made.
type fakeSeasonTMDB struct {
	server *httptest.Server
	names  []string

	mu           sync.Mutex
	seasonCalls  int
	showCalls    int
	requestPaths []string
}

// newFakeSeasonTMDB builds a stub whose season 1 has len(names) episodes. An
// empty names slice means "TMDB has the show but no episode list", which is the
// unannounced-season shape.
func newFakeSeasonTMDB(t *testing.T, names ...string) *fakeSeasonTMDB {
	t.Helper()
	fake := &fakeSeasonTMDB{names: names}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.requestPaths = append(fake.requestPaths, r.URL.Path)
		path := r.URL.Path
		season := strings.HasSuffix(path, "/season/1")
		if season {
			fake.seasonCalls++
		} else if strings.HasPrefix(path, "/tv/") {
			fake.showCalls++
		}
		count := len(fake.names)
		names := append([]string(nil), fake.names...)
		fake.mu.Unlock()

		switch {
		case season:
			episodes := make([]map[string]any, 0, count)
			for i, name := range names {
				episodes = append(episodes, map[string]any{
					"episode_number": i + 1,
					"runtime":        47,
					"name":           name,
					"air_date":       fmt.Sprintf("2022-12-%02d", i+1),
					"season_number":  1,
				})
			}
			writeSeasonJSON(w, map[string]any{
				"season_number": 1,
				"name":          "第1季",
				"episodes":      episodes,
			})
		case strings.HasPrefix(path, "/tv/"):
			writeSeasonJSON(w, map[string]any{
				"id":                 136283,
				"name":               "黑暗荣耀",
				"number_of_seasons":  1,
				"number_of_episodes": count,
				"seasons": []map[string]any{{
					"season_number": 1, "name": "第1季", "episode_count": count,
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func writeSeasonJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

// calls returns how many season and show requests the stub answered.
// setNames replaces the season's episode list. It is how a test models "the
// upstream show got a new episode after the library was already complete".
func (f *fakeSeasonTMDB) setNames(names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.names = append([]string(nil), names...)
}

func (f *fakeSeasonTMDB) calls() (season, show int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seasonCalls, f.showCalls
}

// ---------------------------------------------------------------------------
// fake CMS sites
// ---------------------------------------------------------------------------

// fakeCMSSite is one site's list answer for one keyword. episodes drives the
// play URLs; a site can advertise a different number in vod_remarks, which is
// exactly the disagreement cmsEpisodeCapacity has to resolve.
type fakeCMSSite struct {
	key   string
	vodID int64
	title string
	year  string
	// class is vod_class; empty means 韩剧 (most tests want a series).
	class   string
	remarks string
	// actor is the vod_actor value; "-" omits the column, which is how a test
	// makes two sites score differently (selection's has_actor signal is worth
	// 10 points). Empty means the usual 宋慧乔.
	actor    string
	episodes int // number of entries in vod_play_url (0 = omit the field)
}

// testM3U8Body is the minimal valid HLS playlist the fake CMS serves for every
// advertised play URL: #EXTM3U first, one segment, endlist. The write-time L1
// check only needs it to parse; first-segment playability is L2 and out of scope.
const testM3U8Body = "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"

// fullSeasonEnv is a complete hermetic round: data dir, media root, fake TMDB and
// any number of fake CMS sites.
type fullSeasonEnv struct {
	dir       string
	mediaRoot string
	tmdb      *fakeSeasonTMDB
	cms       *httptest.Server

	sites    []*fakeCMSSite
	warnings []string
	infos    []string

	mu     sync.Mutex
	bodies map[string]string
	// details maps an API path to its vod_id → single-item JSON. The L1
	// check resolves one episode at play time (ac=detail&ids=N), so the fake has
	// to answer by id instead of always returning the whole search list.
	details map[string]map[string]string
	hits    map[string]int
	// badPlaylists lists playlist request paths that answer 200 with a body that
	// is not HLS, so a test can make the L1 check fail for one episode.
	badPlaylists map[string]struct{}
	// playlistRequests counts how many m3u8 bodies the stub served: with L1 off
	// it must stay 0 (no probe at write time).
	playlistRequests int
	// serveURL overrides the address written into strm. Empty means testServeURL;
	// a loopback value is how a test reproduces the 299 dead production files.
	serveURL string
	// sourcesExtra is appended to sources.yaml verbatim (e.g. a playback: block).
	sourcesExtra string
	// maintainLimit is the round's favorites-first catch-up budget. 0 keeps
	// the pass off, so the older tests see exactly the round they were written
	// against; the tests opt in.
	maintainLimit int
}

func newFullSeasonEnv(t *testing.T, tmdbNames ...string) *fullSeasonEnv {
	t.Helper()
	// The fake TMDB does not check the key, but tmdb.Client refuses to send a
	// request without one; a dummy value keeps the round hermetic and still
	// exercises the real endpoint path.
	t.Setenv("TMDB_API_KEY", "full-season-test-key")
	env := &fullSeasonEnv{
		dir:          t.TempDir(),
		mediaRoot:    filepath.Join(t.TempDir(), "media"),
		tmdb:         newFakeSeasonTMDB(t, tmdbNames...),
		bodies:       make(map[string]string),
		details:      make(map[string]map[string]string),
		hits:         make(map[string]int),
		badPlaylists: make(map[string]struct{}),
	}
	env.cms = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// L1: every play URL the fake CMS advertises is served by this
		// same server as a minimal valid HLS playlist, so the write-time check has
		// a real body to parse. A test that wants L1 to fail advertises a path
		// this branch does not serve (see auto_verify_test.go).
		if isSegmentRequest(r.URL.Path) {
			// The aggregate write-time check samples the first segment, so the fake
			// CDN answers a plausible TS body instead of falling through to the
			// search/document branch.
			writeFakeTSSegment(w)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			env.mu.Lock()
			_, broken := env.badPlaylists[r.URL.Path]
			env.playlistRequests++
			env.mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if broken {
				_, _ = w.Write([]byte("<html><body>this is not a playlist</body></html>"))
				return
			}
			_, _ = w.Write([]byte(testM3U8Body))
			return
		}
		env.mu.Lock()
		// Search also sends ac=detail (AppleCMS convention); only a request that
		// names ids= is the play-time single-item lookup.
		if ids := r.URL.Query().Get("ids"); ids != "" {
			// The play-time resolver asks for one item by id.
			item, ok := env.details[r.URL.Path][ids]
			env.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":1,"list":[` + item + `]}`))
			return
		}
		body, ok := env.bodies[r.URL.Path]
		env.hits[r.URL.Path]++ // searches only: detail lookups are not searches
		env.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(env.cms.Close)

	files := map[string]string{
		"rules.yaml": `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`,
		"corrections.yaml": "corrections: []\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(env.dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return env
}

// addSite registers one fake CMS site carrying vodID. remarks is what the site
// claims; episodes is what its play list really holds.
func (env *fullSeasonEnv) addSite(t *testing.T, site fakeCMSSite) *fakeCMSSite {
	t.Helper()
	if site.title == "" {
		site.title = "黑暗荣耀"
	}
	if site.class == "" {
		site.class = "韩剧"
	}
	if site.year == "" {
		site.year = "2022"
	}
	if site.actor == "" {
		site.actor = "宋慧乔"
	}
	if site.actor == "-" {
		site.actor = ""
	}
	siteCopy := site
	env.sites = append(env.sites, &siteCopy)

	playURL := ""
	if siteCopy.episodes > 0 {
		parts := make([]string, 0, siteCopy.episodes)
		for number := 1; number <= siteCopy.episodes; number++ {
			parts = append(parts, fmt.Sprintf("第%02d集$%s/cdn/%s/%d/e%d.m3u8",
				number, env.cms.URL, siteCopy.key, siteCopy.vodID, number))
		}
		playURL = strings.Join(parts, "#")
	}
	item := fmt.Sprintf(`{"vod_id":%d,"vod_name":%q,"vod_year":%q,"vod_area":"韩国","vod_class":%q,"vod_remarks":%q,"vod_play_from":"主线","vod_play_url":%q}`,
		siteCopy.vodID, siteCopy.title, siteCopy.year, siteCopy.class, siteCopy.remarks, playURL)
	if siteCopy.actor != "" {
		item = strings.TrimSuffix(item, "}") + fmt.Sprintf(`,"vod_actor":%q}`, siteCopy.actor)
	}

	path := "/" + siteCopy.key + "/api.php/provide/vod/"
	env.mu.Lock()
	env.bodies[path] = `{"code":1,"list":[` + item + `]}`
	if env.details[path] == nil {
		env.details[path] = make(map[string]string)
	}
	env.details[path][strconv.FormatInt(siteCopy.vodID, 10)] = item
	env.mu.Unlock()
	return &siteCopy
}

// searchCount returns how many searches one site answered.
func (env *fullSeasonEnv) searchCount(key string) int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return env.hits["/"+key+"/api.php/provide/vod/"]
}

// writeSources writes sources.yaml for the registered sites.
func (env *fullSeasonEnv) writeSources(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("cms:\n")
	for _, site := range env.sites {
		fmt.Fprintf(&b, "  - key: %s\n    name: %s站\n    api: %s/%s/api.php/provide/vod/\n    referer: %s/\n    alive: true\n",
			site.key, site.key, env.cms.URL, site.key, env.cms.URL)
	}
	fmt.Fprintf(&b, "fntv:\n  media_root: %s\n", env.mediaRoot)
	b.WriteString(env.sourcesExtra)
	path := filepath.Join(env.dir, "sources.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return path
}

// newStack builds the real round against the fakes. episodeBatch is the
// per-round episode cap; 0 means "write every pending episode in one call".
func (env *fullSeasonEnv) newStack(t *testing.T, episodeBatch int) *autoStack {
	t.Helper()
	sourcesPath := env.writeSources(t)
	serveURL := env.serveURL
	if serveURL == "" {
		serveURL = testServeURL
	}
	stack, err := newAutoStack(&globalOptions{config: env.dir}, autoBuildOptions{
		sourcesPath:   sourcesPath,
		mediaRoot:     env.mediaRoot,
		serveURL:      serveURL,
		tmdbBase:      env.tmdb.server.URL,
		episodeBatch:  episodeBatch,
		maintainLimit: env.maintainLimit,
		warnf: func(format string, args ...any) {
			env.warnings = append(env.warnings, fmt.Sprintf(format, args...))
		},
		infof: func(format string, args ...any) {
			env.infos = append(env.infos, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	t.Cleanup(func() { closeAutoStack(stack) })
	return stack
}

// runRound runs one auto round with a generous transition budget.
func (env *fullSeasonEnv) runRound(t *testing.T, stack *autoStack) *pipeline.RunReport {
	t.Helper()
	report, err := stack.Run(context.Background(), pipeline.Options{MatchLimit: 20, AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	return report
}

// seedMatched inserts a title the matcher already resolved to tmdbID.
func seedMatchedTitle(t *testing.T, dir string, tmdbID int64, name string, year int) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	now := time.Now().Unix()
	from := "test"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID:         tmdbID,
		MediaType:      "tv",
		NameZH:         &name,
		Year:           &year,
		State:          registry.StateMatched,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

// seedSourced inserts a Sourced title, its episode source rows, and (optionally)
// artifacts + files for the episodes that already landed.
func seedSourcedTitle(t *testing.T, dir string, tmdbID int64, name string, year int, episodes []int, landed []int, mediaRoot string) {
	t.Helper()
	seedMatchedTitle(t, dir, tmdbID, name, year)
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.TransitionTitle(ctx, tmdbID, registry.StateSourced); err != nil {
		t.Fatalf("TransitionTitle(Sourced): %v", err)
	}
	now := time.Now().Unix()
	for _, episode := range episodes {
		season := 1
		locator := fmt.Sprintf("siteA|7788")
		if _, err := st.UpsertSource(ctx, &registry.Source{
			TMDBID: &tmdbID, Season: &season, Episode: &episode,
			Kind: stringPointerForTest("cms"), Locator: &locator,
			Alive: boolPointerForTest(true), CheckedAt: &now,
		}); err != nil {
			t.Fatalf("UpsertSource(S01E%02d): %v", episode, err)
		}
	}
	dirPath := filepath.Join(mediaRoot, "tv", mediaDirName(name, strconv.Itoa(year)))
	if len(landed) > 0 {
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			t.Fatalf("mkdir media: %v", err)
		}
	}
	for _, episode := range landed {
		season := 1
		path := filepath.Join(dirPath, strmFileName(name, season, episode))
		if err := os.WriteFile(path, []byte("http://old/strm\n"), 0o644); err != nil {
			t.Fatalf("write old strm: %v", err)
		}
		if err := st.WriteArtifact(ctx, &registry.Artifact{
			TMDBID: &tmdbID, Season: &season, Episode: &episode,
			Path: &path, Kind: stringPointerForTest("strm"), WrittenAt: &now,
		}); err != nil {
			t.Fatalf("WriteArtifact(S01E%02d): %v", episode, err)
		}
	}
}

func stringPointerForTest(value string) *string { return &value }
func boolPointerForTest(value bool) *bool       { return &value }

// ---------------------------------------------------------------------------
// read helpers
// ---------------------------------------------------------------------------

// strmFiles lists the strm files in the media library, sorted by name.
func (env *fullSeasonEnv) strmFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(env.mediaRoot, "tv", "*", "*.strm"))
	if err != nil {
		t.Fatalf("glob strm: %v", err)
	}
	sort.Strings(files)
	return files
}

// strmContents maps file name → content.
func (env *fullSeasonEnv) strmContents(t *testing.T) map[string]string {
	t.Helper()
	contents := make(map[string]string)
	for _, file := range env.strmFiles(t) {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		contents[filepath.Base(file)] = string(body)
	}
	return contents
}

// sourceRows returns every source row of the title in priority order.
func (env *fullSeasonEnv) sourceRows(t *testing.T, tmdbID int64) []registry.Source {
	t.Helper()
	aux, err := lifecycle.OpenRegistry(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	defer aux.Close()
	rows, err := aux.ListSourcesByTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("ListSourcesByTitle: %v", err)
	}
	return rows
}

// episodeRows returns the season's episode table rows.
func (env *fullSeasonEnv) episodeRows(t *testing.T, tmdbID int64, season int) []registry.Episode {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	rows, err := st.ListEpisodes(context.Background(), tmdbID, season, 0)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	return rows
}

// titleState reads the title's lifecycle state.
func (env *fullSeasonEnv) titleState(t *testing.T, tmdbID int64) registry.State {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	title, err := st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	return title.State
}

// episodeNames builds n TMDB-like episode names.
func episodeNames(n int) []string {
	names := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		names = append(names, fmt.Sprintf("第%d集：测试", i))
	}
	return names
}

// ---------------------------------------------------------------------------
// TMDB 16 + one site carrying all 16 → 16 of everything
// ---------------------------------------------------------------------------

// TestFullSeasonLandsEveryEpisode: a fake TMDB
// with 16 episodes and one CMS site advertising 16 lands 16 episode rows, 16
// per-episode source rows and 16 strm files, each pointing at the right ep.
func TestFullSeasonLandsEveryEpisode(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至16集 1080P", episodes: 16})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	report := env.runRound(t, env.newStack(t, 0))
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0 (errors: %v)", report.Failed, report.ErrorMessages)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available", got)
	}

	// --- 16 episode rows, names as TMDB returned them ---
	episodes := env.episodeRows(t, tmdbID, 1)
	if len(episodes) != 16 {
		t.Fatalf("episode rows = %d, want 16", len(episodes))
	}
	for i, episode := range episodes {
		if episode.Episode != i+1 {
			t.Errorf("episode row %d = S01E%02d, want episode %d", i, episode.Episode, i+1)
		}
		if episode.Name == nil || *episode.Name != episodeNames(16)[i] {
			t.Errorf("episode %d name = %v, want %q", i+1, episode.Name, episodeNames(16)[i])
		}
		if episode.State == nil || string(*episode.State) != store.EpisodeStateMaterialized {
			t.Errorf("episode %d state = %v, want %q", i+1, episode.State, store.EpisodeStateMaterialized)
		}
	}

	// --- 16 source rows, each with its own season/episode (root cause 1) ---
	rows := env.sourceRows(t, tmdbID)
	if len(rows) != 16 {
		t.Fatalf("source rows = %d, want 16 (got %s)", len(rows), describeSources(rows))
	}
	for i, row := range rows {
		if row.Season == nil || *row.Season != 1 {
			t.Fatalf("source row %d season = %v, want 1", i, row.Season)
		}
		if row.Episode == nil || *row.Episode != i+1 {
			t.Fatalf("source row %d episode = %v, want %d", i, row.Episode, i+1)
		}
		if row.Kind == nil || *row.Kind != "cms" {
			t.Fatalf("source row %d kind = %v, want cms", i, row.Kind)
		}
		if row.Locator == nil || *row.Locator != "siteA|7788" {
			t.Fatalf("source row %d locator = %v, want siteA|7788", i, row.Locator)
		}
	}

	// --- 16 strm files, one per episode, each with its own ep=N ---
	files := env.strmFiles(t)
	if len(files) != 16 {
		t.Fatalf("strm files = %d, want 16: %v", len(files), files)
	}
	contents := env.strmContents(t)
	for episode := 1; episode <= 16; episode++ {
		name := fmt.Sprintf("黑暗荣耀 S01E%02d.strm", episode)
		content, ok := contents[name]
		if !ok {
			t.Fatalf("missing %s (files: %v)", name, files)
		}
		// the strm names the work and the episode, never a site/vod.
		want := fmt.Sprintf("/hls?tmdb=%d&type=tv&season=1&ep=%d", tmdbID, episode)
		if !strings.Contains(content, want) {
			t.Errorf("%s content = %q, want %q", name, content, want)
		}
		if strings.Contains(content, ".m3u8") {
			t.Errorf("%s content = %q, must never store an m3u8 URL", name, content)
		}
		if strings.Contains(content, "vod=") {
			t.Errorf("%s content = %q, must not pin one site (task 055: aggregate at play time)", name, content)
		}
	}

	// --- one search per site for the source step, plus one for the stable
	// L1 check of the written address (not one per episode) ---
	if got := env.searchCount("siteA"); got != 2 {
		t.Errorf("siteA searches = %d, want 2 (1 source round + 1 stable L1 check)", got)
	}
	if season, show := env.tmdb.calls(); season != 1 || show != 0 {
		t.Errorf("TMDB calls season=%d show=%d, want 1/0", season, show)
	}
}

// describeSources renders source rows for failure messages.
func describeSources(rows []registry.Source) string {
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		episode := "nil"
		if row.Episode != nil {
			episode = strconv.Itoa(*row.Episode)
		}
		locator := "nil"
		if row.Locator != nil {
			locator = *row.Locator
		}
		parts = append(parts, "ep="+episode+" "+locator)
	}
	return strings.Join(parts, ", ")
}

// ---------------------------------------------------------------------------
// TMDB 16 + site 8 → 8 only (anti-404)
// ---------------------------------------------------------------------------

// TestFullSeasonCapsAtSiteEpisodeCount: the CMS only has 8
// episodes, so writing ep=9 would 404. The round must land exactly 8 — even
// though TMDB says 16 — and leave the other 8 unadvertised.
func TestFullSeasonCapsAtSiteEpisodeCount(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至8集", episodes: 8})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	report := env.runRound(t, env.newStack(t, 0))
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0 (errors: %v)", report.Failed, report.ErrorMessages)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (a short season is not a failure)", got)
	}

	if files := env.strmFiles(t); len(files) != 8 {
		t.Fatalf("strm files = %d, want 8: %v", len(files), files)
	}
	contents := env.strmContents(t)
	for episode := 1; episode <= 8; episode++ {
		if _, ok := contents[fmt.Sprintf("黑暗荣耀 S01E%02d.strm", episode)]; !ok {
			t.Errorf("missing S01E%02d", episode)
		}
	}
	for episode := 9; episode <= 16; episode++ {
		if _, ok := contents[fmt.Sprintf("黑暗荣耀 S01E%02d.strm", episode)]; ok {
			t.Errorf("S01E%02d was written although the site only carries 8 episodes (would 404)", episode)
		}
	}

	rows := env.sourceRows(t, tmdbID)
	if len(rows) != 8 {
		t.Fatalf("source rows = %d, want 8 (%s)", len(rows), describeSources(rows))
	}
	for _, row := range rows {
		if row.Episode == nil || *row.Episode > 8 {
			t.Fatalf("source row = %+v, want episode <= 8", row)
		}
	}

	// The episode table still records the TMDB truth (16 expected), with the
	// eight unserved episodes marked missing: that is how "still 8 to go" stays
	// visible instead of looking like a 8-episode show.
	episodes := env.episodeRows(t, tmdbID, 1)
	if len(episodes) != 16 {
		t.Fatalf("episode rows = %d, want 16 (TMDB is the expected list)", len(episodes))
	}
	missing := 0
	for _, episode := range episodes {
		if episode.State != nil && string(*episode.State) == store.EpisodeStateMissing {
			missing++
		}
	}
	if missing != 8 {
		t.Errorf("episodes marked missing = %d, want 8", missing)
	}
}

// TestFullSeasonTrustsTheShorterPlayList: remarks claim 16, the play URLs hold 8.
// Either witness can be stale, so the smaller wins and only 8 strm files exist.
func TestFullSeasonTrustsTheShorterPlayList(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "全16集", episodes: 8})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	env.runRound(t, env.newStack(t, 0))
	if files := env.strmFiles(t); len(files) != 8 {
		t.Fatalf("strm files = %d, want 8 (play list is the binding witness): %v", len(files), files)
	}
}

// TestFullSeasonUnverifiedCountFallsBackToTMDB: no number anywhere in the
// remarks and no play list → the source step documents the degradation ("trust
// the TMDB count, warn loudly") and stages 16 source rows, never "write 40".
//
// The write half of that expectation: a site that serves no
// play line cannot be verified (L1 resolves nothing), so nothing is written. The
// old assertion (16 files) is exactly the "wrote it because the count said so"
// behaviour that must not come back — 16 strm files pointing at nothing would be
// 16 black screens.
func TestFullSeasonUnverifiedCountFallsBackToTMDB(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "已完结", episodes: 0})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	report := env.runRound(t, env.newStack(t, 0))
	if files := env.strmFiles(t); len(files) != 0 {
		t.Fatalf("strm files = %d, want 0 (an episode that cannot be verified must not be written): %v",
			len(files), files)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateSourced {
		t.Errorf("title state = %s, want Sourced (a failed write-time check must not mark it Failed or Available)", got)
	}
	if report.Failed == 0 {
		t.Errorf("failed = 0, want 1 (the blocked materialize step): %v", report.ErrorMessages)
	}
	warning := strings.Join(env.warnings, "\n")
	if !strings.Contains(warning, "unknown episode count") {
		t.Errorf("warnings = %q, want a \"unknown episode count\" line", warning)
	}
	if errorsText := strings.Join(report.ErrorMessages, "\n"); !strings.Contains(errorsText, "L1 verification failed") {
		t.Errorf("report errors = %q, want the L1 refusal reason", errorsText)
	}
}

// ---------------------------------------------------------------------------
// two sites, each half a season → 16 episodes, mixed sites
// ---------------------------------------------------------------------------

// TestFullSeasonAggregatesSites: siteA carries 1–10, siteB
// carries 8–16. The season must be complete, and episodes 11–16 must point at
// siteB — proof that the locator really carries the site per episode.
func TestFullSeasonAggregatesSites(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	// siteA carries the actor column, so it scores 10 points higher than siteB.
	// Where both can serve an episode the scorer prefers siteA; episodes 11–16
	// only exist on siteB, which is the mixed-site half of the test.
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 1111, remarks: "更新至10集 1080P", actor: "宋慧乔", episodes: 10})
	env.addSite(t, fakeCMSSite{key: "siteB", vodID: 2222, remarks: "更新至16集", actor: "-", episodes: 16})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	env.runRound(t, env.newStack(t, 0))

	if files := env.strmFiles(t); len(files) != 16 {
		t.Fatalf("strm files = %d, want 16: %v", len(files), files)
	}
	contents := env.strmContents(t)
	for episode := 1; episode <= 16; episode++ {
		name := fmt.Sprintf("黑暗荣耀 S01E%02d.strm", episode)
		content, ok := contents[name]
		if !ok {
			t.Fatalf("missing %s", name)
		}
		// every file names the work, so which site carries the
		// episode is decided at play time (the source rows below still record
		// which site the round preferred).
		if !strings.Contains(content, fmt.Sprintf("/hls?tmdb=%d&type=tv&season=1&ep=%d", tmdbID, episode)) {
			t.Errorf("%s = %q, want the stable tmdb address for ep=%d", name, content, episode)
		}
	}

	// The source rows agree with the files.
	sites := make(map[int]string)
	for _, row := range env.sourceRows(t, tmdbID) {
		if row.Episode == nil || row.Locator == nil {
			t.Fatalf("source row without episode/locator: %+v", row)
		}
		sites[*row.Episode] = strings.SplitN(*row.Locator, "|", 2)[0]
	}
	if len(sites) != 16 {
		t.Fatalf("episodes with a source row = %d, want 16 (%v)", len(sites), sites)
	}
	for episode := 11; episode <= 16; episode++ {
		if sites[episode] != "siteB" {
			t.Errorf("episode %d source site = %q, want siteB", episode, sites[episode])
		}
	}
}

// ---------------------------------------------------------------------------
// an episode nobody carries is skipped, the show goes on
// ---------------------------------------------------------------------------

// TestFullSeasonSkipsMissingEpisodes: TMDB says 16, the two sites carry 6 and 5.
// Episodes 7–16 have no source; they are skipped (and recorded as missing) while
// the six available episodes still land and the title still reaches Available.
func TestFullSeasonSkipsMissingEpisodes(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 1111, remarks: "更新至6集", actor: "宋慧乔", episodes: 6})
	env.addSite(t, fakeCMSSite{key: "siteB", vodID: 2222, remarks: "更新至5集", actor: "-", episodes: 5})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	report := env.runRound(t, env.newStack(t, 0))
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0: a missing episode must not fail the show (errors: %v)",
			report.Failed, report.ErrorMessages)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available", got)
	}
	if files := env.strmFiles(t); len(files) != 6 {
		t.Fatalf("strm files = %d, want 6: %v", len(files), files)
	}

	episodes := env.episodeRows(t, tmdbID, 1)
	if len(episodes) != 16 {
		t.Fatalf("episode rows = %d, want 16", len(episodes))
	}
	missingStates := make([]string, 0, 10)
	for _, episode := range episodes {
		if episode.State != nil && string(*episode.State) == store.EpisodeStateMissing {
			missingStates = append(missingStates, strconv.Itoa(episode.Episode))
		}
	}
	if got := strings.Join(missingStates, ","); got != "7,8,9,10,11,12,13,14,15,16" {
		t.Errorf("episodes marked missing = %q, want 7-16", got)
	}
	if warning := strings.Join(env.warnings, "\n"); !strings.Contains(warning, "no eligible source") {
		t.Errorf("warnings = %q, want a \"no eligible source\" note", warning)
	}
}

// TestFullSeasonToleratesAGapInTheSourceRows is the materializer half of the
// same rule: sources exist for 1–5 and 7–16, so episode 6 simply has no local
// source. Fifteen files are written, the show is not failed, and the missing
// episode does not stop the other fifteen.
func TestFullSeasonToleratesAGapInTheSourceRows(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至16集", episodes: 16})

	episodes := []int{1, 2, 3, 4, 5, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	seedSourcedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022, episodes, nil, env.mediaRoot)

	report := env.runRound(t, env.newStack(t, 0))
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0 (errors: %v)", report.Failed, report.ErrorMessages)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available", got)
	}
	files := env.strmFiles(t)
	if len(files) != 15 {
		t.Fatalf("strm files = %d, want 15: %v", len(files), files)
	}
	for _, file := range files {
		if strings.Contains(file, "S01E06") {
			t.Errorf("S01E06 was written although no source row exists for it: %s", file)
		}
	}
}

// ---------------------------------------------------------------------------
// already landed episodes are never rewritten
// ---------------------------------------------------------------------------

// TestFullSeasonDoesNotRewriteLandedEpisodes: episodes 1–4
// already have an artifact and a file. The round must write 5–16 and leave the
// four old files byte-identical with an unchanged mtime (a new mtime makes 飞牛
// rescan the show for nothing).
func TestFullSeasonDoesNotRewriteLandedEpisodes(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至16集", episodes: 16})

	all := make([]int, 0, 16)
	for episode := 1; episode <= 16; episode++ {
		all = append(all, episode)
	}
	seedSourcedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022, all, []int{1, 2, 3, 4}, env.mediaRoot)

	before := make(map[string]time.Time)
	for _, episode := range []int{1, 2, 3, 4} {
		path := filepath.Join(env.mediaRoot, "tv", "黑暗荣耀 (2022)", fmt.Sprintf("黑暗荣耀 S01E%02d.strm", episode))
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat old strm: %v", err)
		}
		before[path] = info.ModTime()
	}
	// Make the old mtimes unmistakably old so a rewrite is impossible to miss.
	old := time.Now().Add(-24 * time.Hour)
	for path := range before {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		before[path] = old
	}

	env.runRound(t, env.newStack(t, 0))

	if files := env.strmFiles(t); len(files) != 16 {
		t.Fatalf("strm files = %d, want 16: %v", len(files), files)
	}
	for path, want := range before {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if !info.ModTime().Equal(want) {
			t.Errorf("%s mtime = %v, want the untouched %v", filepath.Base(path), info.ModTime(), want)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(body) != "http://old/strm\n" {
			t.Errorf("%s was rewritten: %q", filepath.Base(path), string(body))
		}
	}

	// A second round on the same registry must not touch anything either: the
	// title is Available, and no materialize step may run for it.
	mtimes := make(map[string]time.Time)
	for _, file := range env.strmFiles(t) {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		mtimes[file] = info.ModTime()
	}
	env.runRound(t, env.newStack(t, 0))
	for file, want := range mtimes {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatalf("stat %s: %v", file, err)
		}
		if !info.ModTime().Equal(want) {
			t.Errorf("second round rewrote %s (mtime %v → %v)", filepath.Base(file), want, info.ModTime())
		}
	}
}

// ---------------------------------------------------------------------------
// a batch-limited round leaves the rest for the next round
// ---------------------------------------------------------------------------

// TestFullSeasonBatchLimitContinuesNextRound. With
// --episode-batch 8 the first round writes 8 files and stays in Sourced (with
// Remaining reported in the step detail); the second round writes the other 8 and
// only then moves the title to Materialized → Available.
func TestFullSeasonBatchLimitContinuesNextRound(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至16集", episodes: 16})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	stack := env.newStack(t, 8)
	first := env.runRound(t, stack)
	if first.Failed != 0 {
		t.Fatalf("round 1 failed = %d: %v", first.Failed, first.ErrorMessages)
	}
	if first.Materialized != 0 {
		t.Errorf("round 1 materialized = %d, want 0 (only 8 of 16 episodes were written)", first.Materialized)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateSourced {
		t.Fatalf("state after round 1 = %s, want Sourced (the batch is not the whole season)", got)
	}
	if files := env.strmFiles(t); len(files) != 8 {
		t.Fatalf("round 1 strm files = %d, want 8: %v", len(files), files)
	}
	detail := strings.Join(stepDetails(first), "\n")
	if !strings.Contains(detail, "8 episode(s) still pending") {
		t.Errorf("round 1 steps = %q, want a \"8 episode(s) still pending\" detail", detail)
	}
	episodes := env.episodeRows(t, tmdbID, 1)
	written := 0
	for _, episode := range episodes {
		if episode.State != nil && string(*episode.State) == store.EpisodeStateMaterialized {
			written++
		}
	}
	if written != 8 {
		t.Errorf("episode table materialized = %d after round 1, want 8", written)
	}

	second := env.runRound(t, stack)
	if second.Failed != 0 {
		t.Fatalf("round 2 failed = %d: %v", second.Failed, second.ErrorMessages)
	}
	if second.Materialized != 1 {
		t.Errorf("round 2 materialized = %d, want 1 (the remaining 8 episodes completed the season)", second.Materialized)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("state after round 2 = %s, want Available", got)
	}
	if files := env.strmFiles(t); len(files) != 16 {
		t.Fatalf("round 2 strm files = %d, want 16: %v", len(files), files)
	}
	if _, show := env.tmdb.calls(); show > 1 {
		t.Errorf("TMDB show-level calls = %d, want at most 1 (the season endpoint carried the list)", show)
	}
}

// stepDetails renders every step's detail, for assertions on the user-visible
// "how many are left" text.
func stepDetails(report *pipeline.RunReport) []string {
	details := make([]string, 0, len(report.Steps))
	for _, step := range report.Steps {
		if step.Detail != "" {
			details = append(details, step.Detail)
		}
	}
	return details
}

// ---------------------------------------------------------------------------
// the TMDB episode list is optional: no key → the single-episode fallback
// ---------------------------------------------------------------------------

// TestFullSeasonWithoutTMDBKeepsOneEpisode: a deployment without a TMDB key (or a
// TMDB outage) must still materialize the episode it can name, with a warning —
// not fail the title and not write sixteen files from an invented list.
func TestFullSeasonWithoutTMDBKeepsOneEpisode(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至16集", episodes: 16})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)
	t.Setenv("TMDB_API_KEY", "") // belt and braces: newFullSeasonEnv does not set it

	// No tmdbBase at all: the client falls back to the official URL, which is
	// never reached because the API key is empty (that is the assertion).
	stack, err := newAutoStack(&globalOptions{config: env.dir}, autoBuildOptions{
		sourcesPath: env.writeSources(t),
		mediaRoot:   env.mediaRoot,
		serveURL:    "http://rk.test:7570",
		warnf:       func(format string, args ...any) { env.warnings = append(env.warnings, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	defer closeAutoStack(stack)

	report := env.runRound(t, stack)
	if report.Failed != 0 {
		t.Fatalf("failed = %d, want 0: a missing TMDB episode list degrades (errors: %v)",
			report.Failed, report.ErrorMessages)
	}
	if files := env.strmFiles(t); len(files) != 1 {
		t.Fatalf("strm files = %d, want 1 (S01E01 only): %v", len(files), files)
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available", got)
	}
	if warning := strings.Join(env.warnings, "\n"); !strings.Contains(warning, "lookup failed") {
		t.Errorf("warnings = %q, want the TMDB failure note", warning)
	}
	if episodes := env.episodeRows(t, tmdbID, 1); len(episodes) != 0 {
		t.Errorf("episode rows = %v, want none: without TMDB there is no expected list to store", episodes)
	}
}

// ---------------------------------------------------------------------------
// unit-level pins for the pieces the end-to-end tests rely on
// ---------------------------------------------------------------------------

// TestFullSeasonCapacityChoosesTheSmallerWitness pins cmsEpisodeCapacity: the
// remarks and the play list are two claims and the smaller one wins, because
// either can be stale in the direction that produces a 404.
func TestFullSeasonCapacityChoosesTheSmallerWitness(t *testing.T) {
	cases := []struct {
		name     string
		item     cmsItemForTest
		tmdb     int
		want     int
		verified bool
	}{
		{"remarks and play agree", cmsItemForTest{remarks: "更新至16集", episodes: 16}, 16, 16, true},
		{"remarks short", cmsItemForTest{remarks: "更新至8集", episodes: 16}, 16, 8, true},
		{"play short", cmsItemForTest{remarks: "全16集", episodes: 8}, 16, 8, true},
		{"tmdb caps a greedy site", cmsItemForTest{remarks: "全40集", episodes: 40}, 16, 16, true},
		{"remarks only", cmsItemForTest{remarks: "更新至12集"}, 16, 12, true},
		{"play only", cmsItemForTest{episodes: 10}, 16, 10, true},
		{"nothing to parse", cmsItemForTest{remarks: "已完结"}, 16, 16, false},
	}
	for _, tc := range cases {
		item := cms.Item{VodRemarks: tc.item.remarks}
		if tc.item.episodes > 0 {
			item.PlayFrom = "主线"
			item.PlayURL = playURLForTest(tc.item.episodes)
		}
		got, verified := cmsEpisodeCapacity(item, tc.tmdb)
		if got != tc.want || verified != tc.verified {
			t.Errorf("%s: cmsEpisodeCapacity = (%d,%v), want (%d,%v)",
				tc.name, got, verified, tc.want, tc.verified)
		}
	}
}

// cmsItemForTest is the input of one cmsEpisodeCapacity case.
type cmsItemForTest struct {
	remarks  string
	episodes int
}

// playURLForTest builds an n-episode AppleCMS play list.
func playURLForTest(episodes int) string {
	parts := make([]string, 0, episodes)
	for number := 1; number <= episodes; number++ {
		parts = append(parts, fmt.Sprintf("第%02d集$https://cdn.example.test/e%d.m3u8", number, number))
	}
	return strings.Join(parts, "#")
}

// TestFormatEpisodeNumbers pins the compact episode ranges used in Detail.
func TestFormatEpisodeNumbers(t *testing.T) {
	cases := []struct {
		in   []int
		want string
	}{
		{[]int{1}, "1"},
		{[]int{1, 2, 3}, "1-3"},
		{[]int{1, 3, 5, 6, 7}, "1,3,5-7"},
		{[]int{7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, "7-16"},
		{nil, ""},
	}
	for _, tc := range cases {
		if got := formatEpisodeNumbers(tc.in); got != tc.want {
			t.Errorf("formatEpisodeNumbers(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestFullSeasonSkipsTMDBLookupForMovies: a movie has no season, so the source
// lookup must not spend a TMDB request on /tv/{id}/season/1 (which 404s for a
// movie id) and must keep the legacy single-source behaviour.
func TestFullSeasonSkipsTMDBLookupForMovies(t *testing.T) {
	env := newFullSeasonEnv(t) // the stub has no episodes at all
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, title: "某电影", remarks: "HD 1080P", episodes: 1})
	env.writeSources(t)

	finder, err := newAutoSourceFinder([]config.CMSSource{{
		Key: "siteA", Name: "站一", API: env.cms.URL + "/siteA/api.php/provide/vod/",
		Referer: env.cms.URL + "/", Alive: true,
	}}, nil, nil, nil, 5*time.Second, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newAutoSourceFinder: %v", err)
	}
	finder.season = 1
	finder.episodeList = tmdb.New(tmdb.Config{APIKey: "test-key", BaseURL: env.tmdb.server.URL})

	name, year := "某电影", 2023
	result, err := finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: &registry.Title{TMDBID: 7788, MediaType: "movie", NameZH: &name, Year: &year},
		Year:  year,
	})
	if err != nil {
		t.Fatalf("FindSources: %v", err)
	}
	if len(result.Sources) != 1 {
		t.Fatalf("sources = %d, want 1 (legacy single-source behaviour)", len(result.Sources))
	}
	if result.Sources[0].Episode == nil || *result.Sources[0].Episode != 1 {
		t.Errorf("episode = %v, want 1", result.Sources[0].Episode)
	}
	if result.Sources[0].Season == nil || *result.Sources[0].Season != 1 {
		t.Errorf("season = %v, want 1", result.Sources[0].Season)
	}
	if season, show := env.tmdb.calls(); season != 0 || show != 0 {
		t.Errorf("TMDB calls for a movie = season %d show %d, want 0/0", season, show)
	}
}

// TestFullSeasonThreeSitesCostFourRequests is the budget evidence for the
// per-round episode cap. The naive estimate is "16 episodes × M sites = 16M
// queries"; this test pins the real number: one TMDB season call plus one search
// per site, because a CMS search already returns every episode's play URL.
// Per-episode scoring is local.
//
// The write-time L1 check adds exactly one more search per site: it
// verifies the address the strm really contains (/hls?tmdb=…), and that
// selection searches each site once per batch — not once per episode. The round
// therefore costs 1 TMDB call + 2 × M searches, which is still independent of
// the episode count. It also logs the wall time of a full 16×3 round on local
// stubs.
func TestFullSeasonThreeSitesCostFourRequests(t *testing.T) {
	const tmdbID = 136283
	env := newFullSeasonEnv(t, episodeNames(16)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 1111, remarks: "更新至16集 1080P", actor: "宋慧乔", episodes: 16})
	env.addSite(t, fakeCMSSite{key: "siteB", vodID: 2222, remarks: "更新至12集", actor: "-", episodes: 12})
	env.addSite(t, fakeCMSSite{key: "siteC", vodID: 3333, remarks: "已完结", actor: "-", episodes: 10})
	seedMatchedTitle(t, env.dir, tmdbID, "黑暗荣耀", 2022)

	stack := env.newStack(t, 0)
	start := time.Now()
	report := env.runRound(t, stack)
	elapsed := time.Since(start)

	if report.Failed != 0 {
		t.Fatalf("failed = %d: %v", report.Failed, report.ErrorMessages)
	}
	if files := env.strmFiles(t); len(files) != 16 {
		t.Fatalf("strm files = %d, want 16: %v", len(files), files)
	}
	cmsRequests := env.searchCount("siteA") + env.searchCount("siteB") + env.searchCount("siteC")
	season, show := env.tmdb.calls()
	if cmsRequests != 6 {
		t.Errorf("CMS requests = %d, want 6 (source round + stable L1 check, one search per site each; never one per episode)", cmsRequests)
	}
	if season+show != 1 {
		t.Errorf("TMDB requests = %d (season %d, show %d), want 1", season+show, season, show)
	}
	// The third site advertises no number in "已完结" and has 10 play URLs, so its
	// capacity is the play list's 10; it never outranks siteA and never breaks the
	// season. All 16 episodes exist because siteA covers them.
	t.Logf("16 episodes × 3 sites: %d CMS + %d TMDB HTTP requests, %s wall time on local stubs",
		cmsRequests, season+show, elapsed.Round(time.Millisecond))
}

func TestAutoRetriesOnlyRefusedEpisode(t *testing.T) {
	const id = 136283
	env := newFullSeasonEnv(t, episodeNames(2)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	env.writeSources(t)
	seedMatchedTitle(t, env.dir, id, "黑暗荣耀", 2022)
	dir := filepath.Join(env.mediaRoot, "tv", "黑暗荣耀 (2022)")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	one := filepath.Join(dir, "黑暗荣耀 S01E01.strm")
	two := filepath.Join(dir, "黑暗荣耀 S01E02.strm")
	if err := os.WriteFile(two, []byte("用户文件"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		t.Helper()
		out, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL, "--tmdb-base", env.tmdb.server.URL, "--json")
		if err != nil {
			t.Fatal(err, stderr, out)
		}
		return out
	}
	first := run()
	if rows := artifactRows(t, env.dir); len(rows) != 1 || rows[0].Path == nil || *rows[0].Path != one {
		t.Fatal(rows)
	}
	if body, err := os.ReadFile(two); err != nil || string(body) != "用户文件" {
		t.Fatal(string(body), err)
	}
	if state := env.titleState(t, id); state != registry.StateSourced || !strings.Contains(first, "S01E02") || !strings.Contains(first, "refusing to overwrite") {
		t.Fatalf("state=%s, report=%s", state, first)
	}
	before, err := os.Stat(one)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(two); err != nil {
		t.Fatal(err)
	}
	second := run()
	if state := env.titleState(t, id); state != registry.StateAvailable {
		t.Fatalf("state=%s, report=%s", state, second)
	}
	if rows := artifactRows(t, env.dir); len(rows) != 2 || rows[1].Path == nil || *rows[1].Path != two {
		t.Fatal(rows)
	}
	if after, err := os.Stat(one); err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("重试改动了第一集", err)
	}
	if body, err := os.ReadFile(two); err != nil || !strings.Contains(string(body), "ep=2") {
		t.Fatal(string(body), err)
	}
}
