package cms

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// testReferer stands in for the site's real domain.
const testReferer = "https://www.example.test/"

// testClient builds a client pointed at api, with short timeouts so a broken
// test server fails fast instead of hanging the suite.
func testClient(t *testing.T, api string) *Client {
	t.Helper()
	return New(Config{
		Key:          "test",
		Name:         "测试站",
		API:          api,
		Referer:      testReferer,
		Timeout:      5 * time.Second,
		ProbeTimeout: 2 * time.Second,
	})
}

// assertSiteHeaders enforces: every request must carry the
// browser User-Agent and the configured Referer.
func assertSiteHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	if got := r.Header.Get("User-Agent"); got != desktopUA {
		t.Errorf("%s: User-Agent = %q, want desktop Chrome UA %q", r.URL.Path, got, desktopUA)
	}
	if got := r.Header.Get("Referer"); got != testReferer {
		t.Errorf("%s: Referer = %q, want %q", r.URL.Path, got, testReferer)
	}
}

func TestNewAppliesTimeoutDefaults(t *testing.T) {
	c := New(Config{Key: "k", API: "https://example.test/api.php/provide/vod/"})
	if got := c.Config().Timeout; got != DefaultTimeout {
		t.Fatalf("Timeout = %v, want default %v", got, DefaultTimeout)
	}
	if got := c.Config().ProbeTimeout; got != 0 {
		t.Fatalf("ProbeTimeout = %v, want 0 (resolved per probe)", got)
	}

	custom := New(Config{Timeout: 3 * time.Second, ProbeTimeout: 500 * time.Millisecond})
	if got := custom.Config().Timeout; got != 3*time.Second {
		t.Fatalf("Timeout = %v, want 3s", got)
	}
	if got := custom.Config().ProbeTimeout; got != 500*time.Millisecond {
		t.Fatalf("ProbeTimeout = %v, want 500ms", got)
	}
}

func TestRefererFallsBackToAPIOrigin(t *testing.T) {
	c := New(Config{API: "https://cj.example.test/api.php/provide/vod/"})
	if got := c.referer(); got != "https://cj.example.test/" {
		t.Fatalf("referer() = %q, want API origin", got)
	}

	explicit := New(Config{API: "https://cj.example.test/x", Referer: "https://www.example.test/"})
	if got := explicit.referer(); got != "https://www.example.test/" {
		t.Fatalf("referer() = %q, want configured Referer", got)
	}
}

// pathRecorder collects request paths so tests can assert probe order.
type pathRecorder struct {
	mu    sync.Mutex
	paths []string
}

func (p *pathRecorder) add(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paths = append(p.paths, path)
}

func (p *pathRecorder) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.paths...)
}

// TestNewRequestRedactsUnparseableURL pins the build-request failure boundary:
// the endpoint URL can carry an API key in its query, and the parse error quotes
// the raw URL — the displayed message must lose it, while the cause stays
// reachable for errors.Is / errors.As.
func TestNewRequestRedactsUnparseableURL(t *testing.T) {
	c := testClient(t, "https://api.example.test")
	req, err := c.newRequestWithReferer(context.Background(), "http://127.0.0.1:abc/p?apikey=SECRET", "")
	if err == nil {
		t.Fatal("newRequestWithReferer: nil error, want the parse failure")
	}
	if req != nil {
		t.Errorf("request = %v, want nil on failure", req)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error = %q, want the API key redacted", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Errorf("error = %v, want the parse error reachable for errors.As", err)
	}
	if !strings.Contains(err.Error(), "build request") {
		t.Errorf("error = %q, want the build-request context", err)
	}
}
