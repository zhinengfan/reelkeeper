package play_test

// VerifyPlaylistURL is the URL-shaped sibling of the materializer's
// L1 check. It must judge exactly like /hls (first tag #EXTM3U, then the same
// parser) and, unlike /hls, report the HTTP status as a value so the caller can
// tell 4xx from 5xx from "answered 200 with HTML".
//
// httptest only; no real CMS or NAS.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/play"
)

const goodPlaylist = "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"

// playlistAt serves body with the given status.
func playlistAt(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// TestVerifyPlaylistURLPassesOnPlaylist: a real playlist is a pass, and the
// result carries the status and a measured duration.
func TestVerifyPlaylistURLPassesOnPlaylist(t *testing.T) {
	server := playlistAt(t, http.StatusOK, goodPlaylist)
	check, err := newVerifier().VerifyPlaylistURL(context.Background(), server.URL+"/hls")
	if err != nil {
		t.Fatalf("VerifyPlaylistURL(playlist) = %v, want nil", err)
	}
	if check.Status != http.StatusOK {
		t.Errorf("status = %d, want 200", check.Status)
	}
	if check.URL != server.URL+"/hls" {
		t.Errorf("URL = %q, want the address that was checked", check.URL)
	}
	if check.Duration <= 0 {
		t.Errorf("duration = %s, want a measurement", check.Duration)
	}
}

// TestVerifyPlaylistURLRejectsHTMLWith200: the response arrived and the status
// is fine, but the body is HTML. Keep the typed HTML classification instead of
// collapsing it into a generic bad manifest or an HTTP-status failure.
func TestVerifyPlaylistURLRejectsHTMLWith200(t *testing.T) {
	server := playlistAt(t, http.StatusOK, "<html><body>not a playlist</body></html>")
	check, err := newVerifier().VerifyPlaylistURL(context.Background(), server.URL+"/hls")
	if err == nil {
		t.Fatal("VerifyPlaylistURL(html) succeeded, want a failure")
	}
	if !errors.Is(err, play.ErrHTMLManifest) {
		t.Errorf("error = %v, want it to wrap play.ErrHTMLManifest", err)
	}
	if check.Status != http.StatusOK {
		t.Errorf("status = %d, want 200 (the server did answer)", check.Status)
	}
}

// TestVerifyPlaylistURLReportsHTTPStatus: both failure classes the re-verify
// command needs must be visible as a status value.
func TestVerifyPlaylistURLReportsHTTPStatus(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError, http.StatusBadGateway} {
		server := playlistAt(t, status, "nope")
		check, err := newVerifier().VerifyPlaylistURL(context.Background(), server.URL+"/hls")
		if err == nil {
			t.Fatalf("HTTP %d succeeded, want a failure", status)
		}
		if !errors.Is(err, play.ErrUpstream) {
			t.Errorf("HTTP %d error = %v, want play.ErrUpstream", status, err)
		}
		if check.Status != status {
			t.Errorf("status = %d, want %d", check.Status, status)
		}
	}
}

// TestVerifyPlaylistURLRejectsNonHTTPURL: only absolute http(s) is probed, so a
// file:// URL can never make the command read a local path.
func TestVerifyPlaylistURLRejectsNonHTTPURL(t *testing.T) {
	for _, target := range []string{"file:///etc/passwd", "/hls?site=x", ""} {
		check, err := newVerifier().VerifyPlaylistURL(context.Background(), target)
		if err == nil {
			t.Errorf("VerifyPlaylistURL(%q) succeeded, want a failure", target)
		}
		if check.Status != 0 {
			t.Errorf("VerifyPlaylistURL(%q) status = %d, want 0 (no request was made)", target, check.Status)
		}
		if check.Duration != 0 {
			t.Errorf("VerifyPlaylistURL(%q) duration = %s, want 0", target, check.Duration)
		}
	}
}

// TestVerifyPlaylistURLHonoursContextDeadline: a hung response must end when the
// caller's per-probe timeout fires, and the error must still be recognisable as
// a deadline (the command classifies on it).
func TestVerifyPlaylistURLHonoursContextDeadline(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	check, err := newVerifier().VerifyPlaylistURL(ctx, server.URL+"/hls")
	if err == nil {
		t.Fatal("VerifyPlaylistURL(hung) succeeded, want a deadline failure")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("the deadline took %s to fire", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if check.Status != 0 {
		t.Errorf("status = %d, want 0 (no response arrived)", check.Status)
	}
	if check.Duration <= 0 {
		t.Errorf("duration = %s, want a measurement", check.Duration)
	}
}

// TestVerifyPlaylistURLBoundsBody: the same body cap /hls uses applies here, so
// one huge response cannot be loaded into memory during a 764-row pass.
func TestVerifyPlaylistURLBoundsBody(t *testing.T) {
	server := playlistAt(t, http.StatusOK, "#EXTM3U\n"+strings.Repeat("# padding\n", 100))
	small := &play.Server{MaxPlaylistBytes: 64}
	if _, err := small.VerifyPlaylistURL(context.Background(), server.URL+"/hls"); !errors.Is(err, play.ErrTooLarge) {
		t.Errorf("error = %v, want play.ErrTooLarge", err)
	}
}
