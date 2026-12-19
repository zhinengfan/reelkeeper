package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// testServeURL is a player-reachable address for the write path. The L0
// check refuses a loopback serve_url (the CLI default is 127.0.0.1, which is how
// production wrote 299 black-screen strm files), so every test that expects files
// to be written passes this explicitly.
const testServeURL = "http://rk.test:7570"

// autoTestEnv is a complete data directory: rules, corrections, sources
// pointing at a CMS stub, hooks pointing at a webhook stub, and a media root
// under a temp directory.
type autoTestEnv struct {
	dir       string
	mediaRoot string
	cms       *httptest.Server
	webhook   *httptest.Server

	mu         sync.Mutex
	cmsQueries []string
	hookBodies []map[string]any
}

func newAutoTestEnv(t *testing.T) *autoTestEnv {
	t.Helper()
	// The source step asks TMDB how many episodes a show has, so
	// every auto round talks to TMDB. These tests are hermetic by contract:
	// clearing the key turns the episode lookup into the documented "no TMDB"
	// fallback (one S01E01) instead of reaching api.themoviedb.org from a unit
	// test. A test that needs TMDB sets the key against its own httptest server
	// after calling this helper.
	t.Setenv("TMDB_API_KEY", "")
	env := &autoTestEnv{
		dir:       t.TempDir(),
		mediaRoot: filepath.Join(t.TempDir(), "media"),
	}

	// itemFor renders the one item a vod id names, with a play URL served by
	// this same stub: the L1 check resolves the episode through the CMS
	// detail endpoint and then fetches the playlist, so an unreachable CDN would
	// (correctly) stop the write. Search and detail share these bodies.
	itemFor := func(vodID int64) (string, bool) {
		switch vodID {
		case 7788:
			return fmt.Sprintf(`{"vod_id":7788,"vod_name":"爱的迫降","vod_year":"2019","vod_area":"韩国","vod_remarks":"更新至16集 1080P","vod_play_from":"主线","vod_play_url":"第01集$%s/cdn/7788/e1.m3u8"}`, env.cms.URL), true
		case 7747:
			return fmt.Sprintf(`{"vod_id":7747,"vod_name":"黑暗荣耀","vod_year":"2022","vod_area":"韩国","vod_class":"韩剧","vod_play_from":"主线","vod_play_url":"第01集$%s/cdn/7747/e1.m3u8"}`, env.cms.URL), true
		case 145126:
			return fmt.Sprintf(`{"vod_id":145126,"vod_name":"黑暗荣耀","vod_year":"2024","vod_area":"中国大陆","vod_class":"现代都市","vod_play_from":"主线","vod_play_url":"第01集$%s/cdn/145126/e1.m3u8"}`, env.cms.URL), true
		default:
			return "", false
		}
	}
	env.cms = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The write-time check (L1 / aggregate) fetches the playlist *and*
		// samples its first segment, so the fake CDN answers a real TS body.
		if isSegmentRequest(r.URL.Path) {
			writeFakeTSSegment(w)
			return
		}
		// L1: the write-time check resolves the episode's playlist
		// through the same server, so it serves a minimal valid one here.
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, testM3U8Body)
			return
		}
		keyword := r.URL.Query().Get("wd")
		// Search also sends ac=detail (AppleCMS convention); only a request that
		// names ids= is the play-time single-item lookup.
		if ids := r.URL.Query().Get("ids"); ids != "" {
			vodID, parseErr := strconv.ParseInt(ids, 10, 64)
			item, ok := itemFor(vodID)
			if parseErr != nil || !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":1,"list":[`+item+`]}`)
			return
		}
		env.mu.Lock()
		env.cmsQueries = append(env.cmsQueries, keyword)
		env.mu.Unlock()
		if keyword == "坏数据" {
			// One broken title must not stop the round.
			http.Error(w, "upstream exploded", http.StatusInternalServerError)
			return
		}
		if keyword == "黑暗荣耀" {
			// The real production shape: two exact-title hits, 2024 (mainland short
			// drama) listed first, 2022 (Korean drama) later. Only the matched year
			// can pick 7747.
			first, _ := itemFor(145126)
			second, _ := itemFor(7747)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":1,"list":[`+first+`,`+second+`]}`)
			return
		}
		if keyword != "爱的迫降" {
			_, _ = io.WriteString(w, `{"code":1,"list":[]}`)
			return
		}
		item, _ := itemFor(7788)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":1,"list":[`+item+`]}`)
	}))
	t.Cleanup(env.cms.Close)

	env.webhook = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		env.mu.Lock()
		env.hookBodies = append(env.hookBodies, body)
		env.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(env.webhook.Close)

	files := map[string]string{
		"rules.yaml": `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    serve_url: http://nas:7570
`,
		"corrections.yaml": `corrections:
  - pattern: "^爱的迫降$"
    tmdb_id: 85552
    media_type: tv
  - pattern: "^坏数据$"
    tmdb_id: 99001
    media_type: tv
`,
		"sources.yaml": fmt.Sprintf(`cms:
  - key: stub
    name: 测试站
    api: %s/api.php/provide/vod/
    referer: %s/
    alive: true
fntv:
  media_root: %s
`, env.cms.URL, env.cms.URL, env.mediaRoot),
		"hooks.yaml": fmt.Sprintf(`hooks:
  on_available:
    - url: %s/hook
      events: ["*"]
`, env.webhook.URL),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(env.dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return env
}

// seedDiscovered inserts one Discovered title with a temporary negative id, as
// `rk discover pull` would.
func (env *autoTestEnv) seedDiscovered(t *testing.T, tmdbID int64, name string) {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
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
		State:          registry.StateDiscovered,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

// seedMatched inserts a title the matcher already resolved, with the year it
// resolved to, so one test can exercise the source step in isolation.
func (env *autoTestEnv) seedMatched(t *testing.T, tmdbID int64, name string, year int) {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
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

func (env *autoTestEnv) state(t *testing.T, tmdbID int64) registry.State {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	title, err := st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle(%d): %v", tmdbID, err)
	}
	return title.State
}

// sourceLocator returns the locator of the source row for one episode.
func (env *autoTestEnv) sourceLocator(t *testing.T, tmdbID int64, episode int) string {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	rows, err := st.ListSources(context.Background(), tmdbID, 1, episode)
	if err != nil {
		t.Fatalf("ListSources(%d, 1, %d): %v", tmdbID, episode, err)
	}
	if len(rows) == 0 {
		t.Fatalf("no source row for tmdb=%d ep=%d", tmdbID, episode)
	}
	if rows[0].Locator == nil {
		t.Fatalf("source row without locator: %+v", rows[0])
	}
	return *rows[0].Locator
}

func (env *autoTestEnv) events(t *testing.T) []registry.Event {
	t.Helper()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	rows, err := st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	return rows
}

func (env *autoTestEnv) topicCounts(t *testing.T) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	for _, row := range env.events(t) {
		if row.Topic != nil {
			counts[*row.Topic]++
		}
	}
	return counts
}

func (env *autoTestEnv) hookTopics() []string {
	env.mu.Lock()
	defer env.mu.Unlock()
	topics := make([]string, 0, len(env.hookBodies))
	for _, body := range env.hookBodies {
		if topic, ok := body["topic"].(string); ok {
			topics = append(topics, topic)
		}
	}
	return topics
}

func decodeAutoReport(t *testing.T, stdout string) map[string]any {
	t.Helper()
	var report map[string]any
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode auto JSON %q: %v", stdout, err)
	}
	return report
}

// TestAutoRunsTheWholePipeline at CLI
// level: one round takes a Discovered title to Available, writes exactly one
// event per transition, creates the strm file, and POSTs every transition to the
// webhook configured in hooks.yaml.
func TestAutoRunsTheWholePipeline(t *testing.T) {
	env := newAutoTestEnv(t)
	env.seedDiscovered(t, -101, "爱的迫降")

	stdout, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL, "--json")
	if err != nil {
		t.Fatalf("rk auto: %v\nstderr=%s", err, stderr)
	}
	report := decodeAutoReport(t, stdout)
	for key, want := range map[string]float64{
		"matched": 1, "sourced": 1, "materialized": 1, "available": 1, "failed": 0,
	} {
		if got, _ := report[key].(float64); got != want {
			t.Errorf("report[%s] = %v, want %v\nreport=%v", key, report[key], want, report)
		}
	}

	if got := env.state(t, 85552); got != registry.StateAvailable {
		t.Errorf("state = %s, want Available", got)
	}

	// Exactly one event per transition: the bus delivers, it never writes.
	counts := env.topicCounts(t)
	for _, topic := range []string{"title.matched", "title.sourced", "title.materialized", "title.available"} {
		if counts[topic] != 1 {
			t.Errorf("event %s = %d, want exactly 1 (counts=%v)", topic, counts[topic], counts)
		}
	}
	if counts["automation.run"] != 1 {
		t.Errorf("automation.run = %d, want 1", counts["automation.run"])
	}

	// The webhook really received the chain.
	topics := env.hookTopics()
	joined := strings.Join(topics, ",")
	for _, want := range []string{"title.matched", "title.sourced", "title.materialized", "title.available"} {
		if !strings.Contains(joined, want) {
			t.Errorf("webhook topics %v missing %q", topics, want)
		}
	}

	// the strm stores the work identity plus the episode coordinate,
	// never a site/vod_id and never the (expiring) m3u8 URL.
	matches, err := filepath.Glob(filepath.Join(env.mediaRoot, "tv", "*", "*.strm"))
	if err != nil {
		t.Fatalf("glob strm: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("strm files = %v, want exactly 1", matches)
	}
	content, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read strm: %v", err)
	}
	if !strings.Contains(string(content), "/hls?tmdb=85552&type=tv&season=1&ep=1") {
		t.Errorf("strm content = %q, want the stable tmdb address (task 055)", string(content))
	}
	if strings.Contains(string(content), "site=") || strings.Contains(string(content), "vod=") {
		t.Errorf("strm content = %q, must not pin one site", string(content))
	}
	if strings.Contains(string(content), ".m3u8") {
		t.Errorf("strm content = %q, must never store an m3u8 URL", string(content))
	}
}

// Acceptance item 7 at CLI level: the broken title is reported, the healthy one
// still reaches Available.
func TestAutoContinuesAfterASingleFailure(t *testing.T) {
	env := newAutoTestEnv(t)
	env.seedDiscovered(t, -102, "坏数据")
	env.seedDiscovered(t, -101, "爱的迫降")

	stdout, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL, "--json")
	if err != nil {
		t.Fatalf("rk auto: %v\nstderr=%s", err, stderr)
	}
	report := decodeAutoReport(t, stdout)
	if got, _ := report["failed"].(float64); got != 1 {
		t.Errorf("failed = %v, want 1\nreport=%v", report["failed"], report)
	}
	if got, _ := report["available"].(float64); got != 1 {
		t.Errorf("available = %v, want 1 (the healthy title still finished)", report["available"])
	}
	if got := env.state(t, 85552); got != registry.StateAvailable {
		t.Errorf("healthy title state = %s, want Available", got)
	}
	if got := env.state(t, 99001); got != registry.StateMatched {
		t.Errorf("broken title state = %s, want Matched (source lookup failed)", got)
	}
}

// Acceptance item 8: --dry-run writes nothing, not even a media file.
func TestAutoDryRunWritesNothing(t *testing.T) {
	env := newAutoTestEnv(t)
	env.seedDiscovered(t, -101, "爱的迫降")

	stdout, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL, "--dry-run", "--json")
	if err != nil {
		t.Fatalf("rk auto --dry-run: %v\nstderr=%s", err, stderr)
	}
	report := decodeAutoReport(t, stdout)
	if dryRun, _ := report["dry_run"].(bool); !dryRun {
		t.Errorf("report.dry_run = %v, want true", report["dry_run"])
	}
	for _, key := range []string{"matched", "sourced", "materialized", "available", "failed"} {
		if got, _ := report[key].(float64); got != 0 {
			t.Errorf("report[%s] = %v, want 0 in a dry run", key, report[key])
		}
	}
	if got := env.state(t, -101); got != registry.StateDiscovered {
		t.Errorf("state = %s, want Discovered (dry run must not advance)", got)
	}
	if counts := env.topicCounts(t); len(counts) != 0 {
		t.Errorf("events = %v, want none", counts)
	}
	if _, statErr := os.Stat(filepath.Join(env.mediaRoot, "tv")); !os.IsNotExist(statErr) {
		t.Errorf("media library was created during a dry run: %v", statErr)
	}
	if queries := env.cmsQueries; len(queries) != 0 {
		t.Errorf("CMS was probed during a dry run: %v", queries)
	}
}

// Acceptance item 4: `rk match run` on a new title leaves a title.matched event
// behind, which is what `rk events tail` reads.
func TestMatchRunWritesTheMatchedEvent(t *testing.T) {
	env := newAutoTestEnv(t)
	// Remove the discover seed: this test starts from `match run --title`.
	stdout, stderr, err := runRoot(t, "match", "run", "--title", "爱的迫降",
		"--config", env.dir, "--json")
	if err != nil {
		t.Fatalf("rk match run: %v\nstdout=%s\nstderr=%s", stdout, stderr, err)
	}
	if !strings.Contains(stdout, "85552") {
		t.Fatalf("match run stdout = %q, want tmdb id 85552", stdout)
	}
	counts := env.topicCounts(t)
	if counts["title.matched"] != 1 {
		t.Errorf("title.matched events = %d, want 1 (titles must not be inserted as Matched)", counts["title.matched"])
	}
	if got := env.state(t, 85552); got != registry.StateMatched {
		t.Errorf("state = %s, want Matched", got)
	}
}

// Acceptance item 5: the transition is really two steps, so the event carries
// from=Discovered to=Matched.
func TestMatchRunEventIsATwoStepTransition(t *testing.T) {
	env := newAutoTestEnv(t)
	if _, stderr, err := runRoot(t, "match", "run", "--title", "爱的迫降", "--config", env.dir); err != nil {
		t.Fatalf("rk match run: %v\nstderr=%s", err, stderr)
	}
	var payload struct {
		TMDBID int64  `json:"tmdb_id"`
		From   string `json:"from"`
		To     string `json:"to"`
	}
	found := false
	for _, row := range env.events(t) {
		if row.Topic == nil || *row.Topic != "title.matched" || row.Payload == nil {
			continue
		}
		if err := json.Unmarshal([]byte(*row.Payload), &payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		found = true
	}
	if !found {
		t.Fatal("no title.matched event written")
	}
	if payload.From != "Discovered" || payload.To != "Matched" || payload.TMDBID != 85552 {
		t.Errorf("payload = %+v, want 85552 Discovered→Matched", payload)
	}
}

// The sources.yaml media_root is used when --media-root is omitted, and a
// relative --media-root is rejected instead of writing into the working
// directory.
func TestAutoMediaRootResolution(t *testing.T) {
	env := newAutoTestEnv(t)
	env.seedDiscovered(t, -101, "爱的迫降")

	if _, _, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL,
		"--media-root", "relative/path"); err == nil {
		t.Fatal("relative --media-root was accepted, want an error")
	}

	if _, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL); err != nil {
		t.Fatalf("rk auto with fntv.media_root: %v\nstderr=%s", err, stderr)
	}
	if _, err := os.Stat(filepath.Join(env.mediaRoot, "tv")); err != nil {
		t.Errorf("fntv.media_root was not used: %v", err)
	}
}

// A hooks-free data directory still runs; nothing is delivered, but the events
// are written (the bus is optional).
func TestAutoRunsWithoutHooksFile(t *testing.T) {
	env := newAutoTestEnv(t)
	if err := os.Remove(filepath.Join(env.dir, "hooks.yaml")); err != nil {
		t.Fatalf("remove hooks.yaml: %v", err)
	}
	env.seedDiscovered(t, -101, "爱的迫降")

	if _, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL); err != nil {
		t.Fatalf("rk auto without hooks.yaml: %v\nstderr=%s", err, stderr)
	}
	if got := env.state(t, 85552); got != registry.StateAvailable {
		t.Errorf("state = %s, want Available", got)
	}
	if topics := env.hookTopics(); len(topics) != 0 {
		t.Errorf("webhook received %v without a hooks.yaml", topics)
	}
	if counts := env.topicCounts(t); counts["title.available"] != 1 {
		t.Errorf("title.available = %d, want 1", counts["title.available"])
	}
}

// The sources.yaml CMS URL must be probed with the title name, not a fixed
// keyword, or a real deployment would match the wrong show.
func TestAutoQueriesCMSWithTheTitle(t *testing.T) {
	env := newAutoTestEnv(t)
	env.seedDiscovered(t, -101, "爱的迫降")
	if _, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL); err != nil {
		t.Fatalf("rk auto: %v\nstderr=%s", err, stderr)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.cmsQueries) == 0 || env.cmsQueries[0] != "爱的迫降" {
		t.Errorf("CMS queries = %v, want the title name", env.cmsQueries)
	}
}

// urlQueryEscape keeps the strm assertion honest about the site key encoding.
func urlQueryEscape(raw string) string { return url.QueryEscape(raw) }

// TestAutoSourceLookupUsesTheMatchedYear: the year the
// match step resolved must reach the CMS source lookup, not just sit in the
// title row. The stub returns two 黑暗荣耀 entries,
// with the 2024 mainland short drama first; only the year can pick 7747.
func TestAutoSourceLookupUsesTheMatchedYear(t *testing.T) {
	env := newAutoTestEnv(t)
	env.seedMatched(t, 88888, "黑暗荣耀", 2022)

	stdout, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL, "--json")
	if err != nil {
		t.Fatalf("rk auto: %v\nstderr=%s", err, stderr)
	}
	report := decodeAutoReport(t, stdout)
	if got, _ := report["sourced"].(float64); got != 1 {
		t.Fatalf("sourced = %v, want 1\nreport=%v", report["sourced"], report)
	}

	matches, globErr := filepath.Glob(filepath.Join(env.mediaRoot, "tv", "*", "*.strm"))
	if globErr != nil {
		t.Fatalf("glob strm: %v", globErr)
	}
	if len(matches) != 1 {
		t.Fatalf("strm files = %v, want exactly 1", matches)
	}
	// the strm no longer records a vod_id, so the year evidence lives
	// in the source row (which site/vod the source step chose) instead.
	locator := env.sourceLocator(t, 88888, 1)
	if !strings.Contains(locator, "|7747") {
		t.Errorf("source locator = %q, want the 2022 entry (7747)", locator)
	}
	if strings.Contains(locator, "|145126") {
		t.Errorf("source locator = %q, picked the 2024 mainland short drama", locator)
	}
	// The matched year also names the media directory, so the two same-name
	// shows cannot collide inside the library.
	if !strings.Contains(matches[0], "黑暗荣耀 (2022)") {
		t.Errorf("strm path = %q, want the (2022) directory", matches[0])
	}
}

// TestAutoYearPlumbingIsSymmetric proves the year is not hard-coded to favour
// either entry: a title matched as 2024 gets the 2024 vod.
func TestAutoYearPlumbingIsSymmetric(t *testing.T) {
	env := newAutoTestEnv(t)
	env.seedMatched(t, 99999, "黑暗荣耀", 2024)

	if _, stderr, err := runRoot(t, "auto", "--config", env.dir, "--serve-url", testServeURL); err != nil {
		t.Fatalf("rk auto: %v\nstderr=%s", err, stderr)
	}
	matches, globErr := filepath.Glob(filepath.Join(env.mediaRoot, "tv", "*", "*.strm"))
	if globErr != nil {
		t.Fatalf("glob strm: %v", globErr)
	}
	if len(matches) != 1 {
		t.Fatalf("strm files = %v, want exactly 1", matches)
	}
	if locator := env.sourceLocator(t, 99999, 1); !strings.Contains(locator, "|145126") {
		t.Errorf("source locator = %q, want the 2024 entry (145126)", locator)
	}
}

// TestAutoFindSourcesScoresAcrossSites is the source-layer regression:
// two sites answer, the wrong one first, and lifecycle must
// receive the *scored* winner (site2|7747) instead of sources.yaml order.
func TestAutoFindSourcesScoresAcrossSites(t *testing.T) {
	stub := newTwoSiteStub(t)
	sites := []config.CMSSource{
		{Key: "site1", Name: "站一", API: stub.srv.URL + "/site1/api.php/provide/vod/", Referer: stub.srv.URL + "/", Alive: true},
		{Key: "site2", Name: "站二", API: stub.srv.URL + "/site2/api.php/provide/vod/", Referer: stub.srv.URL + "/", Alive: true},
	}
	finder, err := newAutoSourceFinder(sites, nil, nil, nil, 5*time.Second, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newAutoSourceFinder: %v", err)
	}

	name, year, origin := "黑暗荣耀", 2022, "KR"
	result, err := finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: &registry.Title{NameZH: &name, Year: &year, Origin: &origin},
		Year:  2022,
	})
	if err != nil {
		t.Fatalf("FindSources: %v", err)
	}
	if len(result.Sources) != 1 {
		t.Fatalf("sources = %+v, want exactly one scored winner", result.Sources)
	}
	winner := result.Sources[0]
	if winner.Kind != "cms" || winner.Locator != "site2|7747" {
		t.Errorf("winner = %s %s, want cms site2|7747 (site1 only has 第二季)", winner.Kind, winner.Locator)
	}
	if winner.Alive == nil || !*winner.Alive {
		t.Errorf("winner.Alive = %v, want true", winner.Alive)
	}
	if !strings.Contains(result.Detail, "score=") || !strings.Contains(result.Detail, "exact title") {
		t.Errorf("detail = %q, want the score and its reason", result.Detail)
	}
}

// TestAutoFindSourcesReportsTheSelectionTable keeps the failure loud: when the
// only hits are wrong, lifecycle gets an error whose text names the candidates
// and the reason, not a silent "no sources".
func TestAutoFindSourcesReportsTheSelectionTable(t *testing.T) {
	stub := newTwoSiteStub(t)
	sites := []config.CMSSource{
		{Key: "site1", Name: "站一", API: stub.srv.URL + "/site1/api.php/provide/vod/", Referer: stub.srv.URL + "/", Alive: true},
	}
	finder, err := newAutoSourceFinder(sites, nil, nil, nil, 5*time.Second, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newAutoSourceFinder: %v", err)
	}

	name, year := "黑暗荣耀", 2022
	_, err = finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: &registry.Title{NameZH: &name, Year: &year},
		Year:  2022,
	})
	if err == nil {
		t.Fatal("FindSources: nil error, want the selection table")
	}
	for _, want := range []string{"5560", "different season", "different season (黑暗荣耀 第二季)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%s", want, err)
		}
	}
}
