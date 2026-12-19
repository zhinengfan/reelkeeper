package play

// Endpoint mirrors in the playback layer. A stable site key can carry several
// API endpoints. The adapter picks one per call; the
// playback layer must then fetch the line it selected with that endpoint's
// identity: its Referer and query parameters. Two independent facts are
// covered: a mirror answer means the playlist/segment requests must carry the
// mirror's Referer (not the blocked primary's); an old `site=&vod=&ep=` locator
// may only be replayed on a mirror declared to share the site's vod_id space.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

func TestBackgroundTimeoutDoesNotBlockStablePlayback(t *testing.T) {
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, &fakeSite{key: "health-isolation", items: []fakeItem{{
		vodID: 70, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
		lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)},
	}}})
	cfg := fixture.sites.cmsConfig("health-isolation")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wd") == "后台搜源" {
			<-r.Context().Done()
			return
		}
		// Redirect successful API calls to the fixture so its real playlist
		// and segment handlers still drive the playback decision.
		http.Redirect(w, r, cfg.API+"?"+r.URL.RawQuery, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(api.Close)
	playSite := cfg
	playSite.API = api.URL
	fixture.server.Sites = []cms.Config{playSite}

	backgroundConfig := playSite
	backgroundConfig.Timeout = 50 * time.Millisecond
	background := cms.New(backgroundConfig)
	if _, err := background.Search(context.Background(), "后台搜源"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("background search = %v, want timeout", err)
	}
	if rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3"); rec.Code != http.StatusOK {
		t.Fatalf("stable playback after background timeout = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := background.Search(context.Background(), "后台搜源"); !errors.Is(err, cms.ErrEndpointsCoolingDown) {
		t.Fatalf("background search after playback success = %v, want cooldown", err)
	}
}

func TestCDNFailuresDoNotCoolCMSPlaybackAPI(t *testing.T) {
	for _, failure := range []string{"playlist", "segment"} {
		t.Run(failure, func(t *testing.T) {
			fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
			site := fixture.sites.addSite(t, &fakeSite{
				key: "cdn-" + failure, badPlaylist: failure == "playlist",
				items: []fakeItem{{
					vodID: 70, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
					lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)},
				}},
			})
			cfg := fixture.sites.cmsConfig(site.key)
			fixture.server.Sites = []cms.Config{cfg}
			if failure == "playlist" {
				if rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3"); rec.Code != http.StatusBadGateway {
					t.Fatalf("broken playlist status = %d: %s", rec.Code, rec.Body.String())
				}
			} else {
				if rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3"); rec.Code != http.StatusOK {
					t.Fatalf("playlist status = %d: %s", rec.Code, rec.Body.String())
				}
				site.segmentStatus = http.StatusBadGateway
				req := httptest.NewRequest(http.MethodGet, "/seg.ts?site="+site.key+"&u="+
					url.QueryEscape(fixture.sites.server.URL+"/cdn/"+site.key+"/70/seg.ts"), nil)
				rec := httptest.NewRecorder()
				fixture.handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusBadGateway || site.segments.Load() == 0 {
					t.Fatalf("broken segment status = %d, upstream hits = %d", rec.Code, site.segments.Load())
				}
			}
			cfg.Purpose = cms.PurposePlayback
			client := cms.New(cfg)
			if h := client.Health()[0]; !h.OK || h.Cooling || !h.NextProbeAt.IsZero() {
				t.Fatalf("CMS health after CDN failure = %+v", h)
			}
			if _, err := client.SearchTitles(context.Background(), "黑暗荣耀"); err != nil {
				t.Fatalf("CMS search after CDN failure = %v", err)
			}
		})
	}
}

const mirrorReferer = "https://mirror.example.test/"

// deadEndpointURL returns the URL of a server that was closed before use, so a
// request fails with connection refused immediately.
func deadEndpointURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	return url
}

// mustParseURL parses a test URL, failing the test instead of returning zero
// values.
func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return parsed
}

// TestEndpointFromIDOnlyAcceptsConfiguredEndpoints pins the membership check:
// the e= query parameter is unauthenticated, so it may only select an endpoint
// the operator configured. It is a credential-free id, never an API base.
func TestEndpointFromIDOnlyAcceptsConfiguredEndpoints(t *testing.T) {
	cfg := cms.Config{
		Key: "k",
		Endpoints: []cms.Endpoint{
			{API: "https://primary.example.test/api.php/provide/vod/", Referer: "https://primary.example.test/", SharedID: true},
			{API: "https://mirror.example.test/api.php/provide/vod/", Referer: "https://mirror.example.test/", SharedID: true},
		},
	}
	mirror := cfg.EndpointList()[1]
	id, ok := cfg.EndpointID(mirror)
	if !ok {
		t.Fatal("EndpointID: mirror not found")
	}
	if strings.Contains(id, "mirror") || strings.Contains(id, "api.php") {
		t.Fatalf("endpoint id = %q, want an opaque credential-free value", id)
	}
	pinned, canonical := endpointFromID(cfg, id)
	if pinned.Referer != "https://mirror.example.test/" || canonical != id {
		t.Errorf("endpointFromID(%q) = referer %q / id %q, want the mirror", id, pinned.Referer, canonical)
	}
	// An API base is not an id; a forged value selects nothing.
	if forged, canonical := endpointFromID(cfg, "https://evil.example.test/api.php/provide/vod/"); forged.Referer != cfg.Referer || canonical != "" {
		t.Errorf("forged endpoint selected referer %q / id %q, want the site default", forged.Referer, canonical)
	}
	if empty, canonical := endpointFromID(cfg, ""); empty.Referer != cfg.Referer || canonical != "" {
		t.Errorf("empty id selected referer %q, want the site default", empty.Referer)
	}
}

// TestStablePlaybackFetchesTheLineWithItsEndpointsReferer covers the stable
// /hls?tmdb= entry: the search answered through a mirror, and the playlist and
// segment requests for the selected line carry that mirror's Referer.
func TestStablePlaybackFetchesTheLineWithItsEndpointsReferer(t *testing.T) {
	site := &fakeSite{
		key:         "mirror",
		wantReferer: mirrorReferer,
		items: []fakeItem{{
			vodID: 70, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)

	mirror := fixture.sites.cmsConfig("mirror")
	dead := deadEndpointURL(t)
	mirror.Endpoints = []cms.Endpoint{
		{API: dead + "/api.php/provide/vod/", Referer: "https://blocked.example.test/", SharedID: true},
		{API: mirror.API, Referer: mirrorReferer, SharedID: true},
	}
	fixture.server.Sites = []cms.Config{mirror}
	fixture.server.Resolve = func(key string) (cms.Config, bool) {
		if key == "mirror" {
			return mirror, true
		}
		return cms.Config{}, false
	}

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "mirror|70|") {
		t.Errorf("X-RK-Selected = %q, want the mirror site's line", got)
	}
	if misses := site.refererMisses.Load(); misses != 0 {
		t.Errorf("referer misses = %d, want 0 (every request must use the mirror domain)", misses)
	}
	if hits := site.refererHits.Load(); hits == 0 {
		t.Error("no request carried the mirror Referer; the assertion never ran")
	}
	if searches := site.searches.Load(); searches != 1 {
		t.Errorf("searches = %d, want 1 (a cooling primary is skipped)", searches)
	}
}
