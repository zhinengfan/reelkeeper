package play

// Endpoint-scoped line failure memory.
//
// Two API endpoints of one stable site key can return the same vod/line/episode
// from different CDNs with different Referers. A real segment failure at one of
// them must demote only that endpoint's line; the other endpoint's identical
// identity stays available (the shared vod_id says nothing about CDN health).
// The ln= shape stays site|vod|line|episode for compatibility; the endpoint scope
// is the credential-free e= id (Config.EndpointToken) appended only to the
// in-memory key.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

func memoryTestEndpoint(server *httptest.Server) cms.Endpoint {
	return cms.Endpoint{
		API:      server.URL + "/api.php/provide/vod/",
		Referer:  server.URL + "/",
		SharedID: true,
	}
}

// TestLineMemoryKeyScopesKnownEndpoints pins the key composition and its
// compatibility: ln= keeps its old shape, while the in-memory key appends the
// endpoint token so two endpoints never share a health record.
func TestLineMemoryKeyScopesKnownEndpoints(t *testing.T) {
	endpointA := cms.Endpoint{API: "https://a.example.test/api.php/provide/vod/", Referer: "https://a.example.test/"}
	endpointB := cms.Endpoint{API: "https://b.example.test/api.php/provide/vod/", Referer: "https://b.example.test/"}
	line := candidateLine{Site: "site", VodID: 42, LineName: "主线", EpisodeName: "第01集", Endpoint: endpointA}

	legacy := lineKey(line)
	if legacy != "site|42|主线|第01集" {
		t.Fatalf("ln= identity changed: %q (old playlists must keep working)", legacy)
	}
	if !validLineKey(legacy) {
		t.Fatalf("legacy ln= %q must still be accepted", legacy)
	}
	keyA := lineMemoryKey(line)
	if keyA != legacy+"|"+cms.EndpointToken(endpointA) {
		t.Fatalf("memory key = %q, want ln + endpoint token", keyA)
	}

	sameEndpoint := line
	sameEndpoint.URL = "https://cdn-a.example.test/other.m3u8" // same endpoint, a re-resolved URL
	if got := lineMemoryKey(sameEndpoint); got != keyA {
		t.Errorf("same endpoint, different URL: key = %q, want %q", got, keyA)
	}

	other := line
	other.Endpoint = endpointB
	if got := lineMemoryKey(other); got == keyA {
		t.Errorf("two endpoints share a memory key %q", got)
	}

	noEndpoint := line
	noEndpoint.Endpoint = cms.Endpoint{}
	if got := lineMemoryKey(noEndpoint); got != legacy {
		t.Errorf("a line without a recorded endpoint must use the legacy key, got %q", got)
	}
	if got := scopedLineKey(legacy, ""); got != legacy {
		t.Errorf("scopedLineKey without an endpoint = %q, want %q", got, legacy)
	}
}

// TestLineHealthIsNotSharedAcrossEndpoints covers the failure-memory judgement
// directly: a recorded failure for endpoint A's line neither demotes endpoint B's
// identical identity nor disappears for A itself.
func TestLineHealthIsNotSharedAcrossEndpoints(t *testing.T) {
	endpointA := cms.Endpoint{API: "https://a.example.test/api.php/provide/vod/", Referer: "https://a.example.test/"}
	endpointB := cms.Endpoint{API: "https://b.example.test/api.php/provide/vod/", Referer: "https://b.example.test/"}
	site := func(endpoint cms.Endpoint) candidateLine {
		return candidateLine{Site: "site", VodID: 42, LineName: "主线", EpisodeName: "第01集",
			URL: "https://cdn.example.test/e1.m3u8", Endpoint: endpoint}
	}
	server := NewServer(nil)
	server.Playback = defaultPlaybackRules()
	_ = server.Handler() // mount-time cache init

	server.cache.noteFailure(lineMemoryKey(site(endpointA)), failClassSampleFailed)
	server.cache.noteFailure(lineMemoryKey(site(endpointA)), failClassSampleFailed)

	stateA := server.lineState(site(endpointA))
	stateB := server.lineState(site(endpointB))
	if stateA.Failures != 2 {
		t.Errorf("endpoint A failures = %d, want 2 (same endpoint must keep its record)", stateA.Failures)
	}
	if stateB.Failures != 0 {
		t.Errorf("endpoint B failures = %d, want 0 (another endpoint's CDN is not evidence)", stateB.Failures)
	}

	metrics := lineMetrics{Line: site(endpointA), PlaylistOK: true, PlaylistURL: "https://cdn.example.test/e1.m3u8", Sampled: true}
	if got := availabilityOf(metrics, stateA); got != availabilityFailed {
		t.Errorf("endpoint A availability = %v, want known-bad", got)
	}
	metricsB := metrics
	metricsB.Line = site(endpointB)
	if got := availabilityOf(metricsB, stateB); got == availabilityFailed {
		t.Errorf("endpoint B availability = %v, want not failed", got)
	}
}

// endpointMemoryFixture fakes one CMS site with two mirrors A and B. Both return
// the same work/vod/line/episode, but each points at its own CDN. A can be
// switched to answer 403 so the search fails over to B.
type endpointMemoryFixture struct {
	server  *Server
	handler http.Handler
	web     *httptest.Server

	endpointA, endpointB cms.Endpoint
	aForbidden           *atomic.Bool
	aSegmentFailed       *atomic.Bool
	aSegment             *atomic.Int64
	bSegments            *atomic.Int64
	ts                   []byte
}

func newEndpointMemoryFixture(t *testing.T) *endpointMemoryFixture {
	t.Helper()
	f := &endpointMemoryFixture{
		aForbidden:     &atomic.Bool{},
		aSegmentFailed: &atomic.Bool{},
		aSegment:       &atomic.Int64{},
		bSegments:      &atomic.Int64{},
		ts:             makeTS(10),
	}

	item := func(host, path string) string {
		return fmt.Sprintf(`{"code":1,"list":[{
			"vod_id": 4242, "vod_name": "谷雨", "vod_year": "2017", "vod_area": "韩国", "vod_class": "韩剧",
			"vod_play_from": "主线", "vod_play_url": "第01集$http://%s%s"}]}`, host, path)
	}
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg1.ts\n#EXT-X-ENDLIST\n"

	aServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api.php/provide/vod/"):
			if f.aForbidden.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("<html>Just a moment...</html>"))
				return
			}
			_, _ = w.Write([]byte(item(r.Host, "/cdn-a/index.m3u8")))
		case r.URL.Path == "/cdn-a/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlist))
		case r.URL.Path == "/cdn-a/seg1.ts":
			f.aSegment.Add(1)
			if f.aSegmentFailed.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(f.ts)
		default:
			http.NotFound(w, r)
		}
	}))
	bServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api.php/provide/vod/"):
			_, _ = w.Write([]byte(item(r.Host, "/cdn-b/index.m3u8")))
		case r.URL.Path == "/cdn-b/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlist))
		case r.URL.Path == "/cdn-b/seg1.ts":
			f.bSegments.Add(1)
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(f.ts)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(aServer.Close)
	t.Cleanup(bServer.Close)

	f.endpointA = memoryTestEndpoint(aServer)
	f.endpointB = memoryTestEndpoint(bServer)
	siteCfg := cms.Config{
		Key:       "mirror",
		Name:      "镜像站",
		Endpoints: []cms.Endpoint{f.endpointA, f.endpointB},
		Timeout:   2 * time.Second,
	}
	f.server = NewServer(func(key string) (cms.Config, bool) {
		if key == "mirror" {
			return siteCfg, true
		}
		return cms.Config{}, false
	})
	f.server.Sites = []cms.Config{siteCfg}
	f.server.LookupTitle = func(context.Context, int64) (*WorkRef, error) {
		work := WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "谷雨", Year: 2017}
		return &work, nil
	}
	f.server.Playback = defaultPlaybackRules()
	f.handler = f.server.Handler()
	f.web = httptest.NewServer(f.handler)
	t.Cleanup(f.web.Close)
	return f
}

// line builds the candidate identity both endpoints return (same
// site/vod/line/episode, different Endpoint).
func (f *endpointMemoryFixture) line(endpoint cms.Endpoint) candidateLine {
	return candidateLine{
		Site: "mirror", VodID: 4242, LineName: "主线", EpisodeName: "第01集",
		URL: "https://cdn.example.test/index.m3u8", Endpoint: endpoint,
	}
}

// get performs one request against the mounted handler.
func (f *endpointMemoryFixture) get(t *testing.T, rawURL string) *httptest.ResponseRecorder {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %q: %v", rawURL, err)
	}
	req := httptest.NewRequest(http.MethodGet, parsed.RequestURI(), nil)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

// TestSegmentFailureDoesNotPolluteAnotherEndpointsLine is the cross-endpoint
// contract, end to end:
//
//	click 1  → endpoint A answers, its line is served; A's CDN fails the segment
//	click 2  → the cached A line is known-bad; A's API answers 403 (cooled), so
//	           the search fails over to B and B's identical identity is served
//	           with its own CDN, not demoted by A's failure.
func TestSegmentFailureDoesNotPolluteAnotherEndpointsLine(t *testing.T) {
	f := newEndpointMemoryFixture(t)

	first := f.get(t, "/hls?tmdb=100&type=tv&season=1&ep=1")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	firstPlaylist, err := Parse(first.Body.String(), nil)
	if err != nil {
		t.Fatalf("parse first playlist: %v", err)
	}
	if len(firstPlaylist.Segments) == 0 {
		t.Fatal("first playlist has no segments")
	}
	segmentURL := firstPlaylist.Segments[0].URI
	if !strings.Contains(segmentURL, "e=") {
		t.Fatalf("segment URL carries no endpoint id: %s", segmentURL)
	}

	// A real segment failure at endpoint A (500), requested as the player would.
	f.aSegmentFailed.Store(true)
	segRec := f.get(t, segmentURL)
	if segRec.Code != http.StatusBadGateway {
		t.Fatalf("segment = %d, want 502: %s", segRec.Code, segRec.Body.String())
	}
	if f.aSegment.Load() == 0 {
		t.Fatal("endpoint A's CDN was never asked for the segment")
	}

	// The failure is recorded for A's line only.
	lineA := f.line(f.endpointA)
	if got := f.server.lineState(lineA).Failures; got == 0 {
		t.Fatalf("endpoint A line has no failure record after a 500 segment")
	}
	lineB := f.line(f.endpointB)
	if got := f.server.lineState(lineB).Failures; got != 0 {
		t.Fatalf("endpoint B line picked up A's failure (%d), endpoints must be isolated", got)
	}

	// Endpoint A's API starts refusing (the CF 403 shape); the cached A line is
	// known-bad, so the next selection must drop the entry, fail over to B, and
	// serve B's own CDN.
	f.aForbidden.Store(true)
	f.server.cms.ExpireResults(2 * f.server.Playback.EffectiveCacheTTL())
	second := f.get(t, "/hls?tmdb=100&type=tv&season=1&ep=1")
	if second.Code != http.StatusOK {
		t.Fatalf("second request = %d, want 200: %s", second.Code, second.Body.String())
	}
	secondPlaylist, err := Parse(second.Body.String(), nil)
	if err != nil {
		t.Fatalf("parse second playlist: %v", err)
	}
	if len(secondPlaylist.Segments) == 0 {
		t.Fatal("second playlist has no segments")
	}
	upstream := queryOf(t, secondPlaylist.Segments[0].URI).Get("u")
	if !strings.Contains(upstream, "/cdn-b/") {
		t.Errorf("second request serves %q, want endpoint B's CDN (A's failure must not demote B)", upstream)
	}
	if got := second.Header().Get("X-RK-Cache"); got != "miss" {
		t.Errorf("second cache = %q, want miss (the A line was known-bad)", got)
	}
	if f.bSegments.Load() == 0 {
		t.Error("endpoint B's CDN was never sampled/served")
	}
}
