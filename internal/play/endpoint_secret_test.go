package play

// CMS endpoint identity and secrets on the playback wire.
//
// A CMS API base may carry an API key as a query parameter,
// and upstream playlist/segment URLs are commonly signed. Client-visible URLs
// therefore carry only a credential-free endpoint id (e=<hash>), never the API
// base or the Referer; the server resolves that id against the configured site.
// These tests wire a whole master → variant → segment → key chain through /hls,
// /hls?u= and /seg.ts and assert both ends: every upstream request uses the
// mirror's Referer, and no response (or play.failed event) contains the API key,
// the API path or the upstream error body.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

const (
	secretAPIKey  = "SECRET-API-KEY"
	secretReferer = "https://mirror.example.test/"
)

// secretPlaylistFixture is one CMS site whose API base carries an API key and
// whose CDN serves an AES-128 master → variant → segment → key chain. Every
// upstream request must carry secretReferer.
type secretPlaylistFixture struct {
	server *httptest.Server
	key    []byte
	iv     string
	plain  []byte

	mu       sync.Mutex
	referers map[string][]string
}

func newSecretPlaylistFixture(t *testing.T) *secretPlaylistFixture {
	t.Helper()
	fixture := &secretPlaylistFixture{
		key:      []byte("0123456789abcdef"),
		iv:       "0x000102030405060708090a0b0c0d0e0f",
		plain:    makeTS(40),
		referers: make(map[string][]string),
	}
	ivBytes, err := ParseIVHex(fixture.iv)
	if err != nil {
		t.Fatalf("ParseIVHex: %v", err)
	}
	encrypted := encryptAES128(t, fixture.key, ivBytes, fixture.plain)

	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		fixture.referers[r.URL.Path] = append(fixture.referers[r.URL.Path], r.Header.Get("Referer"))
		fixture.mu.Unlock()

		if got := r.Header.Get("Referer"); got != secretReferer {
			t.Errorf("%s: Referer = %q, want %q", r.URL.Path, got, secretReferer)
		}

		switch {
		case strings.HasSuffix(r.URL.Path, "/api.php/provide/vod/"):
			if r.URL.Query().Get("ids") != "" {
				fmt.Fprintf(w, `{"code":1,"list":[{
					"vod_id": 4242, "vod_name": "谷雨", "vod_year": "2017", "vod_area": "韩国",
					"vod_class": "韩剧", "vod_play_from": "m3u8",
					"vod_play_url": "第01集$http://%s/cdn/master.m3u8"}]}`, r.Host)
				return
			}
			fmt.Fprintf(w, `{"code":1,"list":[{
				"vod_id": 4242, "vod_name": "谷雨", "vod_year": "2017", "vod_area": "韩国",
				"vod_class": "韩剧", "vod_play_from": "m3u8",
				"vod_play_url": "第01集$http://%s/cdn/master.m3u8"}]}`, r.Host)

		case r.URL.Path == "/cdn/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nv1/index.m3u8\n"))

		case r.URL.Path == "/cdn/v1/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
				"#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\",IV=%s\n"+
				"#EXTINF:2.0,\nseg1.ts\n#EXT-X-ENDLIST\n", fixture.iv)

		case r.URL.Path == "/cdn/v1/key.bin":
			_, _ = w.Write(fixture.key)

		case r.URL.Path == "/cdn/v1/seg1.ts":
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(encrypted)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

// apiBase is the sensitive API base: it carries the key as a query parameter.
func (f *secretPlaylistFixture) apiBase() string {
	return f.server.URL + "/api.php/provide/vod/?apikey=" + secretAPIKey
}

func (f *secretPlaylistFixture) recordedReferers(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.referers[path]...)
}

// siteConfig points one stable site key at the fixture through a blocked primary
// and the mirror endpoint (which requires secretReferer).
func (f *secretPlaylistFixture) siteConfig(deadPrimary string) cms.Config {
	return cms.Config{
		Key:  "secret",
		Name: "镜像站",
		Endpoints: []cms.Endpoint{
			{API: deadPrimary + "/api.php/provide/vod/", Referer: "https://blocked.example.test/", SharedID: true},
			{API: f.apiBase(), Referer: secretReferer, SharedID: true},
		},
		Timeout: 2 * time.Second,
	}
}

// assertNoSecrets fails when a client-visible value carries the API key, the API
// path or the mirror Referer.
func assertNoSecrets(t *testing.T, where, value string) {
	t.Helper()
	for _, leak := range []string{secretAPIKey, "apikey", "api.php", secretReferer} {
		if strings.Contains(value, leak) {
			t.Errorf("%s leaks %q: %s", where, leak, value)
		}
	}
}

// TestStablePlaybackKeepsSecretsOffTheWire covers the whole chain: the stable
// entry resolves the line through a mirror whose API base carries a key, the
// playlist handed to the player names the endpoint only by id, and the variant,
// segment and key requests all resolve back to the mirror's Referer.
func TestStablePlaybackKeepsSecretsOffTheWire(t *testing.T) {
	fixture := newSecretPlaylistFixture(t)
	dead := deadEndpointURL(t)
	siteCfg := fixture.siteConfig(dead)

	server := NewServer(func(key string) (cms.Config, bool) {
		if key == "secret" {
			return siteCfg, true
		}
		return cms.Config{}, false
	})
	server.Sites = []cms.Config{siteCfg}
	server.LookupTitle = func(context.Context, int64) (*WorkRef, error) {
		work := WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "谷雨", Year: 2017}
		return &work, nil
	}
	server.Playback = defaultPlaybackRules()
	playSrv := httptest.NewServer(server.Handler())
	t.Cleanup(playSrv.Close)

	status, _, body := doRequest(t, http.MethodGet, playSrv.URL+"/hls?tmdb=100&type=tv&season=1&ep=1")
	if status != http.StatusOK {
		t.Fatalf("GET /hls?tmdb= = %d, want 200: %s", status, body)
	}
	assertNoSecrets(t, "master playlist", string(body))
	if !strings.Contains(string(body), "e=") {
		t.Fatalf("master playlist has no endpoint id:\n%s", body)
	}

	if bytes.Contains(body, []byte("#EXT-X-KEY")) || bytes.Contains(body, []byte("#EXT-X-STREAM-INF")) {
		t.Fatalf("expected decrypted media playlist:\n%s", body)
	}

	// Follow the segment: /seg.ts must fetch both the segment and its key with the
	// mirror's Referer, then decrypt.
	media := parseRewritten(t, body, playSrv.URL)
	if len(media.Segments) == 0 {
		t.Fatal("media playlist has no segments")
	}
	segmentURL := media.Segments[0].URI
	assertNoSecrets(t, "segment URL", segmentURL)
	if !strings.Contains(segmentURL, "e=") {
		t.Errorf("segment URL = %q, want the endpoint id", segmentURL)
	}
	status, _, segment := doRequest(t, http.MethodGet, segmentURL)
	if status != http.StatusOK {
		t.Fatalf("GET /seg.ts = %d, want 200: %s", status, segment)
	}
	if !bytes.Equal(segment, fixture.plain) {
		t.Fatal("segment did not decrypt to the fixture payload")
	}

	for _, path := range []string{"/cdn/master.m3u8", "/cdn/v1/index.m3u8", "/cdn/v1/key.bin", "/cdn/v1/seg1.ts"} {
		referers := fixture.recordedReferers(path)
		if len(referers) == 0 {
			t.Errorf("%s was never requested", path)
			continue
		}
		for _, referer := range referers {
			if referer != secretReferer {
				t.Errorf("%s Referer = %q, want %q", path, referer, secretReferer)
			}
		}
	}
}

// TestFailuresDoNotLeakUpstreamBodies covers the failure path: the API key (in
// the API base and echoed in the upstream body) must not reach the player
// response or the play.failed event.
func TestFailuresDoNotLeakUpstreamBodies(t *testing.T) {
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "<html>denied for ?apikey=%s from %s</html>", secretAPIKey, secretReferer)
	}))
	t.Cleanup(denied.Close)

	deniedCfg := cms.Config{
		Key:     "denied",
		Name:    "拒绝站",
		API:     denied.URL + "/api.php/provide/vod/?apikey=" + secretAPIKey,
		Referer: secretReferer,
		Timeout: 2 * time.Second,
	}

	// Stable entry: the same failure is written as a play.failed event.
	sink := &recordingSink{}
	stable := NewServer(func(key string) (cms.Config, bool) {
		if key == "denied" {
			return deniedCfg, true
		}
		return cms.Config{}, false
	})
	stable.Sites = []cms.Config{deniedCfg}
	stable.LookupTitle = func(context.Context, int64) (*WorkRef, error) {
		work := WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "谷雨", Year: 2017}
		return &work, nil
	}
	stable.Events = sink
	stable.Playback = defaultPlaybackRules()
	stableSrv := httptest.NewServer(stable.Handler())
	t.Cleanup(stableSrv.Close)

	status, _, body := doRequest(t, http.MethodGet, stableSrv.URL+"/hls?tmdb=100&type=tv&season=1&ep=1")
	if status != http.StatusBadGateway {
		t.Fatalf("stable status = %d, want 502: %s", status, body)
	}
	assertNoSecrets(t, "stable error body", string(body))

	payloads := sink.payloads(t)
	if len(payloads) != 1 {
		t.Fatalf("events = %d, want one play.failed", len(payloads))
	}
	raw, err := json.Marshal(payloads[0])
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	assertNoSecrets(t, "play.failed payload", string(raw))
	if strings.Contains(string(raw), "denied for") {
		t.Errorf("play.failed payload leaks the upstream response: %s", raw)
	}
	if !strings.Contains(string(raw), `"site":"denied"`) {
		t.Errorf("play.failed payload does not name the site: %s", raw)
	}
}
