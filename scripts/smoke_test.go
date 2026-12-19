package scripts

// These cases pin the deployment smoke contract used to accept a running instance. The point is that a
// 200 playlist proves nothing: production served a 200 playlist whose every "segment" was a JPEG image
// (the CMS split the episode into index0.jpeg…indexN.jpeg while still answering Content-Type:
// video/mp2t); a single leading 0x47 is not MPEG-TS ("G" is 0x47 and random/text bodies start with it,
// so the sync byte must repeat every 188 bytes); fMP4 is outside what rk verifies or serves (it does
// not rewrite EXT-X-MAP), so it must be reported as out of scope, never as a pass; rk ignores Range
// (200, full body) but a Range-aware reverse proxy in front may legally answer 206 — both must be
// accepted. Fixtures speak the same HTTP shapes rk does (/health, /hls, /seg.ts), so the script runs
// end-to-end without a CMS, a registry or network access; skipped when the shell tools are missing.

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func requireSmokeTools(t *testing.T) {
	t.Helper()
	requireTools(t, "bash", "curl", "od", "head", "tr", "grep", "wc", "mktemp", "awk", "sed")
}

func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available: %v", tool, err)
		}
	}
}

// tsSegment returns n real MPEG-TS packets: 188 bytes each with a 0x47 sync
// byte and a plausible header (payload_unit_start + PID), plus binary payload.
func tsSegment(n int) []byte {
	out := make([]byte, 0, n*188)
	for i := 0; i < n; i++ {
		pkt := make([]byte, 188)
		pkt[0] = 0x47
		pkt[1] = 0x40 // payload_unit_start_indicator
		pkt[2] = 0x00 // PID 0x000 (PAT-like)
		pkt[3] = 0x10 // payload only
		for j := 4; j < 188; j++ {
			pkt[j] = byte((j*7 + i) % 251) // deterministic non-text payload
		}
		out = append(out, pkt...)
	}
	return out
}

// jpegSegment is what the broken CMS line actually served: an image.
func jpegSegment() []byte {
	body := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F'}
	return append(body, make([]byte, 9000)...)
}

// fakeTSSegment starts with 0x47 but has no 188-byte cadence: the "first byte
// is 0x47" heuristic would call this video.
func fakeTSSegment() []byte {
	body := make([]byte, 4000)
	body[0] = 0x47
	for i := 1; i < len(body); i++ {
		body[i] = 0x11
	}
	return body
}

// letterGSegment is the pathological case from review: a text body made of the
// letter "G" (0x47) repeats at 188-byte boundaries by accident.
func letterGSegment() []byte {
	return []byte(strings.Repeat("G", 600))
}

// fmp4Segment is an ISO-BMFF media segment (styp box), i.e. fMP4 — outside what
// rk verifies or serves.
func fmp4Segment() []byte {
	body := make([]byte, 8192)
	copy(body[0:4], []byte{0x00, 0x00, 0x00, 0x18}) // box size
	copy(body[4:8], []byte("styp"))
	copy(body[8:12], []byte("msdh"))
	return body
}

func playlistFor(base string, segs ...string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for _, seg := range segs {
		b.WriteString("#EXTINF:2.000000,\n")
		b.WriteString(base + seg + "\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// fmp4Playlist carries the EXT-X-MAP init segment that rk passes through
// untouched — the second reason fMP4 is out of scope.
// segQ builds the segment URL the way /hls emits it: an absolute same-origin
// {base}/seg.ts?u=<upstream>. name selects which fixture body to serve.
func segQ(base, name string) string {
	return base + "/seg.ts?u=" + name
}

func fmp4Playlist(base string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-MAP:URI=\"" + base + "/init.mp4\"\n")
	b.WriteString("#EXTINF:2.000000,\n")
	b.WriteString(base + "/seg.ts?u=fmp4\n")
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// smokeFixture serves the shapes rk speaks. hits counts every request so a test
// can prove that parameter errors are rejected before anything is fetched.
func smokeFixture(t *testing.T, healthCode int) (*httptest.Server, *int32, *int32) {
	t.Helper()
	var hits, segHits int32
	mux := http.NewServeMux()
	srv := httptest.NewUnstartedServer(mux)

	count := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			h(w, r)
		}
	}

	mux.HandleFunc("/health", count(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(healthCode)
		if healthCode == http.StatusOK {
			_, _ = w.Write([]byte("ok"))
			return
		}
		_, _ = w.Write([]byte("degraded"))
	}))

	// Segments are served the way rk does: /seg.ts?u=<upstream>, 200, full body,
	// no Range support. The `u` value picks the fixture body.
	bodies := map[string][]byte{
		"video":    tsSegment(8),
		"image":    jpegSegment(),
		"fake":     fakeTSSegment(),
		"letter-g": letterGSegment(),
		"fmp4":     fmp4Segment(),
		"short":    tsSegment(1), // 188B: too short to conclude
	}
	mux.HandleFunc("/seg.ts", count(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&segHits, 1)
		name := r.URL.Query().Get("u")
		if name == "range" {
			// A Range-aware proxy in front of rk: legal 206 answer.
			body := tsSegment(16)
			if r.Header.Get("Range") == "" {
				w.Header().Set("Content-Type", "video/mp2t")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				_, _ = w.Write(body)
				return
			}
			// bytes=0-131071 exceeds the body: return the whole thing as 206.
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body)
			return
		}
		body, ok := bodies[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(body)
	}))

	mux.HandleFunc("/hls", count(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()

		switch q.Get("tmdb") {
		case "1": // healthy new-format sample
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", segQ(srv.URL, "video"), segQ(srv.URL, "video"))))
		case "2": // the production finding: JPEG segments
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", segQ(srv.URL, "image"))))
		case "3": // no playable source
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("playback failed: search_error: no site returned a candidate\n"))
		case "4": // fake TS (leading 0x47 only)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", segQ(srv.URL, "fake"))))
		case "5": // fMP4 + EXT-X-MAP: out of rk's verified range
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(fmp4Playlist(srv.URL)))
		case "6": // legal 206 from a Range-aware proxy
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", segQ(srv.URL, "range"))))
		case "7": // body of the letter G
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", segQ(srv.URL, "letter-g"))))
		case "8": // one packet only: evidence insufficient
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", segQ(srv.URL, "short"))))
		case "10": // EXT-X-MAP playlist whose first segment happens to be real TS
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(fmp4PlaylistWithTS(srv.URL)))
		case "11": // segment on another host (localhost vs 127.0.0.1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", segQ("http://localhost"+portOf(t, srv.URL), "video"))))
		case "12": // relative segment URL: not the absolute proxy contract
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", "/seg.ts?u=video")))
		case "13": // absolute same-origin but not /seg.ts
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", srv.URL+"/other.ts")))
		case "15": // segment URL with a non-HTTP scheme
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", "ftp://127.0.0.1/seg.ts?u=video")))
		case "16": // segment URL without a host
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(playlistFor("", "http:///seg.ts?u=video")))
		case "14": // server drops the connection without a response
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("playback failed: search_error: no site returned a candidate\n"))
		}
	}))

	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &hits, &segHits
}

// portOf returns ":port" of a test server URL, so a fixture can produce a URL
// with a different host spelling that still reaches the same server.
func portOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return ":" + u.Port()
}

// fmp4PlaylistWithTS is the review finding: an EXT-X-MAP playlist whose first
// media segment is real MPEG-TS. The playlist is outside RK's support range
// regardless, so it must never be reported as a pass.
func fmp4PlaylistWithTS(base string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-MAP:URI=\"" + base + "/init.mp4\"\n")
	b.WriteString("#EXTINF:2.000000,\n")
	b.WriteString(base + "/seg.ts?u=video\n")
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// runSmoke executes the real script against base and returns its exit code and
// combined output. A non-zero exit is a value, not an error.
func runSmoke(t *testing.T, base string, samples ...string) (int, string) {
	t.Helper()
	return runSmokeArgs(t, "--base", base, samples...)
}

func runSmokeArgs(t *testing.T, baseFlag, base string, samples ...string) (int, string) {
	t.Helper()
	args := []string{"smoke.sh", baseFlag, base}
	for _, s := range samples {
		args = append(args, "--sample", s)
	}
	cmd := exec.Command("bash", args...)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), string(out)
	}
	t.Fatalf("run smoke.sh: %v (output: %s)", err, out)
	return 0, ""
}

// runSmokeFlags runs the script with arbitrary arguments (for --allow-foreign-segments).
func runSmokeFlags(t *testing.T, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"smoke.sh"}, args...)...)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), string(out)
	}
	t.Fatalf("run smoke.sh: %v (output: %s)", err, out)
	return 0, ""
}

func wantContains(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestSmokeScriptAcceptsRealTSPackets(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:1:tv:1:1")
	if rc != 0 {
		t.Fatalf("exit = %d, want 0; output:\n%s", rc, out)
	}
	wantContains(t, out, "格式符合 1", "MPEG-TS", "仅表示首片字节符合")
}

// TestSmokeScriptRejectsImageFirstSegment is the regression for the production
// finding: 200 playlist + 200 segment is not enough when the segment is an image.
func TestSmokeScriptRejectsImageFirstSegment(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:2:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2 (non-video first segment); output:\n%s", rc, out)
	}
	wantContains(t, out, "jpeg", "不能当作可播")
}

// TestSmokeScriptRejectsFakeTS: one leading 0x47 must not pass as MPEG-TS.
func TestSmokeScriptRejectsFakeTS(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:4:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2 (0x47 without 188-byte cadence); output:\n%s", rc, out)
	}
	wantContains(t, out, "188 字节包边界不成立")
}

// TestSmokeScriptRejectsLetterGBody: text made of "G" (0x47) repeats at packet
// boundaries by accident, so printability is checked before cadence.
func TestSmokeScriptRejectsLetterGBody(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:7:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2 (text body is not a TS packet); output:\n%s", rc, out)
	}
	wantContains(t, out, "文本")
}

// TestSmokeScriptAccepts206 covers a Range-aware proxy: the script asks for a
// range, so a legal 206 answer must count as a valid segment response.
func TestSmokeScriptAccepts206(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:6:tv:1:1")
	if rc != 0 {
		t.Fatalf("exit = %d, want 0 (206 is a legal segment answer); output:\n%s", rc, out)
	}
	wantContains(t, out, "MPEG-TS", "206")
}

// TestSmokeScriptReportsFMP4OutOfScope: rk does not rewrite EXT-X-MAP and does
// not verify fMP4, so a styp segment must not be reported as a pass, and must
// not be reported as "broken video" either.
func TestSmokeScriptReportsFMP4OutOfScope(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:5:tv:1:1")
	if rc != 4 {
		t.Fatalf("exit = %d, want 4 (out of rk's verified range); output:\n%s", rc, out)
	}
	wantContains(t, out, "fmp4", "EXT-X-MAP", "超出 RK 的验证范围")
}

// TestSmokeScriptShortSegmentIsInconclusive: one packet is not enough evidence
// to call a line playable, and not enough to call it broken.
func TestSmokeScriptShortSegmentIsInconclusive(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:8:tv:1:1")
	if rc != 4 {
		t.Fatalf("exit = %d, want 4 (insufficient evidence); output:\n%s", rc, out)
	}
	wantContains(t, out, "ts-partial", "证据不足")
}

func TestSmokeScriptReportsNoSourceSeparately(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:3:tv:1:1")
	if rc != 3 {
		t.Fatalf("exit = %d, want 3 (no playable source without --fail-on-no-source); output:\n%s", rc, out)
	}
	wantContains(t, out, "502")
}

func TestSmokeScriptStrictNoSourceWithMap(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)
	rc, out := runSmokeFlags(t, "--base", srv.URL, "--fail-on-no-source",
		"--sample", "tmdb:3:tv:1:1", "--sample", "tmdb:5:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2; output:\n%s", rc, out)
	}
	wantContains(t, out, "超范围或证据不足 1 / 无可播源 1")
}

func TestSmokeScriptIncompleteResponses(t *testing.T) {
	requireSmokeTools(t)
	for _, tc := range []struct {
		path   string
		status int
		exit   int
	}{
		{"/health", http.StatusOK, 1},
		{"/hls", http.StatusOK, 2},
		{"/hls", http.StatusBadGateway, 2},
		{"/seg.ts", http.StatusPartialContent, 2},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.path[1:], tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := "ok"
				switch r.URL.Path {
				case "/hls":
					body = playlistFor("http://"+r.Host, "/seg.ts?u=video")
				case "/seg.ts":
					body = string(tsSegment(8))
				}
				if r.URL.Path == tc.path {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
					w.WriteHeader(tc.status)
				}
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			rc, out := runSmoke(t, srv.URL, "tmdb:1:tv:1:1")
			if rc != tc.exit {
				t.Fatalf("exit = %d, want %d; output:\n%s", rc, tc.exit, out)
			}
			wantContains(t, out, fmt.Sprintf("HTTP %d，传输失败（curl 18）", tc.status))
		})
	}
}

func TestSmokeScriptFailsWhenHealthIsDown(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusServiceUnavailable)

	rc, out := runSmoke(t, srv.URL, "tmdb:1:tv:1:1")
	if rc != 1 {
		t.Fatalf("exit = %d, want 1 (health down); output:\n%s", rc, out)
	}
}

// TestSmokeScriptHealthOnlyStaysZero: health-only runs must not claim playback
// evidence, and must not invent a failure either.
func TestSmokeScriptHealthOnlyStaysZero(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL)
	if rc != 0 {
		t.Fatalf("exit = %d, want 0 for health-only; output:\n%s", rc, out)
	}
	wantContains(t, out, "只验证了健康检查")
}

// TestSmokeScriptRejectsBadSampleSpec keeps a typo from becoming a silent pass:
// a malformed spec is a parameter error (64), not a failed sample.
func TestSmokeScriptRejectsBadSampleSpec(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:9:tv")
	if rc != 64 {
		t.Fatalf("exit = %d, want 64 (malformed spec is a parameter error); output:\n%s", rc, out)
	}
	wantContains(t, out, "样本字段数不对", "未发出任何请求")
}

// TestSmokeScriptFailsWhenHealthIsUnreachable covers a dead port rather than a
// non-200 answer: curl must not be allowed to spin.
func TestSmokeScriptFailsWhenHealthIsUnreachable(t *testing.T) {
	requireSmokeTools(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	done := make(chan struct{})
	var rc int
	var out string
	go func() {
		rc, out = runSmoke(t, "http://"+addr)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("smoke.sh did not finish against an unreachable address")
	}
	if rc != 1 {
		t.Fatalf("exit = %d, want 1; output:\n%s", rc, out)
	}
}

// TestSmokeScriptIsReadOnly guards the promise the deploy docs make: the smoke
// step takes a base URL, never a config directory or a token.
func TestSmokeScriptIsReadOnly(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(".", "smoke.sh"))
	if err != nil {
		t.Fatalf("read smoke.sh: %v", err)
	}
	body := string(src)
	for _, forbidden := range []string{"--config", "FNTV_TOKEN", "TMDB_API_KEY", "--media-root", "docker", "sqlite"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("smoke.sh must stay read-only and credential-free, found %q", forbidden)
		}
	}
	if !strings.Contains(body, "curl -sS") {
		t.Fatalf("smoke.sh no longer uses curl; the read-only HTTP shape changed")
	}
}

// TestSmokeScriptReportsMapPlaylistOutOfScope is the review finding: an
// EXT-X-MAP playlist whose first segment happens to be real MPEG-TS must still
// be reported as out of RK's range (exit 4), never as a pass.
func TestSmokeScriptReportsMapPlaylistOutOfScope(t *testing.T) {
	requireSmokeTools(t)
	srv, _, segHits := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:10:tv:1:1")
	if rc != 4 {
		t.Fatalf("exit = %d, want 4 (EXT-X-MAP is outside rk's range even with a TS first segment); output:\n%s", rc, out)
	}
	wantContains(t, out, "EXT-X-MAP", "超出 RK 的验证范围")
	if strings.Contains(out, "格式符合 1") || strings.Contains(out, "✅ #1") {
		t.Fatalf("must not count an EXT-X-MAP playlist as a pass:\n%s", out)
	}
	if got := atomic.LoadInt32(segHits); got != 0 {
		t.Fatalf("fetched %d segments from an unsupported playlist", got)
	}
}

// TestSmokeScriptRejectsMalformedSamplesBeforeAnyRequest: a bad spec is a
// parameter error (64), reported before a single request is issued.
func TestSmokeScriptRejectsMalformedSamplesBeforeAnyRequest(t *testing.T) {
	requireSmokeTools(t)
	srv, hits, _ := smokeFixture(t, http.StatusOK)

	bad := []string{
		"",                 // empty value must not mean "no samples"
		"tmdb:1:tv",        // missing fields
		"tmdb:1:tv:1",      // missing ep
		"tmdb:1:tv:1:1:9",  // extra field
		"tmdb:0:tv:1:1",    // id must be positive
		"tmdb:-1:tv:1:1",   // sign not allowed
		"tmdb:01:tv:1:1",   // non-canonical id
		"tmdb:1:film:1:1",  // type must be movie|tv
		"tmdb:1:tv:-1:1",   // season negative
		"tmdb:1:tv:0:1",    // the stable entry uses 1-based seasons
		"tmdb:1:tv:1:0",    // ep must be positive
		"tmdb:1:movie:2:1", // movies have one feature
		"tmdb:1:movie:1:2", // movies have one feature

		"foo:1:2:3", // unknown kind
	}
	for _, spec := range bad {
		rc, out := runSmoke(t, srv.URL, spec)
		if rc != 64 {
			t.Fatalf("spec %q: exit = %d, want 64; output:\n%s", spec, rc, out)
		}
		wantContains(t, out, "参数错误", "未发出任何请求")
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Fatalf("parameter errors issued %d request(s); validation must run before any fetch", got)
	}
}

// TestSmokeScriptRejectsBadBaseBeforeAnyRequest covers a base that would make
// the request URL ambiguous or would silently carry a query.
func TestSmokeScriptRejectsBadBaseBeforeAnyRequest(t *testing.T) {
	requireSmokeTools(t)
	_, hits, _ := smokeFixture(t, http.StatusOK)

	bad := []string{
		"",
		"127.0.0.1:7570",
		"http://127.0.0.1:65536",
		"ftp://127.0.0.1:7570",
		"http://127.0.0.1:7570/?x=1",
		"http://127.0.0.1:7570/#frag",
		"http://user:pw@127.0.0.1:7570",
		"http://127.0.0.1:7570/a b",
	}
	for _, base := range bad {
		rc, out := runSmokeFlags(t, "--base", base)
		if rc != 64 {
			t.Fatalf("base %q: exit = %d, want 64; output:\n%s", base, rc, out)
		}
		wantContains(t, out, "参数错误")
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Fatalf("bad bases issued %d request(s)", got)
	}
}

// TestSmokeScriptRejectsForeignSegmentOrigin: /hls must emit same-origin
// /seg.ts addresses. A foreign one is a contract violation, and the script must
// not fetch it (that is the "only talks to rk" promise).
func TestSmokeScriptRejectsForeignSegmentOrigin(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:11:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2 (foreign segment origin); output:\n%s", rc, out)
	}
	wantContains(t, out, "同源 /seg.ts 契约", "未请求该地址")
	if strings.Contains(out, "→ 清单") {
		t.Fatalf("must not fetch or classify a foreign segment (no segment count should be reported):\n%s", out)
	}
}

// TestSmokeScriptAllowsForeignSegmentsWithOptIn: the explicit escape hatch for
// a documented production exception (e.g. internal base + X-Forwarded-Host).
func TestSmokeScriptAllowsForeignSegmentsWithOptIn(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmokeFlags(t, "--base", srv.URL, "--allow-foreign-segments", "--sample", "tmdb:11:tv:1:1")
	if rc != 0 {
		t.Fatalf("exit = %d, want 0 with --allow-foreign-segments; output:\n%s", rc, out)
	}
	wantContains(t, out, "非同源", "MPEG-TS")
}

// TestSmokeScriptRejectsRelativeSegment: a relative segment URL is not the
// absolute proxy contract either.
func TestSmokeScriptRejectsRelativeSegment(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:12:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2 (relative segment URL); output:\n%s", rc, out)
	}
	wantContains(t, out, "契约", "relative")
}

// TestSmokeScriptRejectsNonProxySegmentPath: same origin but not /seg.ts means
// the playlist was not rewritten by rk, so the sample proves nothing.
func TestSmokeScriptRejectsNonProxySegmentPath(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:13:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2 (segment path is not /seg.ts); output:\n%s", rc, out)
	}
	wantContains(t, out, "契约", "seg.ts")
}

// TestSmokeScriptDoesNotReusePreviousSample: when a later sample gets no
// response, the earlier sample's playlist must not answer for it.
func TestSmokeScriptDoesNotReusePreviousSample(t *testing.T) {
	requireSmokeTools(t)
	srv, _, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmoke(t, srv.URL, "tmdb:1:tv:1:1", "tmdb:14:tv:1:1")
	if rc != 2 {
		t.Fatalf("exit = %d, want 2 (second sample has no response); output:\n%s", rc, out)
	}
	if strings.Count(out, "清单 ") != 1 {
		t.Fatalf("second sample must not report the first sample's segment count; output:\n%s", out)
	}
	wantContains(t, out, "无响应")
}

// TestSmokeScriptOptInKeepsHardContract: --allow-foreign-segments only relaxes
// "another HTTP(S) origin". Relative, non-http(s), host-less and non-/seg.ts
// addresses stay rejected, and nothing is fetched.
func TestSmokeScriptOptInKeepsHardContract(t *testing.T) {
	requireSmokeTools(t)
	srv, _, segHits := smokeFixture(t, http.StatusOK)

	cases := []struct {
		sample string
		want   string
	}{
		{"tmdb:12:tv:1:1", "relative"}, // relative segment URL
		{"tmdb:15:tv:1:1", "scheme"},   // ftp:// segment URL
		{"tmdb:16:tv:1:1", "bad-host"}, // http:///seg.ts (no host)
		{"tmdb:13:tv:1:1", "path"},     // same origin but not /seg.ts
	}
	for _, c := range cases {
		rc, out := runSmokeFlags(t, "--base", srv.URL, "--allow-foreign-segments", "--sample", c.sample)
		if rc != 2 {
			t.Fatalf("%s: exit = %d, want 2 even with --allow-foreign-segments; output:\n%s", c.sample, rc, out)
		}
		wantContains(t, out, c.want, "未请求该地址")
		if strings.Contains(out, "→ 清单") {
			t.Fatalf("%s: must not fetch the segment:\n%s", c.sample, out)
		}
	}
	if got := atomic.LoadInt32(segHits); got != 0 {
		t.Fatalf("rejected segment addresses were fetched %d time(s)", got)
	}
}

// TestSmokeScriptNeverEchoesBaseCredentials: a rejected base must not print the
// userinfo it carries.
func TestSmokeScriptNeverEchoesBaseCredentials(t *testing.T) {
	requireSmokeTools(t)
	_, hits, _ := smokeFixture(t, http.StatusOK)

	rc, out := runSmokeFlags(t, "--base", "http://user:sekrit@127.0.0.1:7570")
	if rc != 64 {
		t.Fatalf("exit = %d, want 64; output:\n%s", rc, out)
	}
	for _, leak := range []string{"sekrit", "user:sekrit"} {
		if strings.Contains(out, leak) {
			t.Fatalf("output leaked credential %q:\n%s", leak, out)
		}
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Fatalf("bad base issued %d request(s)", got)
	}
}
