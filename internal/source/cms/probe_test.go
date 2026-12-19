package cms

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const tinyPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n"

func TestProbeDirectHit(t *testing.T) {
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		rec.add(r.URL.Path)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, tinyPlaylist)
	}))
	defer srv.Close()

	raw := srv.URL + "/direct.m3u8"
	real, ok := testClient(t, srv.URL).Probe(context.Background(), raw)
	if !ok {
		t.Fatalf("Probe(%q) = false, want true", raw)
	}
	if real != raw {
		t.Errorf("real = %q, want raw %q", real, raw)
	}
	if paths := rec.all(); len(paths) != 1 || paths[0] != "/direct.m3u8" {
		t.Errorf("probed paths = %v, want only /direct.m3u8", paths)
	}
}

func TestProbeIndexFallback(t *testing.T) {
	// The raw address is an HTML parse page and the
	// playlist lives at <raw>/index.m3u8.
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		rec.add(r.URL.Path)
		switch r.URL.Path {
		case "/play/hash":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<html><body>player</body></html>")
		case "/play/hash/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, tinyPlaylist)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	raw := srv.URL + "/play/hash"
	want := raw + "/index.m3u8"
	real, ok := testClient(t, srv.URL).Probe(context.Background(), raw)
	if !ok {
		t.Fatalf("Probe(%q) = false, want index fallback to succeed", raw)
	}
	if real != want {
		t.Errorf("real = %q, want %q", real, want)
	}
	paths := rec.all()
	if len(paths) != 2 || paths[0] != "/play/hash" || paths[1] != "/play/hash/index.m3u8" {
		t.Errorf("probed paths = %v, want raw then index", paths)
	}
}

func TestProbeRejectsHTML(t *testing.T) {
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		rec.add(r.URL.Path)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><html>not a playlist</html>")
	}))
	defer srv.Close()

	raw := srv.URL + "/play/hash"
	real, ok := testClient(t, srv.URL).Probe(context.Background(), raw)
	if ok || real != "" {
		t.Fatalf("Probe = (%q, %v), want rejected HTML", real, ok)
	}
	if paths := rec.all(); len(paths) != 2 {
		t.Errorf("probed paths = %v, want raw and index tried", paths)
	}
}

func TestProbeRejects404(t *testing.T) {
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		rec.add(r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	raw := srv.URL + "/gone/1.m3u8"
	real, ok := testClient(t, srv.URL).Probe(context.Background(), raw)
	if ok || real != "" {
		t.Fatalf("Probe = (%q, %v), want rejected 404", real, ok)
	}
	if paths := rec.all(); len(paths) != 1 || paths[0] != "/gone/1.m3u8" {
		t.Errorf("probed paths = %v, want one raw attempt (no index for .m3u8)", paths)
	}
}

func TestProbeRequiresExactHTTP200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusPartialContent) // 206 is not the contract.
		_, _ = io.WriteString(w, tinyPlaylist)
	}))
	defer srv.Close()

	if real, ok := testClient(t, srv.URL).Probe(context.Background(), srv.URL+"/x.m3u8"); ok || real != "" {
		t.Fatalf("Probe = (%q, %v), want only HTTP 200 accepted", real, ok)
	}
}

func TestProbeAcceptsLargePlaylist(t *testing.T) {
	big := tinyPlaylist + "#EXT-X-MEDIA-SEQUENCE:0\n" + strings.Repeat("a", 89*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, big)
	}))
	defer srv.Close()

	raw := srv.URL + "/large.m3u8"
	if real, ok := testClient(t, srv.URL).Probe(context.Background(), raw); !ok || real != raw {
		t.Fatalf("Probe = (%q, %v), want a large playlist accepted", real, ok)
	}
}

func TestProbeDoesNotBufferWholeBody(t *testing.T) {
	// The handler sends the magic then tricks bytes forever until the client
	// closes. A Probe that reads the whole body can never succeed; one that
	// sniffs the first 7 bytes through io.LimitReader returns immediately.
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		rec.add(r.URL.Path)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, tinyPlaylist)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
				if _, err := w.Write([]byte("x")); err != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()

	start := time.Now()
	raw := srv.URL + "/endless.m3u8"
	real, ok := testClient(t, srv.URL).Probe(context.Background(), raw)
	elapsed := time.Since(start)

	if !ok || real != raw {
		t.Fatalf("Probe = (%q, %v), want success after sniffing the magic", real, ok)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Probe took %v; it must not read the whole (unbounded) body", elapsed)
	}
	if paths := rec.all(); len(paths) != 1 {
		t.Errorf("probed paths = %v, want one attempt", paths)
	}
}

func TestProbePerCandidateTimeout(t *testing.T) {
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		rec.add(r.URL.Path)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			_, _ = io.WriteString(w, tinyPlaylist)
		}
	}))
	defer srv.Close()

	c := New(Config{
		Key:          "test",
		API:          srv.URL,
		Referer:      testReferer,
		Timeout:      5 * time.Second,
		ProbeTimeout: 100 * time.Millisecond,
	})
	start := time.Now()
	real, ok := c.Probe(context.Background(), srv.URL+"/slow/hash")
	elapsed := time.Since(start)
	if ok || real != "" {
		t.Fatalf("Probe = (%q, %v), want timeout", real, ok)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Probe took %v, want ~2*100ms (per-candidate timeout not applied)", elapsed)
	}
	if paths := rec.all(); len(paths) != 2 {
		t.Errorf("probed paths = %v, want both candidates attempted", paths)
	}
}

func TestProbeEmptyAddress(t *testing.T) {
	c := New(Config{Key: "test"})
	if real, ok := c.Probe(context.Background(), "   "); ok || real != "" {
		t.Fatalf("Probe(blank) = (%q, %v), want false", real, ok)
	}
}

func TestProbeIndexWithQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/play/a%2Fb/index.m3u8" || r.URL.RawQuery != "quality=high" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, tinyPlaylist)
	}))
	defer srv.Close()

	raw := srv.URL + "/play/a%2Fb/?quality=high"
	want := srv.URL + "/play/a%2Fb/index.m3u8?quality=high"
	if real, ok := testClient(t, srv.URL).Probe(context.Background(), raw); real != want || !ok {
		t.Errorf("Probe returned %q, %v; want the playlist with its original query", real, ok)
	}
}
