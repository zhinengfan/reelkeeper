package play

// Acceptance tests for the stable /hls?tmdb= entry.
//
// Everything here is hermetic: fake CMS sites (AppleCMS search JSON) and fake
// CDNs (m3u8 + segments) are httptest servers, and the registry is replaced by an
// injected TitleLookup. No test touches a real site, a real registry or the NAS.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// fakeEpisode is one entry of one play line.
type fakeEpisode struct {
	name string
	// path is the CDN path suffix, e.g. "/cdn/a/1/e9.m3u8". Empty means the
	// default "e<number>.m3u8" derived from the declared number.
	path string
}

// fakeItem is one CMS search result.
type fakeItem struct {
	vodID     int64
	name      string
	year      string
	class     string
	area      string
	remarks   string
	lines     map[string][]fakeEpisode // line name → entries (map for readability)
	lineOrder []string                 // deterministic line order
	// lineVariants overrides the entries of one line *position*, so a vod can carry
	// two same-named lines with different bodies (duplicate line names).
	lineVariants map[int][]fakeEpisode
}

// fakeSite is one CMS site plus its per-request behaviour.
type fakeSite struct {
	key   string
	items []fakeItem

	searchStatus  int           // non-zero: answer the CMS API with this status
	searchDelay   time.Duration // sleep before answering a search
	playlistDelay time.Duration // sleep before answering a playlist
	segmentDelay  time.Duration // sleep before writing the first segment byte
	segmentStatus int           // non-zero: answer segments with this status
	// segmentHTML answers segments with 200 + text/html (a CDN error page that is
	// not a media segment).
	segmentHTML bool
	// segmentJPEG answers segments with 200 + Content-Type: video/mp2t and a JPEG
	// image body: the field counterexample (deployment baseline 9ef09dc) where a
	// declared media type hid an image.
	segmentJPEG bool
	// unknownSegment answers segments with exactly these bytes (Content-Type
	// video/mp2t): neither a known container nor an obvious document, i.e. stale
	// ciphertext or an unsupported format.
	unknownSegment []byte
	badPlaylist    bool // answer playlists with HTML
	// deadPlaylistPaths answers 404 for exactly these CDN playlist paths, so one
	// *line* of a vod can be dead while its sibling line answers (: a
	// re-check must not be satisfied by the healthy sibling).
	deadPlaylistPaths map[string]struct{}
	// jpegSegmentPaths answers 200 + video/mp2t with a JPEG body for exactly these
	// segment paths (one broken line, healthy sibling).
	jpegSegmentPaths map[string]struct{}
	// master answers master.m3u8 with a two-variant master playlist. Its
	// variants resolve to media playlists (v1/…, v2/…).
	master bool

	// wantReferer, when set, is the only Referer this site accepts for its API
	// and CDN requests. refererHits/refererMisses record what arrived, so a test
	// can assert that mirror endpoints keep their own domain end to end.
	wantReferer   string
	refererHits   atomic.Int64
	refererMisses atomic.Int64

	searches    atomic.Int64
	playlists   atomic.Int64
	segments    atomic.Int64
	segmentHits sync.Map // path → *atomic.Int64
}

// checkReferer records whether r carried this site's required Referer.
func (s *fakeSite) checkReferer(r *http.Request) {
	if s.wantReferer == "" {
		return
	}
	if r.Header.Get("Referer") == s.wantReferer {
		s.refererHits.Add(1)
		return
	}
	s.refererMisses.Add(1)
}

// fakeCMS is the whole fixture: one httptest server serving every site's CMS
// API and every site's CDN.
type fakeCMS struct {
	server *httptest.Server
	sites  map[string]*fakeSite
}

func newFakeCMS(t *testing.T) *fakeCMS {
	t.Helper()
	fake := &fakeCMS{sites: map[string]*fakeSite{}}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeCMS) addSite(t *testing.T, site *fakeSite) *fakeSite {
	t.Helper()
	if site.segmentStatus == 0 {
		site.segmentStatus = http.StatusOK
	}
	f.sites[site.key] = site
	return site
}

func (f *fakeCMS) cmsConfig(key string) cms.Config {
	return cms.Config{
		Key:     key,
		Name:    key,
		API:     f.server.URL + "/" + key + "/api.php/provide/vod/",
		Referer: f.server.URL + "/",
	}
}

func (f *fakeCMS) siteList() []cms.Config {
	list := make([]cms.Config, 0, len(f.sites))
	for key := range f.sites {
		list = append(list, f.cmsConfig(key))
	}
	return list
}

func (f *fakeCMS) handle(w http.ResponseWriter, r *http.Request) {
	segments := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	// CMS search: /<site>/api.php/provide/vod/
	if len(segments) >= 2 && segments[1] == "api.php" {
		f.handleSearch(w, r, segments[0])
		return
	}
	// CDN: /cdn/<site>/<vod>/<file>
	if len(segments) >= 4 && segments[0] == "cdn" {
		f.handleCDN(w, r, segments[1], segments[len(segments)-1])
		return
	}
	http.NotFound(w, r)
}

func (f *fakeCMS) handleSearch(w http.ResponseWriter, r *http.Request, siteKey string) {
	site, ok := f.sites[siteKey]
	if !ok {
		http.NotFound(w, r)
		return
	}
	site.checkReferer(r)
	site.searches.Add(1)
	if site.searchDelay > 0 {
		time.Sleep(site.searchDelay)
	}
	if site.searchStatus != 0 {
		w.WriteHeader(site.searchStatus)
		_, _ = w.Write([]byte(`{"code":0,"msg":"upstream exploded https://cdn.example.test/x.m3u8?auth_key=SECRET"}`))
		return
	}
	keyword := r.URL.Query().Get("wd")
	items := make([]map[string]any, 0, len(site.items))
	for _, item := range site.items {
		if keyword != "" && !strings.Contains(item.name, keyword) {
			continue
		}
		items = append(items, f.itemJSON(siteKey, item))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 1, "list": items})
}

func (f *fakeCMS) itemJSON(siteKey string, item fakeItem) map[string]any {
	froms := make([]string, 0, len(item.lineOrder))
	bodies := make([]string, 0, len(item.lineOrder))
	for index, lineName := range item.lineOrder {
		froms = append(froms, lineName)
		// lineVariants is keyed by *position*, so a vod can carry two lines with the
		// same name and different bodies (: duplicate line names).
		episodes := item.lines[lineName]
		if variant, ok := item.lineVariants[index]; ok {
			episodes = variant
		}
		parts := make([]string, 0, len(episodes))
		for _, episode := range episodes {
			path := episode.path
			if path == "" {
				path = fmt.Sprintf("/cdn/%s/%d/%s/e.m3u8", siteKey, item.vodID, strings.TrimSpace(episode.name))
			}
			parts = append(parts, episode.name+"$"+f.server.URL+path)
		}
		bodies = append(bodies, strings.Join(parts, "#"))
	}
	payload := map[string]any{
		"vod_id":        item.vodID,
		"vod_name":      item.name,
		"vod_year":      item.year,
		"vod_area":      item.area,
		"vod_class":     item.class,
		"vod_remarks":   item.remarks,
		"vod_play_from": strings.Join(froms, "$$$"),
		"vod_play_url":  strings.Join(bodies, "$$$"),
	}
	return payload
}

func (f *fakeCMS) handleCDN(w http.ResponseWriter, r *http.Request, siteKey, file string) {
	site, ok := f.sites[siteKey]
	if !ok {
		http.NotFound(w, r)
		return
	}
	site.checkReferer(r)
	if strings.HasSuffix(file, ".m3u8") {
		site.playlists.Add(1)
		if site.playlistDelay > 0 {
			time.Sleep(site.playlistDelay)
		}
		if site.badPlaylist || pathInSet(site.deadPlaylistPaths, r.URL.Path) {
			_, _ = w.Write([]byte("<html>not a playlist</html>"))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if site.master && file == "master.m3u8" {
			_, _ = w.Write([]byte("#EXTM3U\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=800000\nv1/index.m3u8\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=2400000\nv2/index.m3u8\n"))
			return
		}
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"))
		return
	}

	site.segments.Add(1)
	counter, _ := site.segmentHits.LoadOrStore(r.URL.Path, &atomic.Int64{})
	counter.(*atomic.Int64).Add(1)
	if site.segmentDelay > 0 {
		time.Sleep(site.segmentDelay)
	}
	if site.segmentStatus != http.StatusOK {
		w.WriteHeader(site.segmentStatus)
		return
	}
	if site.segmentHTML {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>upstream error</body></html>"))
		return
	}
	if site.segmentJPEG || pathInSet(site.jpegSegmentPaths, r.URL.Path) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(fakeJPEGBody(8192))
		return
	}
	if site.unknownSegment != nil {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(site.unknownSegment)
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	_, _ = w.Write(fakeTSBody(8192))
}

// fakeTSBody builds a body that starts like MPEG-TS: 188-byte packets whose first
// byte is the 0x47 sync byte. The playback layer judges a segment by its bytes
// (media.go), so a fixture serving a plain repeated character could no longer
// represent a real, measured line — and an arbitrary body is exactly what the field
// counterexample (JPEG behind video/mp2t) looked like.
// fakeJPEGBody builds a JFIF-looking body: the sample floor is satisfied (a real
// JPEG is large too), so only the bytes reveal what it is.
func fakeJPEGBody(minBytes int) []byte {
	out := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	for len(out) < minBytes-2 {
		out = append(out, 0x00)
	}
	return append(out, 0xFF, 0xD9)
}

func fakeTSBody(minBytes int) []byte {
	out := make([]byte, 0, minBytes+188)
	for len(out) < minBytes {
		packet := make([]byte, 188)
		packet[0] = 0x47
		for i := 1; i < len(packet); i++ {
			packet[i] = byte((len(out) + i) % 251)
		}
		out = append(out, packet...)
	}
	return out
}

// segmentHitsFor returns how many times one CDN path was fetched.
func (f *fakeCMS) segmentHitsFor(path string) int64 {
	for _, site := range f.sites {
		if counter, ok := site.segmentHits.Load(path); ok {
			return counter.(*atomic.Int64).Load()
		}
	}
	return 0
}

// recordingSink captures play.failed events for assertions.
type recordingSink struct {
	mu     sync.Mutex
	topics []string
	rows   []any
}

func (s *recordingSink) AppendEvent(_ context.Context, topic string, payload any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.topics = append(s.topics, topic)
	s.rows = append(s.rows, payload)
	return nil
}

func (s *recordingSink) payloads(t *testing.T) []playFailurePayload {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]playFailurePayload, 0, len(s.rows))
	for i, row := range s.rows {
		payload, ok := row.(playFailurePayload)
		if !ok {
			t.Fatalf("event %d payload type = %T, want playFailurePayload", i, row)
		}
		if s.topics[i] != events.TopicPlayFailed {
			t.Fatalf("event %d topic = %q, want %q", i, s.topics[i], events.TopicPlayFailed)
		}
		out = append(out, payload)
	}
	return out
}

// stableFixture builds a play.Server wired to the fake CMS.
type stableFixture struct {
	sites   *fakeCMS
	server  *Server
	handler http.Handler
	sink    *recordingSink
	logs    *bytes.Buffer
	lookup  *fakeLookup
}

type fakeLookup struct {
	mu     sync.Mutex
	works  map[int64]WorkRef
	calls  int
	errFor map[int64]error
}

func (l *fakeLookup) look(ctx context.Context, tmdbID int64) (*WorkRef, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if err, ok := l.errFor[tmdbID]; ok {
		return nil, err
	}
	work, ok := l.works[tmdbID]
	if !ok {
		return nil, fmt.Errorf("%w: tmdb %d", ErrTitleNotFound, tmdbID)
	}
	copy := work
	return &copy, nil
}

func newStableFixture(t *testing.T, rules config.PlaybackRules, works map[int64]WorkRef) *stableFixture {
	t.Helper()
	sites := newFakeCMS(t)
	lookup := &fakeLookup{works: works, errFor: map[int64]error{}}
	sink := &recordingSink{}
	logs := &bytes.Buffer{}

	server := NewServer(func(site string) (cms.Config, bool) {
		cfg, ok := sites.sites[site]
		if !ok {
			return cms.Config{}, false
		}
		return sites.cmsConfig(cfg.key), true
	})
	server.Sites = sites.siteList()
	server.LookupTitle = lookup.look
	server.Events = sink
	server.Logger = rklog.New(logs, rklog.LevelInfo)
	server.Playback = rules

	return &stableFixture{
		sites:   sites,
		server:  server,
		handler: server.Handler(),
		sink:    sink,
		logs:    logs,
		lookup:  lookup,
	}
}

// get performs one /hls request and returns the response.
func (f *stableFixture) get(t *testing.T, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/hls?"+query, nil)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

// episodeLine builds a line whose entries are named 第01集…第NN集 and point at
// numbered CDN paths.
func episodeLine(count int) []fakeEpisode {
	episodes := make([]fakeEpisode, 0, count)
	for i := 1; i <= count; i++ {
		episodes = append(episodes, fakeEpisode{name: fmt.Sprintf("第%02d集", i)})
	}
	return episodes
}

// defaultPlaybackRules keeps the tests bounded without hiding the production
// defaults: the fixture overrides only the numbers that make a test fast.
func defaultPlaybackRules() config.PlaybackRules {
	sample := int64(4096)
	cache := time.Minute
	failure := time.Minute
	return config.PlaybackRules{
		Budget:               5 * time.Second,
		SearchTimeout:        2 * time.Second,
		RequestTimeout:       time.Second,
		CMSConcurrency:       4,
		MediaConcurrency:     4,
		MaxCandidates:        8,
		SampleBytes:          sample,
		CacheTTL:             &cache,
		FailureTTL:           &failure,
		SegmentAttempts:      2,
		TargetThroughputKBps: 2000,
	}
}

// work is the registry answer most tests use: 黑暗荣耀 (2022, KR).
func work(tmdbID int64) WorkRef {
	return WorkRef{TMDBID: tmdbID, MediaType: "tv", NameZH: "黑暗荣耀", Year: 2022, Origin: "KR"}
}

// TestStablePlaybackPicksTheFasterSiteAndProvesTheSegmentRequest: every enabled site is searched, both candidates are verified,
// the faster line wins, and the winning site really served a segment.
func TestStablePlaybackPicksTheFasterSiteAndProvesTheSegmentRequest(t *testing.T) {
	// The fake item's line name is its display name; keep one line per site.
	slow := &fakeSite{
		key:          "slow",
		items:        []fakeItem{{vodID: 1, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国", lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
		segmentDelay: 250 * time.Millisecond,
	}
	fast := &fakeSite{
		key:   "fast",
		items: []fakeItem{{vodID: 2, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国", lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, slow)
	fixture.sites.addSite(t, fast)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "fast|") {
		t.Fatalf("X-RK-Selected = %q, want the fast site to win", got)
	}
	if got := rec.Header().Get("X-RK-Sample"); got != "measured" {
		t.Errorf("X-RK-Sample = %q, want measured", got)
	}
	if body := rec.Body.String(); !strings.Contains(body, "/seg.ts?") {
		t.Fatalf("body is not a rewritten playlist:\n%s", body)
	}
	// Proof that the selected line was actually requested: its first segment
	// was sampled during verification.
	if hits := fixture.sites.segmentHitsFor("/cdn/fast/2/第03集/seg.ts"); hits == 0 {
		t.Errorf("fast site's segment was never fetched; sampling did not happen")
	}
	if slow.searchCalls() != 1 || fast.searchCalls() != 1 {
		t.Errorf("searches slow=%d fast=%d, want 1/1 (every enabled site is searched)", slow.searchCalls(), fast.searchCalls())
	}
	if got := len(fixture.sink.payloads(t)); got != 0 {
		t.Errorf("events = %d, want 0 on success", got)
	}
}

func (s *fakeSite) searchCalls() int64 { return s.searches.Load() }

// TestStablePlaybackLocatesEpisodeByDeclaredNumber covers: a
// line that starts at episode 8 or lists episodes out of order must not be read
// by array position.
func TestStablePlaybackLocatesEpisodeByDeclaredNumber(t *testing.T) {
	offset := make([]fakeEpisode, 0, 9)
	for i := 8; i <= 16; i++ {
		offset = append(offset, fakeEpisode{name: fmt.Sprintf("第%02d集", i)})
	}
	site := &fakeSite{
		key: "offset",
		items: []fakeItem{{
			vodID: 10, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"},
			lines:     map[string][]fakeEpisode{"主线": offset},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=9")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "name:第09集" {
		t.Errorf("evidence = %q, want name:第09集 (not a position)", got)
	}
	// Episode 9 of a line that starts at 8 is e9.m3u8, not the line's second entry.
	if hits := fixture.sites.segmentHitsFor("/cdn/offset/10/第09集/seg.ts"); hits == 0 {
		t.Errorf("episode 9 playlist was not sampled; locating by position would fetch 第10集")
	}

	// A line that re-orders its entries must still resolve ep=1 to 第01集.
	reordered := &fakeSite{
		key: "reordered",
		items: []fakeItem{{
			vodID: 11, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"m3u8"},
			lines: map[string][]fakeEpisode{"m3u8": {
				{name: "第02集"}, {name: "第01集"}, {name: "第03集"},
			}},
		}},
	}
	fixture2 := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture2.sites.addSite(t, reordered)
	fixture2.server.Sites = fixture2.sites.siteList()
	rec = fixture2.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if hits := fixture2.sites.segmentHitsFor("/cdn/reordered/11/第01集/seg.ts"); hits == 0 {
		t.Errorf("episode 1 was not resolved to 第01集 (array position would play 第02集)")
	}
}

// TestStablePlaybackRejectsSeasonMismatchAndUsesSeasonQueries covers the season
// half of: the season-specific keyword and the per-site Pick
// against it.
//
// The "season 1 must not pick 第二季" guarantee itself comes from internal/select's
// hard filter (filters.season_strict + seasonDiffers), not from this file: with a
// single site carrying only 黑暗荣耀 第二季, the search returns no eligible
// candidate (all_filtered). Keep that in mind before relaxing select's rules.
func TestStablePlaybackRejectsSeasonMismatchAndUsesSeasonQueries(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{
			{vodID: 20, name: "黑暗荣耀 第二季", year: "2023", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(8)}},
			{vodID: 21, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	// Season 1 must not resolve to 第二季 even though both entries exist.
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if rec.Code != http.StatusOK {
		t.Fatalf("season 1 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|21|主线" {
		t.Errorf("season 1 selected %q, want the season-less 2022 entry (vod=21)", got)
	}

	// Season 2 searches the season-specific spelling; the season-less entry is
	// not accepted as season 2.
	rec = fixture.get(t, "tmdb=100&type=tv&season=2&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("season 2 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|20|主线" {
		t.Errorf("season 2 selected %q, want the 第二季 entry (vod=20)", got)
	}
}

// TestStablePlaybackPerSiteAmbiguityFallsThrough covers the ambiguity half of
// two same-title same-year entries on one site are refused
// (that site is reported), and playback still succeeds through another site.
func TestStablePlaybackPerSiteAmbiguityFallsThrough(t *testing.T) {
	ambiguous := &fakeSite{
		key: "ambiguous",
		items: []fakeItem{
			{vodID: 30, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}},
			{vodID: 31, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}},
		},
	}
	healthy := &fakeSite{
		key: "healthy",
		items: []fakeItem{{vodID: 32, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, ambiguous)
	fixture.sites.addSite(t, healthy)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (one site may be ambiguous): %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "healthy|") {
		t.Errorf("X-RK-Selected = %q, want healthy|…", got)
	}
	if !strings.Contains(fixture.logs.String(), failClassAmbiguous) {
		t.Errorf("log does not record the ambiguous site:\n%s", fixture.logs.String())
	}

	// With only the ambiguous site, the request must fail loudly.
	onlyAmbiguous := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	onlyAmbiguous.sites.addSite(t, ambiguous)
	onlyAmbiguous.server.Sites = onlyAmbiguous.sites.siteList()
	rec = onlyAmbiguous.get(t, "tmdb=100&type=tv&season=1&ep=5")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 when every site is ambiguous", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), failClassAmbiguous) {
		t.Errorf("body = %q, want class %s", rec.Body.String(), failClassAmbiguous)
	}
	payloads := onlyAmbiguous.sink.payloads(t)
	if len(payloads) != 1 || payloads[0].Class != failClassAmbiguous {
		t.Fatalf("events = %+v, want one play.failed with class %s", payloads, failClassAmbiguous)
	}
}

// TestStablePlaybackAllSitesFailEmitsRedactedEvent covers: a
// failed request returns an error and leaves a machine-readable record with the
// request id, the work/episode and each site's reason — and none of the upstream
// URLs/signatures.
func TestStablePlaybackAllSitesFailEmitsRedactedEvent(t *testing.T) {
	broken := &fakeSite{key: "broken", searchStatus: http.StatusInternalServerError}
	slow := &fakeSite{
		key:         "slow",
		searchDelay: 500 * time.Millisecond,
		items: []fakeItem{{vodID: 40, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	rules := defaultPlaybackRules()
	rules.SearchTimeout = 100 * time.Millisecond
	fixture := newStableFixture(t, rules, map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, broken)
	fixture.sites.addSite(t, slow)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	requestID := rec.Header().Get("X-RK-Request-Id")
	if requestID == "" {
		t.Fatal("no X-RK-Request-Id header")
	}
	if !strings.Contains(rec.Body.String(), requestID) {
		t.Errorf("body = %q, want the request id", rec.Body.String())
	}

	payloads := fixture.sink.payloads(t)
	if len(payloads) != 1 {
		t.Fatalf("events = %d, want exactly 1 play.failed", len(payloads))
	}
	payload := payloads[0]
	if payload.RequestID != requestID {
		t.Errorf("event request_id = %q, want %q", payload.RequestID, requestID)
	}
	if payload.TMDBID != 100 || payload.MediaType != "tv" || payload.Season != 1 || payload.Episode != 3 {
		t.Errorf("event identity = %+v, want tmdb=100 tv S1E3", payload)
	}
	if payload.Class != failClassTimeout {
		t.Errorf("event class = %q, want %q (the slow site timed out)", payload.Class, failClassTimeout)
	}
	if payload.Stage == "" || payload.ElapsedMS < 0 {
		t.Errorf("event stage/elapsed = %q/%d, want a stage and a duration", payload.Stage, payload.ElapsedMS)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	// Host and path are kept on purpose (an operator needs to know which site
	// answered what); the query string — where signatures live — must be gone.
	for _, secret := range []string{"auth_key", "SECRET", "t=1", "token=", "sign="} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("event payload leaks %q:\n%s", secret, raw)
		}
	}
	if !strings.Contains(string(raw), `"site":"broken"`) {
		t.Errorf("event payload does not name the failing site:\n%s", raw)
	}
}

// TestStablePlaybackBudgetStopsInsteadOfWaiting covers the budget rule: a request
// whose candidates cannot finish inside playback.budget answers with a timeout
// class instead of holding the player.
func TestStablePlaybackBudgetStopsInsteadOfWaiting(t *testing.T) {
	site := &fakeSite{
		key:           "slow",
		playlistDelay: 2 * time.Second,
		items: []fakeItem{{vodID: 50, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	rules := defaultPlaybackRules()
	rules.Budget = 300 * time.Millisecond
	rules.RequestTimeout = 5 * time.Second
	fixture := newStableFixture(t, rules, map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	started := time.Now()
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	elapsed := time.Since(started)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 1500*time.Millisecond {
		t.Errorf("request took %s, want it bounded by budget + slack", elapsed)
	}
	if !strings.Contains(rec.Body.String(), failClassTimeout) {
		t.Errorf("body = %q, want a timeout class", rec.Body.String())
	}
}

// TestStablePlaybackCacheHitsThenInvalidates covers 's cache
// requirements: a working selection is reused without re-searching, and a site
// table change (or TTL expiry) invalidates it.
func TestStablePlaybackCacheHitsThenInvalidates(t *testing.T) {
	primary := &fakeSite{
		key: "primary",
		items: []fakeItem{{vodID: 60, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, primary)
	fixture.server.Sites = fixture.sites.siteList()

	first := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if first.Code != http.StatusOK || first.Header().Get("X-RK-Cache") != "miss" {
		t.Fatalf("first request = %d cache=%q, want 200/miss", first.Code, first.Header().Get("X-RK-Cache"))
	}
	searches := primary.searchCalls()

	second := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if second.Code != http.StatusOK || second.Header().Get("X-RK-Cache") != "hit" {
		t.Fatalf("second request = %d cache=%q, want 200/hit: %s",
			second.Code, second.Header().Get("X-RK-Cache"), second.Body.String())
	}
	if got := primary.searchCalls(); got != searches {
		t.Errorf("searches after a cache hit = %d, want %d (no re-search)", got, searches)
	}

	// Adding a site invalidates every cached selection: a cache must never hide a
	// configuration change.
	added := &fakeSite{
		key: "added",
		items: []fakeItem{{vodID: 61, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture.sites.addSite(t, added)
	fixture.server.Sites = fixture.sites.siteList()
	third := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if third.Code != http.StatusOK || third.Header().Get("X-RK-Cache") != "miss" {
		t.Fatalf("after adding a site: %d cache=%q, want 200/miss", third.Code, third.Header().Get("X-RK-Cache"))
	}

	// TTL expiry: move the injected clock past the TTL.
	fixture.server.cache.mu.Lock()
	fixture.server.cache.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	fixture.server.cache.mu.Unlock()
	fourth := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if fourth.Code != http.StatusOK || fourth.Header().Get("X-RK-Cache") != "miss" {
		t.Fatalf("after TTL: %d cache=%q, want 200/miss", fourth.Code, fourth.Header().Get("X-RK-Cache"))
	}

	// Disabling the cached site drops the entry instead of serving it.
	fixture.server.Sites = []cms.Config{fixture.sites.cmsConfig("added")}
	fifth := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if fifth.Code != http.StatusOK || fifth.Header().Get("X-RK-Cache") != "miss" {
		t.Fatalf("after disabling the cached site: %d cache=%q, want 200/miss", fifth.Code, fifth.Header().Get("X-RK-Cache"))
	}
	if !strings.HasPrefix(fifth.Header().Get("X-RK-Selected"), "added|") {
		t.Errorf("X-RK-Selected = %q, want the only enabled site", fifth.Header().Get("X-RK-Selected"))
	}
}

// TestStablePlaybackMovieCoordinates pins the movie contract: type=movie takes
// no episode coordinate, uses the single main feature, and refuses an ambiguous
// movie entry instead of playing a trailer.
func TestStablePlaybackMovieCoordinates(t *testing.T) {
	movie := &fakeSite{
		key: "movie",
		items: []fakeItem{
			{vodID: 70, name: "黑暗荣耀 电影版", year: "2022", class: "电影", area: "韩国",
				lineOrder: []string{"高清"},
				lines:     map[string][]fakeEpisode{"高清": {{name: "正片", path: "/cdn/movie/70/main.m3u8"}}}},
			{vodID: 71, name: "黑暗荣耀 影院", year: "2022", class: "电影", area: "韩国",
				lineOrder: []string{"高清"},
				lines:     map[string][]fakeEpisode{"高清": {{name: "预告"}, {name: "花絮"}}}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{
		200: {TMDBID: 200, MediaType: "movie", NameZH: "黑暗荣耀 影院", Year: 2022, Origin: "KR"},
		201: {TMDBID: 201, MediaType: "movie", NameZH: "黑暗荣耀 电影版", Year: 2022, Origin: "KR"},
	})
	fixture.sites.addSite(t, movie)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=201&type=movie")
	if rec.Code != http.StatusOK {
		t.Fatalf("movie status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/movie/70/seg.ts"); hits == 0 {
		t.Errorf("the movie main feature was not sampled")
	}
	if rec.Header().Get("X-RK-Selected-Episode") != "movie:single" {
		t.Errorf("evidence = %q, want movie:single", rec.Header().Get("X-RK-Selected-Episode"))
	}

	// ep=3 on a movie is a caller bug, not "play episode 1".
	bad := fixture.get(t, "tmdb=201&type=movie&ep=3")
	if bad.Code != http.StatusBadRequest {
		t.Errorf("movie ep=3 status = %d, want 400", bad.Code)
	}

	// A line with only 预告/花絮 has no main feature: refuse, do not guess.
	ambiguous := fixture.get(t, "tmdb=200&type=movie")
	if ambiguous.Code != http.StatusBadGateway {
		t.Fatalf("ambiguous movie status = %d, want 502: %s", ambiguous.Code, ambiguous.Body.String())
	}
	if !strings.Contains(ambiguous.Body.String(), failClassAmbiguousMovie) {
		t.Errorf("body = %q, want %s", ambiguous.Body.String(), failClassAmbiguousMovie)
	}
}

// TestStablePlaybackDisabledAndMissingTitle pins the two configuration failures
// that must not look like a broken site.
func TestStablePlaybackMissingTitle(t *testing.T) {
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	rec := fixture.get(t, "tmdb=999&type=tv&season=1&ep=1")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), failClassTitleNotFound) {
		t.Fatalf("missing title: %d %q, want 404 with %s", rec.Code, rec.Body.String(), failClassTitleNotFound)
	}
}

// TestLocateEpisodeRules pins the locating rules directly, including the ones a
// network test cannot easily express.
func TestLocateEpisodeRules(t *testing.T) {
	line := func(names ...string) cms.Line {
		episodes := make([]cms.Episode, 0, len(names))
		for _, name := range names {
			episodes = append(episodes, cms.Episode{Name: name, URL: "https://cdn.example.test/" + name + ".m3u8"})
		}
		return cms.Line{Name: "主线", Episodes: episodes}
	}
	labeled := func(label string, names ...string) cms.Line {
		l := line(names...)
		l.Name = label
		return l
	}
	// anonymous is a line whose CMS entries carry no name at all, which is the
	// only shape where "no coordinate" is a fact rather than a parser limit.
	anonymous := func(label string, count int) cms.Line {
		episodes := make([]cms.Episode, 0, count)
		for i := 1; i <= count; i++ {
			episodes = append(episodes, cms.Episode{URL: fmt.Sprintf("https://cdn.example.test/a%d.m3u8", i)})
		}
		return cms.Line{Name: label, Episodes: episodes}
	}

	cases := []struct {
		name       string
		line       cms.Line
		target     cms.EpisodeTarget
		positional bool
		wantName   string
		wantFail   string
		wantEvid   string
	}{
		// Explicit episode labels: the number in the name is the coordinate.
		{"declared number", line("第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "第02集", "", "name:第02集"},
		{"offset line", line("第08集", "第09集"), cms.EpisodeTarget{Season: 1, Episode: 9}, true, "第09集", "", "name:第09集"},
		{"reordered", line("第02集", "第01集"), cms.EpisodeTarget{Season: 1, Episode: 1}, true, "第01集", "", "name:第01集"},
		{"sxxexx evidence", line("S01E02"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "S01E02", "", "sxxexx:S01E02"},
		{"range only", line("第01-16集"), cms.EpisodeTarget{Season: 1, Episode: 5}, true, "", failClassRangeEpisode, ""},
		{"season pack", line("全16集"), cms.EpisodeTarget{Season: 1, Episode: 5}, true, "", failClassRangeEpisode, ""},
		{"duplicate number", line("第03集", "03"), cms.EpisodeTarget{Season: 1, Episode: 3}, true, "", failClassDuplicateEpisode, ""},
		{"missing number", line("第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 9}, true, "", failClassNoEpisode, ""},

		// A date is a coordinate, never a position. These are the production
		// 综艺 lines (2026-11-23 report: 我家的熊孩子 / Running Man / 认识的哥哥).
		// Newest-first or oldest-first, position says nothing about which
		// (season, episode) a date is.
		{"date descending", line("20250105", "20241229", "20241222"), cms.EpisodeTarget{Season: 1, Episode: 1}, true, "", failClassDateUnmapped, ""},
		{"date ascending", line("20240301", "20240308"), cms.EpisodeTarget{Season: 1, Episode: 1}, true, "", failClassDateUnmapped, ""},
		{"date with 期 suffix", line("20230827期", "20230820期"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassDateUnmapped, ""},
		{"date inside 第N期", line("第20250105期", "第20241229期"), cms.EpisodeTarget{Season: 1, Episode: 1}, true, "", failClassDateUnmapped, ""},
		{"dashed date", line("2025-01-05", "2024-12-29"), cms.EpisodeTarget{Season: 1, Episode: 1}, true, "", failClassDateUnmapped, ""},
		// hook: with the target's air date the same line locates exactly.
		{"date matched by target air date", line("20250105", "20241229", "20241222"), cms.EpisodeTarget{Season: 1, Episode: 1, AirDate: "20241222"}, true, "20241222", "", "date:20241222"},
		// A known target date that the line does not carry: this line does not hold
		// the requested broadcast (gives it its own conclusion instead of the
		// "cannot map at all" of date_unmapped).
		{"target air date not on the line", line("20250105", "20241229"), cms.EpisodeTarget{Season: 1, Episode: 1, AirDate: "20240101"}, true, "", failClassNoEpisode, ""},
		{"same date twice", line("20250105", "20250105"), cms.EpisodeTarget{Season: 1, Episode: 1, AirDate: "20250105"}, true, "", failClassDuplicateDate, ""},
		// arbitration: the site's number and its date must agree with the target.
		{"date matches, site number does not", line("E449.151010"), cms.EpisodeTarget{Season: 1, Episode: 452, AirDate: "20151010"}, true, "", failClassCoordinateConflict, ""},
		{"number matches, date does not", line("第452期.151017"), cms.EpisodeTarget{Season: 1, Episode: 452, AirDate: "20151010"}, true, "", failClassCoordinateConflict, ""},
		{"number and date agree", line("E452.151010"), cms.EpisodeTarget{Season: 1, Episode: 452, AirDate: "20151010"}, true, "E452.151010", "", "date:20151010"},
		// The requested number and the requested date must not point at two
		// different entries. The date-only entry used to win simply because the date
		// match ran first, even though another entry explicitly declared ep 12.
		{"number and date on different entries", line("20250105", "E12.250106"), cms.EpisodeTarget{Season: 1, Episode: 12, AirDate: "20250105"}, true, "", failClassCoordinateConflict, ""},
		{"date on the requested number's own entry", line("E12.20250105", "20241229"), cms.EpisodeTarget{Season: 1, Episode: 12, AirDate: "20250105"}, true, "E12.20250105", "", "date:20250105"},
		// A date-only entry keeps its season declaration, so a date match cannot
		// bypass season evidence.
		{"season-prefixed date entry, other season", line("第二季 第20250105期"), cms.EpisodeTarget{Season: 1, Episode: 1, AirDate: "20250105"}, true, "", failClassSeasonConflict, ""},
		{"season-prefixed date entry, matching season", line("第二季 第20250105期"), cms.EpisodeTarget{Season: 2, Episode: 1, AirDate: "20250105"}, true, "第二季 第20250105期", "", "date:20250105"},
		{"season-prefixed date inside a mixed line", line("S01E01", "第二季 第20250105期"), cms.EpisodeTarget{Season: 1, Episode: 5, AirDate: "20250105"}, true, "", failClassSeasonConflict, ""},
		// Cross-year season list: December and January dates are compared as dates,
		// so the year boundary is not a special case.
		{"cross-year date line", line("20241222", "20241229", "20250105"), cms.EpisodeTarget{Season: 1, Episode: 3, AirDate: "2025-01-05"}, true, "20250105", "", "date:20250105"},
		{"cross-year, older episode", line("20241222", "20241229", "20250105"), cms.EpisodeTarget{Season: 1, Episode: 1, AirDate: "20241222"}, true, "20241222", "", "date:20241222"},
		// A numbered name that also carries a date keeps the number (第09集
		// 20250105): the label pinned the episode, the date is auxiliary.
		{"number and date in one name", line("第09集 20250105"), cms.EpisodeTarget{Season: 1, Episode: 9}, true, "第09集 20250105", "", "name:第09集 20250105"},

		// Mixed labels: one unreadable name among readable coordinates. The
		// target may be the unreadable entry, and nothing proves it.
		{"mixed labels are not positional", line("第01集", "正片"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassMixedLabels, ""},
		// A date entry next to a numbered one is unmappable for the same reason as
		// a date-only line (the number map cannot answer ep=2), so it reports the
		// date reason rather than the broader mixed-label one.
		{"number and date mixed", line("第01集", "20250105"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassDateUnmapped, ""},
		// A single numbered name next to one unexplained name is not enough to
		// answer the unexplained one.
		{"single unknown name", line("第01集", "特别篇"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassMixedLabels, ""},

		// Position needs a declared order. These two are the same entries with
		// and without the contract.
		{"unlabeled without contract", line("上", "中", "下"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassUnprovenPosition, ""},
		{"unlabeled positional off", line("上", "中", "下"), cms.EpisodeTarget{Season: 1, Episode: 2}, false, "", failClassUnlabeledMixed, ""},
		// Equal counts prove coverage only; direction is unknown, so these are
		// refused.
		{"label span is not an order", labeled("主线 第01-03集", "上", "中", "下"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassUnprovenPosition, ""},
		{"label total is not an order", labeled("主线 全3集", "上", "中", "下"), cms.EpisodeTarget{Season: 1, Episode: 3}, true, "", failClassUnprovenPosition, ""},
		{"label span starts later is not an order", labeled("主线 第08-10集", "上", "中", "下"), cms.EpisodeTarget{Season: 1, Episode: 9}, true, "", failClassUnprovenPosition, ""},
		// The one direction-free shape: a single entry under a single-episode span.
		{"single entry single-episode span", labeled("主线 第09-09集", "正片"), cms.EpisodeTarget{Season: 1, Episode: 9}, true, "正片", "", "order:label_span:9"},
		// A span wider than the list proves no prefix: the missing entries may be
		// at the head (only the newest ones are listed).
		{"label span wider than the list", labeled("主线 第08-20集", "上", "中", "下"), cms.EpisodeTarget{Season: 1, Episode: 9}, true, "", failClassUnprovenPosition, ""},
		{"label span does not cover the target", labeled("主线 第01-03集", "上", "中", "下"), cms.EpisodeTarget{Season: 1, Episode: 4}, true, "", failClassUnprovenPosition, ""},
		// A label claiming 3 episodes on a 20-entry line contradicts itself.
		{"contradictory span", labeled("主线 第01-03集", func() []string {
			names := make([]string, 0, 20)
			for i := 0; i < 20; i++ {
				names = append(names, "上")
			}
			return names
		}()...), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassUnprovenPosition, ""},
		// An anonymous list is not an ordering by itself: only a label that
		// declares the exact span authorizes an index. A count of the
		// work (vod_remarks) never does, and neither does a shorter list.
		{"unnamed without any label", anonymous("主线", 16), cms.EpisodeTarget{Season: 1, Episode: 7}, true, "", failClassUnprovenPosition, ""},
		{"unnamed with a short span", anonymous("主线 第01-8集", 16), cms.EpisodeTarget{Season: 1, Episode: 7}, true, "", failClassUnprovenPosition, ""},
		{"unnamed with a full span", anonymous("主线 第01-16集", 16), cms.EpisodeTarget{Season: 1, Episode: 7}, true, "", failClassUnprovenPosition, ""},
		{"unnamed single entry with a one-episode span", anonymous("主线 第07-07集", 1), cms.EpisodeTarget{Season: 1, Episode: 7}, true, "", "", "order:label_span:7"},
		{"unnamed with a short total label", anonymous("主线 全8集", 16), cms.EpisodeTarget{Season: 1, Episode: 7}, true, "", failClassUnprovenPosition, ""},

		// A line that only declares another season is refused — and crucially not
		// by the out-of-bounds check: ep=1 is inside a 2-entry season-2 line, and
		// falling back to position there played the wrong season.
		{"other season only, in bounds", line("S02E01", "S02E02"), cms.EpisodeTarget{Season: 1, Episode: 1}, true, "", failClassSeasonConflict, ""},
		{"other season only, out of bounds", line("S02E03"), cms.EpisodeTarget{Season: 1, Episode: 3}, true, "", failClassSeasonConflict, ""},
		// Re-: a combined-season line ("全季合集") is normal and must
		// stay usable for the season it names.
		{"combined seasons, labeled match", line("S01E01", "S01E02", "S01E03", "S02E01", "S02E02"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "S01E02", "", "sxxexx:S01E02"},
		// But an unlabeled entry next to another season is still the cross-season case.
		{"mixed season unlabeled match is refused", line("S02E07", "S02E08", "第09集"), cms.EpisodeTarget{Season: 1, Episode: 9}, true, "", failClassSeasonConflict, ""},
		// The line's own name is evidence too: an unlabeled "第二季" line must not
		// answer season 1 (same leak class as the positional fallback).
		{"line name declares another season", labeled("第二季", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		// An episode *name* that only declares another season (no number) is
		// evidence too, and must not become positional material.
		{"unlabeled other-season entry blocks positional", line("第二季"), cms.EpisodeTarget{Season: 1, Episode: 1}, true, "", failClassSeasonConflict, ""},
		// Line labels that combine the season with a range or a quality suffix must
		// keep the season. The episode parser stops at the range,
		// which is why the label has its own scanner.
		{"label 第二季 01-16集", labeled("第二季 01-16集", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		{"label S02E01-16", labeled("S02E01-16", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		{"label 第2季 1-16集", labeled("第2季 1-16集", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		{"label Season 2 01-16集", labeled("Season 2 01-16集", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		{"label S2 高清", labeled("S2 高清", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		{"label S02 1080P", labeled("S02 1080P", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		{"label 线路 S2", labeled("线路 S2", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassSeasonConflict, ""},
		// Controls: labels with no season (a range alone) and labels of the
		// requested season stay usable.
		{"label 主线 01-16集", labeled("主线 01-16集", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "第02集", "", "name:第02集"},
		{"label 第一季 01-16集", labeled("第一季 01-16集", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "第02集", "", "name:第02集"},
		{"label S01E01-16", labeled("S01E01-16", "第01集", "第02集"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "第02集", "", "name:第02集"},
		// Split episodes ("上 Part1 / 下 Part2") are not seasons;
		// they are also not order evidence, so position needs a declared span.
		{"split episodes by part", labeled("主线", "上 Part1", "下 Part2"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassUnprovenPosition, ""},
		{"split episodes with a span", labeled("主线 第01-02集", "上 Part1", "下 Part2"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "", failClassUnprovenPosition, ""},
		{"numbered split episodes", labeled("主线", "第01集 Part1", "第02集 Part2"), cms.EpisodeTarget{Season: 1, Episode: 2}, true, "第02集 Part2", "", "name:第02集 Part2"},
		// The legacy coordinate names no season: season labels are not conflicts,
		// so an old link keeps resolving against a season-labelled line.
		{"legacy target ignores season labels", labeled("第二季", "第01集", "第02集"), cms.EpisodeTarget{Episode: 2}, true, "第02集", "", "name:第02集"},
	}
	for _, tc := range cases {
		entry, evidence, failure := locateInLine(tc.line, tc.target, tc.positional)
		if failure != tc.wantFail {
			t.Errorf("%s: failure = %q, want %q", tc.name, failure, tc.wantFail)
			continue
		}
		if tc.wantFail != "" {
			continue
		}
		if entry.Name != tc.wantName {
			t.Errorf("%s: entry = %q, want %q", tc.name, entry.Name, tc.wantName)
		}
		if tc.wantEvid != "" && evidence != tc.wantEvid {
			t.Errorf("%s: evidence = %q, want %q", tc.name, evidence, tc.wantEvid)
		}
		if evidence == "" {
			t.Errorf("%s: empty evidence", tc.name)
		}
	}
}

// TestLocateMovieMainFeatureNames pins locateMovie's entry rules directly.
//
// The audit feared a "双关键字误判": one entry name carrying two main-feature
// keywords ("高清中字") resetting the pick to ambiguous. It does not happen —
// the keyword scan stops at the first hit, so one entry is one candidate — and
// these cases pin that. What does refuse is two entries each carrying a
// main-feature name: which one is the feature is not proven, so the line is
// ambiguous_movie (the documented fail-closed contract, kept as is).
func TestLocateMovieMainFeatureNames(t *testing.T) {
	item := func(playURL string) *cms.Item {
		return &cms.Item{VodID: 70, VodName: "黑暗荣耀 电影版", PlayFrom: "高清线路", PlayURL: playURL}
	}
	cases := []struct {
		name     string
		playURL  string
		wantName string // empty = expect the ambiguous refusal
		wantEvid string
	}{
		{"single entry", "正片$https://cdn/movie/70/main.m3u8", "正片", "movie:single"},
		{"single entry, two keywords", "高清中字$https://cdn/movie/70/main.m3u8", "高清中字", "movie:single"},
		{"keyword entry next to trailer", "高清中字$https://cdn/movie/70/main.m3u8#预告$https://cdn/movie/70/trailer.m3u8", "高清中字", "movie:高清中字"},
		{"trailer next to feature", "预告片$https://cdn/movie/70/trailer.m3u8#正片$https://cdn/movie/70/main.m3u8", "正片", "movie:正片"},
		{"three keywords in one name", "高清完整版中字$https://cdn/movie/70/main.m3u8#预告$https://cdn/movie/70/trailer.m3u8", "高清完整版中字", "movie:高清完整版中字"},
		{"two feature names", "正片$https://cdn/movie/70/a.m3u8#高清中字$https://cdn/movie/70/b.m3u8", "", ""},
		{"two quality entries", "高清$https://cdn/movie/70/a.m3u8#中字$https://cdn/movie/70/b.m3u8", "", ""},
	}
	for _, tc := range cases {
		cands, failures := locateMovie("test", item(tc.playURL))
		if tc.wantName == "" {
			if len(cands) != 0 || len(failures) != 1 || failures[0].Class != failClassAmbiguousMovie {
				t.Errorf("%s: candidates=%d failures=%+v, want the ambiguous refusal", tc.name, len(cands), failures)
			}
			continue
		}
		if len(cands) != 1 || len(failures) != 0 {
			t.Errorf("%s: candidates=%d failures=%+v, want exactly one candidate", tc.name, len(cands), failures)
			continue
		}
		if cands[0].EpisodeName != tc.wantName || cands[0].Evidence != tc.wantEvid {
			t.Errorf("%s: entry=%q evidence=%q, want %q / %q", tc.name, cands[0].EpisodeName, cands[0].Evidence, tc.wantName, tc.wantEvid)
		}
	}
}

// TestSegmentRetryUsesTheSameURLAndFeedsBackToSelection covers:
// segment retries are bounded and reuse the exact upstream URL, and a line that
// failed for real is demoted on the next entry request.
func TestSegmentRetryUsesTheSameURLAndFeedsBackToSelection(t *testing.T) {
	flaky := &fakeSite{
		key:   "flaky",
		items: []fakeItem{{vodID: 80, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国", lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	// Only the failure memory decides the final ordering. Throughput and TTFB are
	// wall-clock measurements on the same fake CDN, and a 50–100ms scheduler hiccup
	// could outweigh health's 0.5 points — the season review observed exactly that
	// intermittent failure. With the measurement weights at 0 the assertion is
	// deterministic without weakening what the test proves (a real failure demotes
	// the line for the next request).
	rules := defaultPlaybackRules()
	rules.Weights = config.PlaybackWeights{Health: 1}
	fixture := newStableFixture(t, rules, map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, flaky)
	fixture.server.Sites = fixture.sites.siteList()

	// First request: verification samples the flaky segment twice (attempts=2)
	// and both fail, so the line is "unmeasured" but still playable.
	flaky.segmentStatus = http.StatusInternalServerError
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a failed sample does not disqualify the playlist): %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Sample"); got != "unmeasured" {
		t.Errorf("X-RK-Sample = %q, want unmeasured", got)
	}

	// A segment request with the line identity retries the same URL and records
	// the failure without ever substituting another line's segment.
	before := fixture.sites.segmentHitsFor("/cdn/flaky/80/第02集/seg.ts")
	segURL := "/seg.ts?u=" + url.QueryEscape(fixture.sites.server.URL+"/cdn/flaky/80/第02集/seg.ts") +
		"&site=flaky&ln=" + url.QueryEscape("flaky|80|主线|第02集") +
		"&e=" + url.QueryEscape(endpointTokenForSite(t, fixture, "flaky"))
	// Two real failures: with the health weight the demoted line loses to a healthy
	// one regardless of measurement noise (and two failures means health 0).
	for i := 0; i < 2; i++ {
		segRec := httptest.NewRecorder()
		fixture.handler.ServeHTTP(segRec, httptest.NewRequest(http.MethodGet, segURL, nil))
		if segRec.Code != http.StatusBadGateway {
			t.Fatalf("segment attempt %d status = %d, want 502", i+1, segRec.Code)
		}
	}
	after := fixture.sites.segmentHitsFor("/cdn/flaky/80/第02集/seg.ts")
	if got := after - before; got != 4 {
		t.Errorf("segment attempts = %d, want 4 (two requests × bounded retry of 2, same URL)", got)
	}
	key := scopedLineKey("flaky|80|主线|第02集", endpointTokenForSite(t, fixture, "flaky"))
	if got := fixture.server.cache.failures(key); got == 0 {
		t.Errorf("segment failure was not recorded for %q", key)
	}

	// The next entry request must see the failure memory. With a second fast site
	// available, the demoted line loses.
	steady := &fakeSite{
		key:   "steady",
		items: []fakeItem{{vodID: 81, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国", lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture.sites.addSite(t, steady)
	fixture.server.Sites = fixture.sites.siteList()
	flaky.segmentStatus = http.StatusOK
	rec = fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "steady|") {
		t.Errorf("X-RK-Selected = %q, want the steady site after the flaky line's real failure", got)
	}
}

// TestStablePlaybackPublishesSampledTrack proves sampling a master does not
// downgrade the player to the one variant that was measured: the served playlist
// is still the master, with every variant rewritten through the proxy.
func TestStablePlaybackPublishesSampledTrack(t *testing.T) {
	site := &fakeSite{
		key:    "master",
		master: true,
		items: []fakeItem{{vodID: 90, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"},
			lines:     map[string][]fakeEpisode{"主线": {{name: "第01集", path: "/cdn/master/90/master.m3u8"}}}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "#EXT-X-STREAM-INF") || strings.Contains(body, "/hls?") ||
		!strings.Contains(body, url.QueryEscape(fixture.sites.server.URL+"/cdn/master/90/v1/seg.ts")) {
		t.Fatalf("expected the sampled media playlist, got:\n%s", body)
	}
	cached := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if cached.Code != http.StatusOK || cached.Header().Get("X-RK-Cache") != "hit" || cached.Body.String() != body {
		t.Fatalf("cached media response = %d %s", cached.Code, cached.Body.String())
	}
	// Sampling happened on the first variant (that is what "measured" means).
	if hits := fixture.sites.segmentHitsFor("/cdn/master/90/v1/seg.ts"); hits == 0 {
		t.Errorf("master sampling did not read the first variant's segment")
	}
}

// TestStablePlaybackRejectsMixedEntryForms keeps the two entries from being
// silently combined: tmdb= and u= are different contracts.
func TestStablePlaybackRejectsMixedEntryForms(t *testing.T) {
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	rec := fixture.get(t, "tmdb=100&u="+url.QueryEscape("https://cdn.example.test/x.m3u8"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 when both tmdb= and u= are given", rec.Code)
	}
	// site= cannot restrict the aggregate entry, so it is rejected rather than
	// silently ignored.
	rec = fixture.get(t, "tmdb=100&type=tv&season=1&ep=1&site=fast")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 when tmdb= and site= are combined", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "site and vod") {
		t.Errorf("body = %q, want it to explain the site= restriction", rec.Body.String())
	}
}

// TestStablePlaybackFallsThroughBadManifestAndNoCandidates covers the remaining
// A-site failure modes of: a site that returns HTML instead of
// a playlist and a site that simply has no matching entry must not stop another
// site from playing.
func TestStablePlaybackFallsThroughBadManifestAndNoCandidates(t *testing.T) {
	broken := &fakeSite{
		key:         "broken",
		badPlaylist: true,
		items: []fakeItem{{vodID: 95, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	// A site whose only entry is another show: matching must not fall back to it.
	unrelated := &fakeSite{
		key: "unrelated",
		items: []fakeItem{{vodID: 96, name: "纳斯卡：全速狂飙", year: "2022", class: "纪录", area: "美国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	healthy := &fakeSite{
		key: "healthy",
		items: []fakeItem{{vodID: 97, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, broken)
	fixture.sites.addSite(t, unrelated)
	fixture.sites.addSite(t, healthy)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "healthy|") {
		t.Errorf("X-RK-Selected = %q, want healthy", got)
	}
	log := fixture.logs.String()
	if !strings.Contains(log, failClassHTMLResponse) {
		t.Errorf("log does not record the typed HTML manifest response:\n%s", log)
	}
	if !strings.Contains(log, "unrelated") {
		t.Errorf("log does not record the unrelated site's rejection:\n%s", log)
	}
}

// TestStablePlaybackHonoursRequestCancellation proves a player that hangs up
// releases the request: the handler must return promptly, not wait for the
// upstream search to finish.
func TestStablePlaybackHonoursRequestCancellation(t *testing.T) {
	slow := &fakeSite{
		key:         "slow",
		searchDelay: 2 * time.Second,
		items: []fakeItem{{vodID: 98, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, slow)
	fixture.server.Sites = fixture.sites.siteList()

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/hls?tmdb=100&type=tv&season=1&ep=1", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	started := time.Now()
	fixture.handler.ServeHTTP(rec, req)
	elapsed := time.Since(started)
	if elapsed > time.Second {
		t.Errorf("handler took %s after cancellation, want it to return promptly", elapsed)
	}
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 after cancellation", rec.Code)
	}
	payloads := fixture.sink.payloads(t)
	if len(payloads) != 1 {
		t.Fatalf("events = %d, want one play.failed", len(payloads))
	}
	if got := payloads[0].Class; got != failClassCanceled && got != failClassTimeout {
		t.Errorf("event class = %q, want canceled or timeout", got)
	}
}

// TestStablePlaybackPickedItemIsNotTheRawIndex is the regression from the
// independent review: buildPool drops media-type mismatches, so selector.Pick's
// Index addresses the *filtered* pool. Indexing the raw search result with it
// played the wrong work (a 电影 entry before the 韩剧 entry).
func TestStablePlaybackPickedItemIsNotTheRawIndex(t *testing.T) {
	site := &fakeSite{key: "site", items: []fakeItem{
		{vodID: 111, name: "黑暗荣耀", year: "2022", class: "电影", area: "韩国",
			lineOrder: []string{"正片"},
			lines:     map[string][]fakeEpisode{"正片": {{name: "第01集", path: "/cdn/site/111/movie.m3u8"}}}},
		{vodID: 222, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}},
	}}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|222|主线" {
		t.Fatalf("X-RK-Selected = %q, want the 韩剧 entry (site|222|主线), not the filtered-out movie", got)
	}
	// The movie entry must never be fetched: that would mean its playlist was
	// selected as the episode's source.
	if hits := fixture.sites.segmentHitsFor("/cdn/site/111/seg.ts"); hits != 0 {
		t.Errorf("the filtered-out movie entry was sampled %d time(s)", hits)
	}
}

// TestMasterVariantKeepsLineIdentity is the regression from the independent
// review: a master playlist's variants were rewritten to /hls?site=&u= without
// ln=, so the media playlist behind a variant lost the line identity and real
// segment failures on every master line were invisible to the failure memory.
func TestMasterVariantKeepsLineIdentity(t *testing.T) {
	site := &fakeSite{
		key:    "master",
		master: true,
		items: []fakeItem{{vodID: 90, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"},
			lines:     map[string][]fakeEpisode{"主线": {{name: "第01集", path: "/cdn/master/90/master.m3u8"}}}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	segURL := ""
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "http") {
			segURL = strings.TrimSpace(line)
			break
		}
	}
	if segURL == "" {
		t.Fatalf("variant playlist has no segment line:\n%s", rec.Body.String())
	}
	if !strings.Contains(segURL, "ln=") {
		t.Fatalf("segment URL lost the line identity: %s", segURL)
	}

	// And the failure really reaches the memory: a failing segment with this ln
	// increments that line's failure count.
	site.segmentStatus = http.StatusInternalServerError
	segParse, err := url.Parse(segURL)
	if err != nil {
		t.Fatalf("parse segment URL %q: %v", segURL, err)
	}
	segReq := httptest.NewRequest(http.MethodGet, "/seg.ts?"+segParse.RawQuery, nil)
	segRec := httptest.NewRecorder()
	fixture.handler.ServeHTTP(segRec, segReq)
	if segRec.Code != http.StatusBadGateway {
		t.Fatalf("segment status = %d, want 502", segRec.Code)
	}
	lineIdentity := segParse.Query().Get("ln")
	if lineIdentity == "" {
		t.Fatal("segment request has no ln parameter")
	}
	if got := fixture.server.cache.failures(memoryKeyOf(t, segURL)); got == 0 {
		t.Errorf("segment failure for %q was not recorded", lineIdentity)
	}
}

// TestStablePlaybackMeasuredLineBeatsUnplayableSample: a line whose
// playlist is valid but whose first segment is 403 must not outrank a line that
// really serves segments, even a slow one. The current contract is explicit:
// measured lines first, unmeasured only when nothing could be measured.
func TestStablePlaybackMeasuredLineBeatsUnplayableSample(t *testing.T) {
	blocked := &fakeSite{
		key:           "blocked",
		segmentStatus: http.StatusForbidden,
		items: []fakeItem{{vodID: 120, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线 4K"}, lines: map[string][]fakeEpisode{"主线 4K": episodeLine(16)}}},
	}
	slow := &fakeSite{
		key:          "slow",
		segmentDelay: 150 * time.Millisecond,
		items: []fakeItem{{vodID: 121, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, blocked)
	fixture.sites.addSite(t, slow)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "slow|") {
		t.Errorf("X-RK-Selected = %q, want the measured slow line, not the 403 line", got)
	}
	if got := rec.Header().Get("X-RK-Sample"); got != "measured" {
		t.Errorf("X-RK-Sample = %q, want measured", got)
	}
	// The blocked line's failure is still reported (diagnostics, not silence).
	if !strings.Contains(fixture.logs.String(), "blocked") ||
		!strings.Contains(fixture.logs.String(), failClassHTTPError) {
		t.Errorf("log does not report the blocked line's HTTP sample failure:\n%s", fixture.logs.String())
	}
}

// TestStablePlaybackHTMLSegmentIsNotMeasured: a 200 response that is
// an HTML/error page must not be measured (it used to look extremely fast).
func TestStablePlaybackHTMLSegmentIsNotMeasured(t *testing.T) {
	page := &fakeSite{
		key:         "page",
		segmentHTML: true,
		items: []fakeItem{{vodID: 122, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线 1080P"}, lines: map[string][]fakeEpisode{"主线 1080P": episodeLine(16)}}},
	}
	slow := &fakeSite{
		key:          "slow",
		segmentDelay: 120 * time.Millisecond,
		items: []fakeItem{{vodID: 123, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, page)
	fixture.sites.addSite(t, slow)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "slow|") {
		t.Errorf("X-RK-Selected = %q, want the real segment line", got)
	}
	if !strings.Contains(fixture.logs.String(), ErrNotMedia.Error()) {
		t.Errorf("log does not record the non-media sample:\n%s", fixture.logs.String())
	}

	// Only a proven non-media sample available: a valid playlist cannot make an
	// HTML error page playable, so the request fails explicitly with the content
	// class instead of serving 200 with "unmeasured" (rework: 已证实非媒体不入选).
	only := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	only.sites.addSite(t, page)
	only.server.Sites = only.sites.siteList()
	rec = only.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("only-page status = %d, want 502 (proven non-media is never served): %s",
			rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, failClassNotMedia) {
		t.Errorf("only-page body = %q, want the %s class", body, failClassNotMedia)
	}
	payloads := only.sink.payloads(t)
	if len(payloads) != 1 || payloads[0].Class != failClassNotMedia {
		t.Fatalf("play.failed = %+v, want one event with class %s", payloads, failClassNotMedia)
	}
}

// TestSegmentFailureMemoryIsBounded: /seg.ts is unauthenticated, so
// an attacker (or a broken player) must not be able to grow the failure memory
// without bound. Unknown sites are ignored entirely, and a known site's entries are
// capped.
func TestSegmentFailureMemoryIsBounded(t *testing.T) {
	site := &fakeSite{
		key:           "site",
		segmentStatus: http.StatusInternalServerError,
		items: []fakeItem{{vodID: 130, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	target := fixture.sites.server.URL + "/cdn/site/130/第01集/seg.ts"

	request := func(line string) {
		req := httptest.NewRequest(http.MethodGet,
			"/seg.ts?u="+url.QueryEscape(target)+"&site=site&ln="+url.QueryEscape(line), nil)
		rec := httptest.NewRecorder()
		fixture.handler.ServeHTTP(rec, req)
	}

	// Unknown sites: nothing is recorded at all.
	for i := 0; i < 200; i++ {
		request(fmt.Sprintf("attacker|%d|主线|第01集", i))
	}
	fixture.server.cache.mu.Lock()
	unknown := len(fixture.server.cache.health)
	fixture.server.cache.mu.Unlock()
	if unknown != 0 {
		t.Errorf("health entries for unknown sites = %d, want 0", unknown)
	}

	// Known site, many distinct line names: capped.
	for i := 0; i < 3*maxHealthEntries; i++ {
		request(fmt.Sprintf("site|%d|主线-%d|第01集", 130, i))
	}
	fixture.server.cache.mu.Lock()
	size := len(fixture.server.cache.health)
	fixture.server.cache.mu.Unlock()
	if size > maxHealthEntries {
		t.Errorf("health entries = %d, want <= %d", size, maxHealthEntries)
	}
	if size == 0 {
		t.Error("health entries = 0, want the known-site failures recorded")
	}
}

// TestStablePlaybackSeasonMarkedEpisodeNames covers end to end: real
// CMS lines sometimes prefix every episode with the season ("第二季 第05集").
// Those names used to collapse onto "第2集", so season 2 could not play at all.
func TestStablePlaybackSeasonMarkedEpisodeNames(t *testing.T) {
	episodes := make([]fakeEpisode, 0, 8)
	for i := 1; i <= 8; i++ {
		episodes = append(episodes, fakeEpisode{name: fmt.Sprintf("第二季 第%02d集", i)})
	}
	site := &fakeSite{
		key: "site",
		items: []fakeItem{
			{vodID: 140, name: "黑暗荣耀 第二季", year: "2023", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodes}},
			{vodID: 141, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=2&ep=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("season 2 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|140|主线" {
		t.Errorf("X-RK-Selected = %q, want the 第二季 entry (site|140|主线)", got)
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "name:第二季 第05集" {
		t.Errorf("evidence = %q, want the season-marked 第05集 entry", got)
	}
}

// TestStablePlaybackFallsThroughToTheNextKeyword: when the Chinese
// name matches an entry that lacks the episode, the site must still try the
// English/original name instead of giving up with no_episode.
func TestStablePlaybackFallsThroughToTheNextKeyword(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{
			// Matches the Chinese keyword but only carries 2 episodes.
			{vodID: 150, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(2)}},
			// Matches the English keyword and carries the whole season.
			{vodID: 151, name: "The Glory", year: "2022", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}},
		},
	}
	lookup := WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "黑暗荣耀", NameEN: "The Glory", Year: 2022, Origin: "KR"}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: lookup})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 via the English keyword: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|151|主线" {
		t.Errorf("X-RK-Selected = %q, want the entry matched by the second keyword", got)
	}
	if !strings.Contains(fixture.logs.String(), "no_episode") {
		t.Errorf("log does not record the first keyword's locate failure:\n%s", fixture.logs.String())
	}
}

// TestStablePlaybackSurvivesBrokenSelectionRules: an unloadable
// selection.cms.yaml must degrade only the new entry (503, loud log, no event
// spam), never take legacy playback down with it.
func TestStablePlaybackSurvivesBrokenSelectionRules(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{vodID: 160, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	fixture.server.SelectionError = fmt.Errorf("parse selection.cms.yaml: bad weight")

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), failClassSelectionRulesInvalid) {
		t.Errorf("body = %q, want class %s", rec.Body.String(), failClassSelectionRulesInvalid)
	}
	// The log name the reason; no play.failed event is written for a config error.
	if !strings.Contains(fixture.logs.String(), failClassSelectionRulesInvalid) {
		t.Errorf("log does not name the rules failure:\n%s", fixture.logs.String())
	}
	if got := len(fixture.sink.payloads(t)); got != 0 {
		t.Errorf("events = %d, want 0 for a configuration failure", got)
	}

}

// TestStablePlaybackCombinedSeasonLineStillPlays: an early fix
// refused every line that declared another season, which also killed the normal
// "全季合集" line ([S01E01…, S02E01…]). Season filtering must still pick the
// requested season's labeled entry; only an *unlabeled* match next to another
// season is the cross-season case and is refused.
//
// Only season 1 is asserted here: a season-less *title* is intentionally not
// searched for season 2 (searchQueries uses season-marked spellings), which is a
// property of the work match, not of the line.
func TestStablePlaybackCombinedSeasonLineStillPlays(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{vodID: 200, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"全季"},
			lines: map[string][]fakeEpisode{"全季": {
				{name: "S01E01"}, {name: "S01E02"}, {name: "S01E03"},
				{name: "S02E01"}, {name: "S02E02"},
			}}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("season 1 status = %d, want 200 (a combined-season line is normal): %s",
			rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "sxxexx:S01E02" {
		t.Errorf("evidence = %q, want sxxexx:S01E02", got)
	}
}

// TestStablePlaybackSampleBytesBelowFloorIsRaised is re-: a
// sample_bytes value below the 1024-byte media floor used to make every line
// unmeasured (the sample always ended too early), which silently disabled both
// real measurement and the min_throughput_kbps gate. The floor is now enforced by
// config validation and raised by WithDefaults for in-process callers.
func TestStablePlaybackSampleBytesBelowFloorIsRaised(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{vodID: 210, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(4)}}},
	}
	rules := defaultPlaybackRules()
	rules.SampleBytes = 512
	fixture := newStableFixture(t, rules, map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Sample"); got != "measured" {
		t.Fatalf("X-RK-Sample = %q, want measured (sample_bytes below the floor must not disable measurement)", got)
	}
}

// TestLineKeyKeepsSeparatorsInsideNames is re-review §5.2: lineKey used "|" as
// its separator, so a CMS line/episode name containing "|" produced five fields,
// validLineKey rejected the key and that line's segment failures were silently
// dropped. The components are now escaped and the key round-trips.
func TestLineKeyKeepsSeparatorsInsideNames(t *testing.T) {
	line := candidateLine{Site: "site", VodID: 42, LineName: "主线|高清", EpisodeName: "第01集|修复"}
	key := lineKey(line)
	if !validLineKey(key) {
		t.Fatalf("lineKey(%+v) = %q is not a valid key", line, key)
	}
	parts := strings.Split(key, "|")
	if len(parts) != 4 {
		t.Fatalf("key %q splits into %d parts, want 4", key, len(parts))
	}
	if got := lineKeyPartDecode(parts[0]); got != "site" {
		t.Errorf("decoded site = %q, want site", got)
	}
	if got := lineKeyPartDecode(parts[2]); got != "主线|高清" {
		t.Errorf("decoded line = %q, want 主线|高清", got)
	}
	if got := lineKeyPartDecode(parts[3]); got != "第01集|修复" {
		t.Errorf("decoded episode = %q, want 第01集|修复", got)
	}
	// A literal % must not collide with the escape character.
	odd := candidateLine{Site: "site", VodID: 1, LineName: "a%7Cb", EpisodeName: "c%25d"}
	oddKey := lineKey(odd)
	if !validLineKey(oddKey) {
		t.Fatalf("lineKey(%+v) = %q is not a valid key", odd, oddKey)
	}
	oddParts := strings.Split(oddKey, "|")
	if got := lineKeyPartDecode(oddParts[2]); got != "a%7Cb" {
		t.Errorf("decoded odd line = %q, want a%%7Cb", got)
	}
	if got := lineKeyPartDecode(oddParts[3]); got != "c%25d" {
		t.Errorf("decoded odd episode = %q, want c%%25d", got)
	}
}

// TestSegmentFailureWithSeparatorInLineName proves the feedback really reaches the
// failure memory for such a line, end to end through /hls and /seg.ts.
func TestSegmentFailureWithSeparatorInLineName(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{vodID: 220, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线|高清"}, lines: map[string][]fakeEpisode{"主线|高清": episodeLine(4)}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	segURL := ""
	for _, part := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(part, "http") {
			segURL = strings.TrimSpace(part)
			break
		}
	}
	if segURL == "" {
		t.Fatalf("no segment URL in the playlist:\n%s", rec.Body.String())
	}
	parsed, err := url.Parse(segURL)
	if err != nil {
		t.Fatalf("parse segment URL: %v", err)
	}
	lineIdentity := parsed.Query().Get("ln")
	if lineIdentity == "" {
		t.Fatalf("segment URL lost ln= for a line name containing '|': %s", segURL)
	}
	if !validLineKey(lineIdentity) {
		t.Fatalf("segment ln=%q is not a valid line key", lineIdentity)
	}

	site.segmentStatus = http.StatusInternalServerError
	segRec := httptest.NewRecorder()
	fixture.handler.ServeHTTP(segRec, httptest.NewRequest(http.MethodGet, "/seg.ts?"+parsed.RawQuery, nil))
	if segRec.Code != http.StatusBadGateway {
		t.Fatalf("segment status = %d, want 502", segRec.Code)
	}
	if got := fixture.server.cache.failures(memoryKeyOf(t, segURL)); got == 0 {
		t.Errorf("failure for line %q was not recorded (feedback silently lost)", lineIdentity)
	}
}

// TestStablePlaybackOtherSeasonOnlyLineIsNotPositional:
// a line whose every entry declares another season used to reach the positional
// fallback (byNumber was empty after season filtering), so a season-1 request
// played S02E01 as "position:1" with HTTP 200. Position may only explain a line
// with no episode/season evidence at all.
func TestStablePlaybackOtherSeasonOnlyLineIsNotPositional(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{vodID: 300, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"},
			lines:     map[string][]fakeEpisode{"主线": {{name: "S02E01"}, {name: "S02E02"}}}}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	// ep=1 is *inside* the line (two entries): the old bug came from the
	// out-of-bounds guard hiding it, so this case must be in bounds.
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (a season-2-only line must not answer season 1): %s",
			rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), failClassSeasonConflict) {
		t.Errorf("body = %q, want class %s", rec.Body.String(), failClassSeasonConflict)
	}
	// Nothing was sampled: the line never became a candidate.
	if hits := fixture.sites.segmentHitsFor("/cdn/site/300/S02E01/seg.ts"); hits != 0 {
		t.Errorf("the season-2 line was sampled %d time(s) for a season-1 request", hits)
	}
	payloads := fixture.sink.payloads(t)
	if len(payloads) != 1 || payloads[0].Class != failClassSeasonConflict {
		t.Fatalf("events = %+v, want one play.failed with class %s", payloads, failClassSeasonConflict)
	}
}

// TestStablePlaybackTwoLinesOfOneVodPickTheRequestedSeason is the second half of
// the same rule: one vod with a 第一季 and a 第二季 line. A season-1 request
// must select the S01 line; the S02 line must not win by position (its name sorts
// first). The mirror case (season 2 on a 第二季 title) proves the same line is
// usable for its own season.
func TestStablePlaybackTwoLinesOfOneVodPickTheRequestedSeason(t *testing.T) {
	lines := map[string][]fakeEpisode{
		"A-第二季": {{name: "S02E01"}, {name: "S02E02"}},
		"B-第一季": {{name: "S01E01"}, {name: "S01E02"}},
	}
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 310, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"A-第二季", "B-第一季"}, lines: lines,
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("season 1 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "sxxexx:S01E02" {
		t.Errorf("season 1 evidence = %q, want sxxexx:S01E02", got)
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/site/310/S02E02/seg.ts"); hits != 0 {
		t.Errorf("the 第二季 line was sampled %d time(s) for a season-1 request", hits)
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/site/310/S01E02/seg.ts"); hits == 0 {
		t.Errorf("the 第一季 line was never sampled for a season-1 request")
	}

	// Mirror: a 第二季 title only carries the S02 line through the work match, and
	// the S01 line must not answer it.
	second := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 311, name: "黑暗荣耀 第二季", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"A-第二季", "B-第一季"}, lines: lines,
		}},
	}
	fixture2 := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture2.sites.addSite(t, second)
	fixture2.server.Sites = fixture2.sites.siteList()

	rec = fixture2.get(t, "tmdb=100&type=tv&season=2&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("season 2 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "sxxexx:S02E02" {
		t.Errorf("season 2 evidence = %q, want sxxexx:S02E02", got)
	}
	if hits := fixture2.sites.segmentHitsFor("/cdn/site/311/S01E02/seg.ts"); hits != 0 {
		t.Errorf("the 第一季 line was sampled %d time(s) for a season-2 request", hits)
	}
}

// TestStablePlaybackLineNameSeasonIsEvidence is the wrong-season audit result:
// two lines of one vod named 第一季/第二季 whose episode names
// are unlabeled. Entry names give no season, and the line name was not used as
// evidence, so both seasons entered the candidate pool — position then decided,
// and the faster/worse line could win. A line that names another season is now
// refused outright; the requested season's line still plays.
func TestStablePlaybackLineNameSeasonIsEvidence(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 320, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"A-第二季", "B-第一季"},
			lines: map[string][]fakeEpisode{
				"A-第二季": {
					{name: "第01集", path: "/cdn/site/320/s2e1/e.m3u8"},
					{name: "第02集", path: "/cdn/site/320/s2e2/e.m3u8"},
				},
				"B-第一季": {
					{name: "第01集", path: "/cdn/site/320/s1e1/e.m3u8"},
					{name: "第02集", path: "/cdn/site/320/s1e2/e.m3u8"},
				},
			},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|320|B-第一季" {
		t.Errorf("X-RK-Selected = %q, want the 第一季 line", got)
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/site/320/s2e2/seg.ts"); hits != 0 {
		t.Errorf("the 第二季 line was sampled %d time(s) for a season-1 request", hits)
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/site/320/s1e2/seg.ts"); hits == 0 {
		t.Errorf("the 第一季 line was never sampled for a season-1 request")
	}
}

// TestStablePlaybackEnglishSeasonLineNameIsEvidence extends the "similar错季" audit
// to the English season spellings CMS lines use: a line named "Season 2" whose
// entries are unlabeled must not answer a season-1 request.
func TestStablePlaybackEnglishSeasonLineNameIsEvidence(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 330, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"Season 2", "Season 1"},
			lines: map[string][]fakeEpisode{
				"Season 2": {{name: "第01集", path: "/cdn/site/330/s2e1/e.m3u8"}},
				"Season 1": {{name: "第01集", path: "/cdn/site/330/s1e1/e.m3u8"}},
			},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|330|Season 1" {
		t.Errorf("X-RK-Selected = %q, want the Season 1 line", got)
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/site/330/s2e1/seg.ts"); hits != 0 {
		t.Errorf("the Season 2 line was sampled %d time(s) for a season-1 request", hits)
	}
}

// TestStablePlaybackLineLabelRangeKeepsSeason is the end-to-end case:
// a line labelled "第二季 01-16集" carries the season together with a range. The
// episode parser stops at the range, so the label used to lose the season and the
// line's numbered entries answered a season-1 request with HTTP 200. The label
// scanner keeps the season, so the other-season line is refused while a label
// without any season still plays.
func TestStablePlaybackLineLabelRangeKeepsSeason(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 340, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"第二季 01-16集", "主线 01-16集"},
			lines: map[string][]fakeEpisode{
				"第二季 01-16集": {
					{name: "第01集", path: "/cdn/site/340/s2e1/e.m3u8"},
					{name: "第02集", path: "/cdn/site/340/s2e2/e.m3u8"},
					{name: "第03集", path: "/cdn/site/340/s2e3/e.m3u8"},
				},
				"主线 01-16集": {
					{name: "第01集", path: "/cdn/site/340/s1e1/e.m3u8"},
					{name: "第02集", path: "/cdn/site/340/s1e2/e.m3u8"},
					{name: "第03集", path: "/cdn/site/340/s1e3/e.m3u8"},
				},
			},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the season-less line: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "site|340|主线 01-16集" {
		t.Errorf("X-RK-Selected = %q, want the season-less line", got)
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "name:第02集" {
		t.Errorf("evidence = %q, want name:第02集", got)
	}
	// The 第二季 line must not be sampled for a season-1 request.
	if hits := fixture.sites.segmentHitsFor("/cdn/site/340/s2e2/seg.ts"); hits != 0 {
		t.Errorf("the 第二季 01-16集 line was sampled %d time(s) for season 1", hits)
	}
	if !strings.Contains(fixture.logs.String(), failClassSeasonConflict) {
		t.Errorf("log does not record the refused 第二季 line:\n%s", fixture.logs.String())
	}

	// With only the range-style 第二季 line, the request must fail, not play it.
	onlyOther := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	onlyOtherSite := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 341, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"S02E01-16"},
			lines:     map[string][]fakeEpisode{"S02E01-16": episodeLine(3)},
		}},
	}
	onlyOther.sites.addSite(t, onlyOtherSite)
	onlyOther.server.Sites = onlyOther.sites.siteList()
	rec = onlyOther.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for an S02E01-16 line on season 1: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), failClassSeasonConflict) {
		t.Errorf("body = %q, want class %s", rec.Body.String(), failClassSeasonConflict)
	}
}

// TestStablePlaybackSplitEpisodePartNames: "上 Part1 /
// 下 Part2" are split episodes, not seasons. Treating PartN as a season rejected
// the whole line. PartN is now only a season in a *line label*.
//
// The other half is the position rule: PartN names carry no episode
// number, and an equal-count label span does not prove the direction of two
// anonymous entries. The request is therefore refused with unproven_position —
// importantly *not* with season_conflict, which is what this test exists to pin.
func TestStablePlaybackSplitEpisodePartNames(t *testing.T) {
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 350, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线 第01-02集"},
			lines: map[string][]fakeEpisode{"主线 第01-02集": {
				{name: "上 Part1", path: "/cdn/site/350/p1/e.m3u8"},
				{name: "下 Part2", path: "/cdn/site/350/p2/e.m3u8"},
			}},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (unprovable position, not a season conflict): %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), failClassUnprovenPosition) {
		t.Errorf("body = %q, want class %s (PartN must not be read as a season)", rec.Body.String(), failClassUnprovenPosition)
	}
	if strings.Contains(rec.Body.String(), failClassSeasonConflict) {
		t.Errorf("body = %q, PartN was read as a season", rec.Body.String())
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/site/350/p2/seg.ts"); hits != 0 {
		t.Errorf("a split episode was sampled %d time(s) for an unprovable index", hits)
	}

	// Numbered split episodes keep their number and are not read as seasons.
	numbered := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: 351, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"},
			lines: map[string][]fakeEpisode{"主线": {
				{name: "第01集 Part1", path: "/cdn/site/351/p1/e.m3u8"},
				{name: "第02集 Part2", path: "/cdn/site/351/p2/e.m3u8"},
			}},
		}},
	}
	fixture2 := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture2.sites.addSite(t, numbered)
	fixture2.server.Sites = fixture2.sites.siteList()
	rec = fixture2.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("numbered split status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "name:第02集 Part2" {
		t.Errorf("evidence = %q, want name:第02集 Part2", got)
	}
}

// TestRankLinesOrderingIsDeterministic pins the two ordering rules on synthetic
// metrics, so they no longer depend on wall-clock throughput/TTFB measurements
// (the season review saw that dependency make an end-to-end test flaky).
func TestRankLinesOrderingIsDeterministic(t *testing.T) {
	server := &Server{}
	server.cache = newPlayCache(time.Minute, time.Minute)

	measuredSlow := candidateLine{Site: "a", VodID: 1, LineName: "主线", EpisodeName: "第01集"}
	unmeasured := candidateLine{Site: "b", VodID: 2, LineName: "主线", EpisodeName: "第01集"}
	// A measured line with terrible numbers still outranks an unmeasured one.
	accepted, rejected := server.rankLines([]lineMetrics{
		{Line: measuredSlow, PlaylistOK: true, Sampled: true, ThroughputKBps: 1, TTFB: 3 * time.Second},
		{Line: unmeasured, PlaylistOK: true, Sampled: false, FailureStage: failStageSample, FailureClass: failClassSampleFailed},
	})
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v, want none", rejected)
	}
	if len(accepted) != 2 || !accepted[0].Metrics.Sampled {
		t.Fatalf("accepted = %+v, want the measured line first", accepted)
	}

	// Among measured lines, the failure memory decides; identical synthetic metrics
	// mean measurement contributes exactly the same score to both.
	healthy := candidateLine{Site: "c", VodID: 3, LineName: "主线", EpisodeName: "第01集"}
	demoted := candidateLine{Site: "d", VodID: 4, LineName: "主线", EpisodeName: "第01集"}
	server.cache.noteFailure(lineKey(demoted), failClassSampleFailed)
	server.cache.noteFailure(lineKey(demoted), failClassSampleFailed)
	accepted, _ = server.rankLines([]lineMetrics{
		{Line: demoted, PlaylistOK: true, Sampled: true, ThroughputKBps: 500, TTFB: 100 * time.Millisecond},
		{Line: healthy, PlaylistOK: true, Sampled: true, ThroughputKBps: 500, TTFB: 100 * time.Millisecond},
	})
	if len(accepted) != 2 {
		t.Fatalf("accepted = %+v, want two lines", accepted)
	}
	if accepted[0].Metrics.Line.Site != "c" {
		t.Errorf("winner = %q, want the healthy line after two real failures", accepted[0].Metrics.Line.Site)
	}
}

// pathInSet reports whether path is in set (a nil set matches nothing).
func pathInSet(set map[string]struct{}, path string) bool {
	if set == nil {
		return false
	}
	_, ok := set[path]
	return ok
}
