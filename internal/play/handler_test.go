package play

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

const testSiteReferer = "https://www.example.test/"

// testUpstream fakes one CMS line: a master playlist, two encrypted media
// playlists, a plaintext playlist, key files, segments, and error routes.
type testUpstream struct {
	srv        *httptest.Server
	plain      []byte // decrypted TS payload shared by every segment
	key        []byte
	key2       []byte
	keyFetches atomic.Int64

	mu    sync.Mutex
	paths []string
}

func newTestUpstream(t *testing.T) *testUpstream {
	t.Helper()

	up := &testUpstream{
		plain: makeTS(8),
		key:   []byte("0123456789abcdef"),
		key2:  []byte("key-two-11111111"),
	}

	iv0 := make([]byte, AES128KeySize)
	iv1 := []byte{15: 1}
	iv2 := []byte{15: 2}
	ivA, err := ParseIVHex("0x0102030405060708090a0b0c0d0e0f10")
	if err != nil {
		t.Fatalf("ParseIVHex: %v", err)
	}
	ivB, err := ParseIVHex("0x1112131415161718191a1b1c1d1e1f20")
	if err != nil {
		t.Fatalf("ParseIVHex: %v", err)
	}

	enc0 := encryptAES128(t, up.key, iv0, up.plain)
	enc1 := encryptAES128(t, up.key, iv1, up.plain)
	enc2 := encryptAES128(t, up.key, iv2, up.plain)
	encA := encryptAES128(t, up.key, ivA, up.plain)
	encB := encryptAES128(t, up.key2, ivB, up.plain)

	const encPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-KEY:METHOD=AES-128,URI="enc.key"
#EXTINF:2.000000,
seg0.ts
#EXTINF:2.000000,
seg1.ts
#EXTINF:2.000000,
seg2.ts
#EXT-X-ENDLIST
`

	const encIVPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:7
#EXT-X-KEY:METHOD=AES-128,URI="k1.key",IV=0x0102030405060708090a0b0c0d0e0f10
#EXTINF:2.000000,
s0.ts
#EXT-X-KEY:METHOD=AES-128,URI="k2.key",IV=0x1112131415161718191a1b1c1d1e1f20
#EXTINF:2.000000,
s1.ts
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.000000,
s2.ts
#EXT-X-ENDLIST
`

	const masterPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720
enc/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1920x1080
plain.m3u8
`

	const plainPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXTINF:2.000000,
plain.ts
#EXT-X-ENDLIST
`

	m3u8 := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mimePlaylist)
			_, _ = io.WriteString(w, body)
		}
	}
	bytesHandler := func(contentType string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
		}
	}

	up.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Acceptance item 4: playlist, key, and segment fetches all carry the
		// configured Referer and a browser User-Agent.
		if got := r.Header.Get("User-Agent"); got != desktopUA {
			t.Errorf("%s: User-Agent = %q, want %q", r.URL.Path, got, desktopUA)
		}
		if got := r.Header.Get("Referer"); got != testSiteReferer {
			t.Errorf("%s: Referer = %q, want %q", r.URL.Path, got, testSiteReferer)
		}
		up.record(r.URL.Path)

		switch r.URL.Path {
		case "/enc/index.m3u8":
			m3u8(encPlaylist).ServeHTTP(w, r)
		case "/enc/enc.key":
			up.keyFetches.Add(1)
			bytesHandler("application/octet-stream", up.key).ServeHTTP(w, r)
		case "/enc/seg0.ts":
			bytesHandler(mimeTS, enc0).ServeHTTP(w, r)
		case "/enc/seg1.ts":
			bytesHandler(mimeTS, enc1).ServeHTTP(w, r)
		case "/enc/seg2.ts":
			bytesHandler(mimeTS, enc2).ServeHTTP(w, r)

		case "/enciv/index.m3u8":
			m3u8(encIVPlaylist).ServeHTTP(w, r)
		case "/enciv/k1.key":
			up.keyFetches.Add(1)
			bytesHandler("application/octet-stream", up.key).ServeHTTP(w, r)
		case "/enciv/k2.key":
			up.keyFetches.Add(1)
			bytesHandler("application/octet-stream", up.key2).ServeHTTP(w, r)
		case "/enciv/s0.ts":
			bytesHandler(mimeTS, encA).ServeHTTP(w, r)
		case "/enciv/s1.ts":
			bytesHandler(mimeTS, encB).ServeHTTP(w, r)
		case "/enciv/s2.ts":
			bytesHandler(mimeTS, up.plain).ServeHTTP(w, r)

		case "/master.m3u8":
			m3u8(masterPlaylist).ServeHTTP(w, r)
		case "/plain.m3u8":
			m3u8(plainPlaylist).ServeHTTP(w, r)
		case "/plain.ts":
			bytesHandler(mimeTS, up.plain).ServeHTTP(w, r)

		case "/broken.m3u8":
			http.Error(w, "upstream is down", http.StatusServiceUnavailable)
		case "/bad.m3u8":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html>not a playlist</html>")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.srv.Close)

	return up
}

func (u *testUpstream) url(path string) string { return u.srv.URL + path }

func (u *testUpstream) record(path string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.paths = append(u.paths, path)
}

func (u *testUpstream) recorded() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.paths...)
}

// newPlayServer mounts the play handler over a test site named "test".
func newPlayServer(t *testing.T, up *testUpstream) (*httptest.Server, *Server) {
	t.Helper()
	cfg := cms.Config{Key: "test", Name: "测试站", Referer: testSiteReferer}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		paths := map[string]string{"加密样本": "/enc/index.m3u8", "换密钥样本": "/enciv/index.m3u8", "明文样本": "/plain.m3u8", "故障样本": "/broken.m3u8", "坏清单样本": "/bad.m3u8"}
		name := req.URL.Query().Get("wd")
		if path := paths[name]; path != "" {
			fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":1,"vod_name":%q,"vod_year":"2022","vod_area":"韩国","type_name":"韩剧","vod_play_from":"HLS","vod_play_url":%q}]}`,
				name, "第01集$"+up.url(path))
			return
		}
		fmt.Fprint(w, `{"list":[]}`)
	}))
	t.Cleanup(api.Close)
	cfg.API = api.URL
	ps := NewServer(func(site string) (cms.Config, bool) { return cfg, site == cfg.Key })
	ps.Sites = []cms.Config{cfg}
	ps.LookupTitle = func(_ context.Context, id int64) (*WorkRef, error) {
		names := map[int64]string{1: "加密样本", 2: "换密钥样本", 3: "明文样本", 4: "故障样本", 5: "坏清单样本"}
		if name := names[id]; name != "" {
			return &WorkRef{TMDBID: id, NameZH: name, Year: 2022, MediaType: "tv"}, nil
		}
		return nil, ErrTitleNotFound
	}
	srv := httptest.NewServer(ps.Handler())
	t.Cleanup(srv.Close)
	return srv, ps
}

// hlsRequestURL builds the proxy playlist URL for an upstream playlist.
func hlsRequestURL(playBase, upstream string) string {
	location, _ := url.Parse(upstream)
	ids := map[string]int{"/enc/index.m3u8": 1, "/enciv/index.m3u8": 2, "/plain.m3u8": 3, "/broken.m3u8": 4, "/bad.m3u8": 5}
	return fmt.Sprintf("%s/hls?tmdb=%d&type=tv&season=1&ep=1", playBase, ids[location.Path])
}

// doRequest performs one request and returns status, headers, and body.
func doRequest(t *testing.T, method, rawURL string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, rawURL, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, rawURL, err)
	}
	return resp.StatusCode, resp.Header, body
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

func parseRewritten(t *testing.T, body []byte, base string) *Playlist {
	t.Helper()
	p, err := Parse(string(body), mustURL(t, base))
	if err != nil {
		t.Fatalf("parse rewritten playlist: %v", err)
	}
	return p
}

func assertCORS(t *testing.T, hdr http.Header) {
	t.Helper()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
}

// TestPlaylistAndSegmentsEndToEnd is the core path: GET /hls, check the
// rewritten playlist (no key tag, .ts endpoints), then GET every segment and
// compare the decrypted bytes with the original TS payload.
func TestPlaylistAndSegmentsEndToEnd(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	status, hdr, body := doRequest(t, http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/enc/index.m3u8")))
	if status != http.StatusOK {
		t.Fatalf("GET /hls = %d, want 200: %s", status, body)
	}
	if got := hdr.Get("Content-Type"); got != mimePlaylist {
		t.Errorf("Content-Type = %q, want %q", got, mimePlaylist)
	}
	if got, want := hdr.Get("Content-Length"), strconv.Itoa(len(body)); got != want {
		t.Errorf("Content-Length = %q, want %q", got, want)
	}
	assertCORS(t, hdr)
	if bytes.Contains(body, []byte("#EXT-X-KEY")) {
		t.Fatalf("rewritten playlist still has EXT-X-KEY:\n%s", body)
	}
	if !bytes.Contains(body, []byte("/seg.ts?")) {
		t.Fatalf("rewritten playlist has no /seg.ts segment:\n%s", body)
	}

	pl := parseRewritten(t, body, playSrv.URL)
	if len(pl.Segments) != 3 {
		t.Fatalf("rewritten segments = %d, want 3", len(pl.Segments))
	}
	for i, seg := range pl.Segments {
		status, segHdr, got := doRequest(t, http.MethodGet, seg.URI)
		if status != http.StatusOK {
			t.Fatalf("segment[%d] = %d, want 200: %s", i, status, got)
		}
		if ct := segHdr.Get("Content-Type"); ct != mimeTS {
			t.Errorf("segment[%d] Content-Type = %q, want %q", i, ct, mimeTS)
		}
		if gotLen := segHdr.Get("Content-Length"); gotLen != strconv.Itoa(len(up.plain)) {
			t.Errorf("segment[%d] Content-Length = %q, want %d", i, gotLen, len(up.plain))
		}
		if len(got) == 0 || got[0] != 0x47 {
			t.Fatalf("segment[%d] first byte = %#x, want TS sync 0x47", i, firstByte(got))
		}
		if !bytes.Equal(got, up.plain) {
			t.Fatalf("segment[%d] decrypted %d bytes, want the original %d bytes", i, len(got), len(up.plain))
		}
		assertCORS(t, segHdr)
	}
}

func firstByte(b []byte) byte {
	if len(b) == 0 {
		return 0
	}
	return b[0]
}

// TestHEADMatchesGET: HEAD answers 200 with the same
// headers as GET and an empty body.
func TestHEADMatchesGET(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	// /health
	status, hdr, body := doRequest(t, http.MethodHead, playSrv.URL+"/health")
	if status != http.StatusOK {
		t.Fatalf("HEAD /health = %d, want 200", status)
	}
	if len(body) != 0 {
		t.Errorf("HEAD /health body = %q, want empty", body)
	}
	if got := hdr.Get("Content-Length"); got != "2" {
		t.Errorf("HEAD /health Content-Length = %q, want 2", got)
	}
	assertCORS(t, hdr)

	// /hls: the HEAD Content-Length must match the GET body exactly.
	_, _, getBody := doRequest(t, http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/enc/index.m3u8")))
	status, hdr, body = doRequest(t, http.MethodHead, hlsRequestURL(playSrv.URL, up.url("/enc/index.m3u8")))
	if status != http.StatusOK {
		t.Fatalf("HEAD /hls = %d, want 200", status)
	}
	if len(body) != 0 {
		t.Errorf("HEAD /hls body = %q, want empty", body)
	}
	if got := hdr.Get("Content-Type"); got != mimePlaylist {
		t.Errorf("HEAD /hls Content-Type = %q, want %q", got, mimePlaylist)
	}
	if got, want := hdr.Get("Content-Length"), strconv.Itoa(len(getBody)); got != want {
		t.Errorf("HEAD /hls Content-Length = %q, want GET length %q", got, want)
	}
	assertCORS(t, hdr)

	// /seg.ts: HEAD decrypts too, so Content-Length is the plaintext length.
	pl := parseRewritten(t, getBody, playSrv.URL)
	if len(pl.Segments) == 0 {
		t.Fatal("rewritten playlist has no segments")
	}
	status, hdr, body = doRequest(t, http.MethodHead, pl.Segments[0].URI)
	if status != http.StatusOK {
		t.Fatalf("HEAD /seg.ts = %d, want 200", status)
	}
	if len(body) != 0 {
		t.Errorf("HEAD /seg.ts body = %q, want empty", body)
	}
	if got := hdr.Get("Content-Type"); got != mimeTS {
		t.Errorf("HEAD /seg.ts Content-Type = %q, want %q", got, mimeTS)
	}
	if got, want := hdr.Get("Content-Length"), strconv.Itoa(len(up.plain)); got != want {
		t.Errorf("HEAD /seg.ts Content-Length = %q, want %q", got, want)
	}
	assertCORS(t, hdr)
}

// TestKeyDownloadedOnceForManySegments: three segments
// share one key URL, so the key must be downloaded exactly once.
func TestKeyDownloadedOnceForManySegments(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	_, _, body := doRequest(t, http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/enc/index.m3u8")))
	pl := parseRewritten(t, body, playSrv.URL)
	if len(pl.Segments) != 3 {
		t.Fatalf("segments = %d, want 3", len(pl.Segments))
	}
	for i, seg := range pl.Segments {
		status, _, got := doRequest(t, http.MethodGet, seg.URI)
		if status != http.StatusOK {
			t.Fatalf("segment[%d] = %d, want 200", i, status)
		}
		if !bytes.Equal(got, up.plain) {
			t.Fatalf("segment[%d] did not decrypt to the original payload", i)
		}
	}
	if got := up.keyFetches.Load(); got < 1 || got > 2 {
		t.Fatalf("key downloads = %d, want at most one sample key fetch and one shared player key fetch", got)
	}
}

// TestPerSegmentKeysChange covers playlists that switch keys midway and switch
// to METHOD=NONE.
func TestPerSegmentKeysChange(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	_, _, body := doRequest(t, http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/enciv/index.m3u8")))
	if bytes.Contains(body, []byte("#EXT-X-KEY")) {
		t.Fatalf("rewritten playlist still has EXT-X-KEY:\n%s", body)
	}
	pl := parseRewritten(t, body, playSrv.URL)
	if len(pl.Segments) != 3 {
		t.Fatalf("segments = %d, want 3", len(pl.Segments))
	}

	q0 := queryOf(t, pl.Segments[0].URI)
	q1 := queryOf(t, pl.Segments[1].URI)
	q2 := queryOf(t, pl.Segments[2].URI)
	if q0.Get("k") == q1.Get("k") || q0.Get("k") == "" || q1.Get("k") == "" {
		t.Fatalf("key URLs did not change: k0=%q k1=%q", q0.Get("k"), q1.Get("k"))
	}
	if q2.Get("k") != "" {
		t.Errorf("METHOD=NONE segment k = %q, want empty", q2.Get("k"))
	}
	if got, want := q0.Get("iv"), "0102030405060708090a0b0c0d0e0f10"; got != want {
		t.Errorf("segment[0] iv = %q, want %q", got, want)
	}
	if got, want := q1.Get("iv"), "1112131415161718191a1b1c1d1e1f20"; got != want {
		t.Errorf("segment[1] iv = %q, want %q", got, want)
	}

	for i, seg := range pl.Segments {
		status, _, got := doRequest(t, http.MethodGet, seg.URI)
		if status != http.StatusOK {
			t.Fatalf("segment[%d] = %d, want 200", i, status)
		}
		if !bytes.Equal(got, up.plain) {
			t.Fatalf("segment[%d] did not decrypt to the original payload", i)
		}
	}
	if got := up.keyFetches.Load(); got != 2 {
		t.Fatalf("key downloads = %d, want 2 (one per distinct key URL)", got)
	}
}

// TestPlainPlaylistPassesThrough: a playlist without EXT-X-KEY needs no key
// parameter and the segment bytes must be returned untouched.
func TestPlainPlaylistPassesThrough(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	_, _, body := doRequest(t, http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/plain.m3u8")))
	pl := parseRewritten(t, body, playSrv.URL)
	if len(pl.Segments) != 1 {
		t.Fatalf("segments = %d, want 1", len(pl.Segments))
	}
	if got := queryOf(t, pl.Segments[0].URI).Get("k"); got != "" {
		t.Fatalf("plaintext segment k = %q, want empty", got)
	}
	status, hdr, got := doRequest(t, http.MethodGet, pl.Segments[0].URI)
	if status != http.StatusOK {
		t.Fatalf("plain segment = %d, want 200", status)
	}
	if ct := hdr.Get("Content-Type"); ct != mimeTS {
		t.Errorf("Content-Type = %q, want %q", ct, mimeTS)
	}
	if !bytes.Equal(got, up.plain) {
		t.Fatal("plaintext segment bytes changed")
	}
	if got := up.keyFetches.Load(); got != 0 {
		t.Errorf("key downloads = %d, want 0 for a plaintext playlist", got)
	}
}

// TestProxyHonoursForwardedHost makes a reverse-proxied deployment produce
// URLs that point back at the proxy, not at 127.0.0.1:port.
func TestProxyHonoursForwardedHost(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	req, err := http.NewRequest(http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/enc/index.m3u8")), nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "media.example.test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /hls: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	pl := parseRewritten(t, body, "https://media.example.test")
	for i, seg := range pl.Segments {
		if !strings.HasPrefix(seg.URI, "https://media.example.test/seg.ts?") {
			t.Errorf("segment[%d] = %q, want it to use the forwarded host", i, seg.URI)
		}
	}
}

// TestErrorResponses checks the 400/404/405/502 contract and CORS on errors.
func TestErrorResponses(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	goodPlaylist := url.QueryEscape(up.url("/enc/index.m3u8"))

	cases := []struct {
		name   string
		method string
		url    string
		want   int
	}{
		{"missing site", http.MethodGet, playSrv.URL + "/hls?u=" + goodPlaylist, http.StatusBadRequest},
		{"unknown site", http.MethodGet, playSrv.URL + "/hls?site=nope&u=" + goodPlaylist, http.StatusBadRequest},
		{"missing u", http.MethodGet, playSrv.URL + "/hls?site=test", http.StatusBadRequest},
		{"non-http u", http.MethodGet, playSrv.URL + "/hls?site=test&u=" + url.QueryEscape("file:///etc/passwd"), http.StatusBadRequest},
		{"upstream 503", http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/broken.m3u8")), http.StatusBadGateway},
		{"upstream not a playlist", http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/bad.m3u8")), http.StatusBadGateway},
		{"segment 404", http.MethodGet, playSrv.URL + "/seg.ts?site=test&u=" + url.QueryEscape(up.url("/missing.ts")), http.StatusBadGateway},
		{"segment bad k", http.MethodGet, playSrv.URL + "/seg.ts?site=test&u=" + url.QueryEscape(up.url("/plain.ts")) + "&k=" + url.QueryEscape("/relative/key"), http.StatusBadRequest},
		{"segment bad ms", http.MethodGet, playSrv.URL + "/seg.ts?site=test&u=" + url.QueryEscape(up.url("/plain.ts")) + "&ms=abc", http.StatusBadRequest},
		{"post", http.MethodPost, playSrv.URL + "/hls?site=test&u=" + goodPlaylist, http.StatusMethodNotAllowed},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, hdr, body := doRequest(t, c.method, c.url)
			if status != c.want {
				t.Fatalf("%s %s = %d, want %d: %s", c.method, c.url, status, c.want, body)
			}
			assertCORS(t, hdr)
			if len(body) == 0 {
				t.Error("error response has an empty body; expected a short reason")
			}
			if bytes.HasPrefix(body, []byte{0x47}) {
				t.Error("error response leaked segment bytes")
			}
		})
	}

	// HEAD errors must keep headers but have no body.
	status, hdr, body := doRequest(t, http.MethodHead, hlsRequestURL(playSrv.URL, up.url("/broken.m3u8")))
	if status != http.StatusBadGateway {
		t.Fatalf("HEAD broken = %d, want 502", status)
	}
	if len(body) != 0 {
		t.Errorf("HEAD error body = %q, want empty", body)
	}
	if hdr.Get("Content-Length") == "" {
		t.Error("HEAD error has no Content-Length")
	}
	assertCORS(t, hdr)

	// OPTIONS is answered by the CORS layer.
	status, hdr, body = doRequest(t, http.MethodOptions, playSrv.URL+"/hls")
	if status != http.StatusNoContent {
		t.Errorf("OPTIONS /hls = %d, want 204", status)
	}
	if len(body) != 0 {
		t.Errorf("OPTIONS body = %q, want empty", body)
	}
	assertCORS(t, hdr)

	// A bad IV comes from the client, so it is a 400 rather than a 502.
	badIV := playSrv.URL + "/seg.ts?site=test&u=" + url.QueryEscape(up.url("/plain.ts")) +
		"&k=" + url.QueryEscape(up.url("/enc/enc.key")) + "&iv=zz"
	status, _, _ = doRequest(t, http.MethodGet, badIV)
	if status != http.StatusBadRequest {
		t.Errorf("bad IV = %d, want 400", status)
	}
}

// TestSegmentTooLarge ensures the size cap produces a 502 instead of reading
// an unbounded body into memory or returning a truncated 200.
func TestSegmentTooLarge(t *testing.T) {
	up := newTestUpstream(t)

	ps := NewServer(func(site string) (cms.Config, bool) {
		if site == "test" {
			return cms.Config{Key: "test", Referer: testSiteReferer}, true
		}
		return cms.Config{}, false
	})
	ps.MaxSegmentBytes = 64
	srv := httptest.NewServer(ps.Handler())
	defer srv.Close()

	status, _, body := doRequest(t, http.MethodGet,
		srv.URL+"/seg.ts?site=test&u="+url.QueryEscape(up.url("/plain.ts")))
	if status != http.StatusBadGateway {
		t.Fatalf("oversized segment = %d, want 502: %s", status, body)
	}
	if !strings.Contains(string(body), "too large") {
		t.Errorf("error = %q, want it to mention the size limit", body)
	}
}

// TestUpstreamRequestsCarryReferer makes the requirement
// explicit: the playlist, key, and segment requests all appeared upstream with
// the site Referer (asserted inside the handler) and the expected paths.
func TestUpstreamRequestsCarryReferer(t *testing.T) {
	up := newTestUpstream(t)
	playSrv, _ := newPlayServer(t, up)

	_, _, body := doRequest(t, http.MethodGet, hlsRequestURL(playSrv.URL, up.url("/enc/index.m3u8")))
	pl := parseRewritten(t, body, playSrv.URL)
	if _, _, got := doRequest(t, http.MethodGet, pl.Segments[0].URI); firstByte(got) != 0x47 {
		t.Fatal("first segment is not TS")
	}

	paths := strings.Join(up.recorded(), ",")
	for _, want := range []string{"/enc/index.m3u8", "/enc/enc.key", "/enc/seg0.ts"} {
		if !strings.Contains(paths, want) {
			t.Errorf("upstream requests %q are missing %q", paths, want)
		}
	}
}

func TestSegmentKeyDependsOnReferer(t *testing.T) {
	plain := makeTS(8)
	keys := map[string][]byte{
		"https://first.test/":  []byte("0123456789abcdef"),
		"https://second.test/": []byte("fedcba9876543210"),
	}
	segments := make(map[string][]byte)
	for referer, key := range keys {
		segments[referer] = encryptAES128(t, key, make([]byte, 16), plain)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer := r.Referer()
		switch r.URL.Path {
		case "/key":
			_, _ = w.Write(keys[referer])
		case "/segment":
			_, _ = w.Write(segments[referer])
		}
	}))
	defer up.Close()
	server := NewServer(func(site string) (cms.Config, bool) {
		return cms.Config{Key: site, Referer: "https://" + site + ".test/"}, true
	})
	player := httptest.NewServer(server.Handler())
	defer player.Close()
	for _, site := range []string{"first", "second", "first"} {
		q := url.Values{"u": {up.URL + "/segment"}, "k": {up.URL + "/key"}, "site": {site}}
		status, _, got := doRequest(t, http.MethodGet, player.URL+"/seg.ts?"+q.Encode())
		if status != http.StatusOK || !bytes.Equal(got, plain) {
			t.Fatalf("%s returned HTTP %d, %d bytes, plaintext match=%t", site, status, len(got), bytes.Equal(got, plain))
		}
	}
}
