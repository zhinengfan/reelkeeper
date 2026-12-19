package lifecycle

// media-server adapter boundary: the consumer surface, pinned. ReelKeeper consumes exactly four things
// from a media server today, all from the 飞牛 reference adapter: reachability GET /health (no token);
// favorites POST /v/api/v1/favorite/list (token); watch progress GET /v/api/v1/play/list (token);
// user-state probe GET /v/api/v1/mediadb/sum (token). Plus two operator-triggered writes in
// internal/fntv (scan, tested there). The boundary follows what the platform needs (synced user state,
// disk/inotify write path), not the media server's API surface. A second adapter must satisfy these
// consumers: these tests fail loudly if this package calls another endpoint, another method, or carries
// the credential somewhere other than a header — a contract change, not an implementation detail. They
// exercise lifecycle.SyncLibrary / the client directly. Deliberately no MediaServer interface yet: the
// change that would justify one (a second, verifiable deployment) does not exist.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

// recordedCall is one request a media server saw. URI is RequestURI (path plus
// query), so a credential smuggled into a query string cannot slip past a
// path-only comparison.
type recordedCall struct {
	Method        string
	URI           string
	Authorization string
	Cookie        string
}

// callRecorder collects requests from the httptest handler. The handler runs on
// the server goroutine while the test asserts on its own, so access is mutex
// protected (this file is also run under -race).
type callRecorder struct {
	mu    sync.Mutex
	calls []recordedCall
}

func (r *callRecorder) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, recordedCall{
		Method:        req.Method,
		URI:           req.RequestURI,
		Authorization: req.Header.Get("authorization"),
		Cookie:        req.Header.Get("Cookie"),
	})
}

func (r *callRecorder) snapshot() []recordedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedCall, len(r.calls))
	copy(out, r.calls)
	return out
}

// TestSyncConsumerSurfaceIsPinned records every request one token-backed
// lifecycle.SyncLibrary issues and requires it to be exactly the documented set.
func TestSyncConsumerSurfaceIsPinned(t *testing.T) {
	const token = "token-boundary"
	recorder := &callRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.RequestURI {
		case "/v/api/v1/favorite/list":
			w.Write([]byte(`{"code":0,"data":[]}`))
		case "/v/api/v1/mediadb/sum":
			w.Write([]byte(`{"code":0,"data":{}}`))
		case "/v/api/v1/play/list":
			w.Write([]byte(`{"code":0,"data":[]}`))
		default:
			// Anything else is a boundary change: answer 500 so a silently added
			// endpoint cannot pass by being ignored.
			http.Error(w, `{"code":5000,"msg":"unexpected endpoint"}`, http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	engine := newTestEnv(t, defaultRules).newEngine()
	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: token})
	if _, err := SyncLibrary(context.Background(), engine, client); err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}

	calls := recorder.snapshot()
	got := make([]string, 0, len(calls))
	for _, call := range calls {
		got = append(got, call.Method+" "+call.URI)
	}
	sort.Strings(got)
	want := []string{
		"GET /v/api/v1/mediadb/sum",
		"GET /v/api/v1/play/list",
		"POST /v/api/v1/favorite/list",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sync consumer surface changed:\n got: %v\nwant: %v\n"+
			"review the consumer contract", got, want)
	}

	// The credential must not travel in the URI (path or query). RequestURI above
	// already makes a query-carried token fail the exact match; this is the
	// explicit statement of the same property.
	for _, call := range calls {
		if strings.Contains(call.URI, token) {
			t.Fatalf("credential leaked into a request URI: %s %s", call.Method, call.URI)
		}
	}
}

// TestSyncConsumerSurfaceSendsTokenOnlyInHeaders pins the credential half of the
// boundary: every signed endpoint carries the token in headers (never in the
// URI), and the reachability probe is received as an anonymous GET /health.
func TestSyncConsumerSurfaceSendsTokenOnlyInHeaders(t *testing.T) {
	const token = "token-header-only"
	recorder := &callRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.RequestURI {
		case "/v/api/v1/favorite/list":
			w.Write([]byte(`{"code":0,"data":[]}`))
		case "/v/api/v1/mediadb/sum":
			w.Write([]byte(`{"code":0,"data":{}}`))
		case "/v/api/v1/play/list":
			w.Write([]byte(`{"code":0,"data":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	engine := newTestEnv(t, defaultRules).newEngine()
	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: token})
	if _, err := SyncLibrary(context.Background(), engine, client); err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	// The token-free reachability probe (internal/fntv, used by `rk status`).
	fntvClient := fntv.New(fntv.Config{BaseURL: server.URL, Token: token})
	if _, err := fntvClient.Health(context.Background()); err != nil {
		t.Fatalf("fntv Health: %v", err)
	}

	calls := recorder.snapshot()
	byURI := make(map[string][]recordedCall, len(calls))
	for _, call := range calls {
		byURI[call.URI] = append(byURI[call.URI], call)
	}

	for _, uri := range []string{"/v/api/v1/mediadb/sum", "/v/api/v1/favorite/list", "/v/api/v1/play/list"} {
		received := byURI[uri]
		if len(received) != 1 {
			t.Fatalf("%s was received %d times, want exactly 1 (calls: %+v)", uri, len(received), calls)
		}
		call := received[0]
		if !strings.Contains(call.Authorization, token) && !strings.Contains(call.Cookie, token) {
			t.Fatalf("%s did not carry the token in a header: authorization=%q cookie=%q",
				uri, call.Authorization, call.Cookie)
		}
	}

	// /health must actually have been requested, as a GET, and anonymously: it is
	// documented as the token-free reachability probe.
	healthCalls := byURI["/health"]
	if len(healthCalls) != 1 {
		t.Fatalf("/health was received %d times, want exactly 1 (calls: %+v)", len(healthCalls), calls)
	}
	health := healthCalls[0]
	if health.Method != http.MethodGet {
		t.Fatalf("/health method = %s, want GET", health.Method)
	}
	if strings.Contains(health.Authorization, token) || strings.Contains(health.Cookie, token) {
		t.Fatalf("/health carried the token (authorization=%q cookie=%q); it is documented as anonymous",
			health.Authorization, health.Cookie)
	}
	if health.Authorization != "" || health.Cookie != "" {
		t.Fatalf("/health sent credentials it should not (%q / %q)", health.Authorization, health.Cookie)
	}
}
