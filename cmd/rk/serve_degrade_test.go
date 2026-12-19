package main

// A registry that cannot be opened must not take the
// playback endpoints down. `rk serve` keeps listening, only the automation timer
// is off, the log says so loudly, and /health still answers 200 with a marker so
// the Docker healthcheck does not start flapping.
//
// Everything here uses t.TempDir() and loopback HTTP; no NAS, Docker or external
// service is involved.

import (
	"context"
	"database/sql"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// testPlayHandler is the playback handler exactly as serve mounts it: no CMS
// sites, so /hls answers 404 and /health is the real implementation.
func testPlayHandler() http.Handler {
	return play.NewServer(func(string) (cms.Config, bool) {
		return cms.Config{}, false
	}).Handler()
}

// TestHealthNormalPathIsByteIdentical pins the "one byte must not change" half
// of §4: with no degradation the /health body is still exactly "ok", 2 bytes,
// and no wrapper is installed.
func TestHealthNormalPathIsByteIdentical(t *testing.T) {
	rec := httptest.NewRecorder()
	testPlayHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); body != "ok" {
		t.Fatalf("GET /health body = %q, want the unchanged %q", body, "ok")
	}
	if got := rec.Header().Get("Content-Length"); got != "2" {
		t.Fatalf("GET /health Content-Length = %q, want 2", got)
	}
}

// TestHealthDegradationMarker is the degraded half: 200 + the exact marker, GET
// and HEAD, and every other path passed through unchanged.
func TestHealthDegradationMarker(t *testing.T) {
	const reason = `open store "/tmp/x/registry.db": migrate decision_queue dedupe: create index: constraint failed`
	normal := testPlayHandler()
	degraded := withHealthDegradation(normal, reason)
	wantBody := "ok\nauto: degraded: " + reason

	t.Run("GET", func(t *testing.T) {
		rec := httptest.NewRecorder()
		degraded.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /health = %d, want 200 (a Docker healthcheck must not flap)", rec.Code)
		}
		if body := rec.Body.String(); body != wantBody {
			t.Fatalf("GET /health body = %q, want %q", body, wantBody)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(wantBody)) {
			t.Fatalf("Content-Length = %q, want %d", got, len(wantBody))
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
			t.Fatalf("Content-Type = %q, want text/plain (the existing shape)", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want * (playback handler's CORS contract)", got)
		}
	})

	t.Run("HEAD", func(t *testing.T) {
		rec := httptest.NewRecorder()
		degraded.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD /health = %d, want 200", rec.Code)
		}
		if body := rec.Body.String(); body != "" {
			t.Fatalf("HEAD /health body = %q, want empty", body)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(wantBody)) {
			t.Fatalf("HEAD Content-Length = %q, want %d", got, len(wantBody))
		}
	})

	t.Run("other endpoints pass through", func(t *testing.T) {
		normalRec := httptest.NewRecorder()
		normal.ServeHTTP(normalRec, httptest.NewRequest(http.MethodGet, "/hls?tmdb=0", nil))
		degradedRec := httptest.NewRecorder()
		degraded.ServeHTTP(degradedRec, httptest.NewRequest(http.MethodGet, "/hls?tmdb=0", nil))
		if normalRec.Code != degradedRec.Code || normalRec.Body.String() != degradedRec.Body.String() {
			t.Fatalf("/hls changed under degradation: %d %q vs %d %q",
				normalRec.Code, normalRec.Body.String(), degradedRec.Code, degradedRec.Body.String())
		}
	})
}

// TestServeStaysUpWhenRegistryCannotOpen is the end-to-end test: a
// registry.db that makes store.Open fail (a decoy table owns the migration's
// index name, the same trick the store rollback test uses) must not stop the
// listener, and /health must answer 200 with the degradation marker.
func TestServeStaysUpWhenRegistryCannotOpen(t *testing.T) {
	dir := writeCLIConfigDir(t)
	broken := filepath.Join(dir, "registry.db")
	raw, err := sql.Open("sqlite", broken)
	if err != nil {
		t.Fatalf("open decoy registry: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE ux_decision_queue_pending_dedupe (x INTEGER)`); err != nil {
		raw.Close()
		t.Fatalf("create decoy table: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close decoy registry: %v", err)
	}
	if st, openErr := store.Open(broken); openErr == nil {
		st.Close()
		t.Fatalf("fixture is wrong: store.Open succeeded on the decoy registry")
	}

	// Pick a free loopback port, then hand it to runServe.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a loopback port: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release the loopback port: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, &globalOptions{config: dir}, &serveOptions{
			addr:         addr,
			autoInterval: 15 * time.Minute,
		})
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	var body string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, reqErr := client.Get("http://" + addr + "/health")
		if reqErr == nil {
			payload, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("/health = %d, want 200 while degraded", resp.StatusCode)
			}
			body = string(payload)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if body == "" {
		t.Fatal("rk serve never answered /health after a store.Open failure; playback endpoints went down with it")
	}
	if !strings.HasPrefix(body, "ok\nauto: degraded: ") {
		t.Fatalf("/health body = %q, want the ok + degraded marker", body)
	}
	t.Logf("degraded /health body = %q", body)

	// The other playback endpoint must still be routed (404 for an unknown site,
	// not a dead listener).
	resp, err := client.Get("http://" + addr + "/hls?tmdb=1&type=tv&season=1&ep=1")
	if err != nil {
		t.Fatalf("GET /hls while degraded: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/hls = %d, want 503 for an unavailable registry", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe returned an error although it could keep serving: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("runServe did not shut down within 15s")
	}
}
