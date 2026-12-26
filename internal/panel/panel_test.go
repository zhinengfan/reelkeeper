//go:build linux || darwin

package panel_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

type form struct {
	ServiceID  string `json:"service_id"`
	Credential string `json:"credential"`
}

type application struct {
	writes     atomic.Int32
	selections atomic.Int32
	bind       func(context.Context)
}

func (*application) AdminStatus(context.Context) (any, error) {
	return map[string]string{"revision": "v1"}, nil
}

func (*application) AdminPreview(_ context.Context, change panel.Change[form]) (any, error) {
	return map[string]string{"preview": change.Draft.ServiceID}, nil
}

func (a *application) AdminTest(ctx context.Context, change panel.Change[form]) (any, error) {
	if a.bind != nil {
		a.bind(ctx)
	}
	if change.Draft.Credential != "" {
		return nil, errors.New(change.Draft.Credential)
	}
	return map[string]bool{"tested": true}, nil
}

func (a *application) AdminApply(_ context.Context, change panel.Change[form]) (any, error) {
	if change.BaseRevision != "v1" {
		return nil, panel.ErrConflict
	}
	a.writes.Add(1)
	return map[string]string{"revision": "v2"}, nil
}

func (*application) AgentStatus(context.Context) (panel.AgentReport, error) {
	return panel.AgentReport{Revision: "v1", DefaultDownloaderID: "first", Downloaders: []string{"first", "second"}}, nil
}

func (*application) AgentPreview(_ context.Context, change panel.Change[panel.AgentDraft]) (panel.AgentReport, error) {
	if change.Draft.DefaultDownloaderID != "second" {
		return panel.AgentReport{}, fmt.Errorf("%w: private diagnostic", panel.ErrDenied)
	}
	return panel.AgentReport{Revision: change.BaseRevision, DefaultDownloaderID: "second"}, nil
}

func (a *application) AgentApply(ctx context.Context, change panel.Change[panel.AgentDraft]) (panel.AgentReport, error) {
	report, err := a.AgentPreview(ctx, change)
	if err == nil {
		a.selections.Add(1)
		report.Revision = "v2"
	}
	return report, err
}

type fixture struct {
	service *panel.Service
	control panel.Control
	agent   panel.AgentClient
	app     *application
}

func options(t *testing.T) panel.Options {
	t.Helper()
	// Darwin limits Unix socket paths to 103 bytes.
	t.Setenv("TMPDIR", "/tmp")
	return panel.Options{DataDir: t.TempDir(), Addr: "127.0.0.1:0", Assets: fstest.MapFS{
		"index.html": {Data: []byte("<title>Pair</title>")},
		"app.js":     {Data: []byte("void 0")},
		"hidden.txt": {Data: []byte("private diagnostic")},
	}}
}

func start(t *testing.T, opts panel.Options) fixture {
	t.Helper()
	app := new(application)
	s, err := panel.Start(opts, app, app)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return fixture{s, panel.Control{DataDir: opts.DataDir}, panel.AgentClient{DataDir: opts.DataDir}, app}
}

func (f fixture) open(t *testing.T) panel.Opening {
	t.Helper()
	opening, err := f.control.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(opening.Code) != 8 || strings.Contains(opening.URL, opening.Code) || !opening.ExpiresAt.After(time.Now()) {
		t.Fatal("expected an expiring code outside the URL")
	}
	return opening
}

type browser struct {
	origin string
	cookie *http.Cookie
	csrf   string
}

func (b browser) request(t *testing.T, path, body string) *http.Request {
	t.Helper()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequest(method, b.origin+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", b.origin)
		if b.csrf != "" {
			req.Header.Set("X-CSRF-Token", b.csrf)
		}
	}
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	return req
}

var localHTTP = &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

func check(t *testing.T, client *http.Client, req *http.Request, want int) (*http.Response, string) {
	t.Helper()
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != want {
		t.Fatalf("%s %s returned %d, want %d (read error %v)", req.Method, req.URL.Path, res.StatusCode, want, err)
	}
	if strings.Contains(string(data), "private diagnostic") {
		t.Fatal("private data leaked in response")
	}
	return res, string(data)
}

func (b browser) call(t *testing.T, path, body string, want int) string {
	t.Helper()
	_, data := check(t, localHTTP, b.request(t, path, body), want)
	return data
}

func pairBody(code string) string { return fmt.Sprintf(`{"code":%q}`, code) }

func pair(t *testing.T, opening panel.Opening) browser {
	t.Helper()
	b := browser{origin: opening.URL}
	req := b.request(t, "/api/pair", pairBody(opening.Code))
	res, data := check(t, localHTTP, req, http.StatusOK)
	var session struct{ CSRF string }
	if json.Unmarshal([]byte(data), &session) != nil || session.CSRF == "" || len(res.Cookies()) != 1 || strings.Contains(data, opening.Code) {
		t.Fatal("pairing did not return a session and CSRF token")
	}
	b.csrf, b.cookie = session.CSRF, res.Cookies()[0]
	if b.cookie.Secure || !b.cookie.HttpOnly || b.cookie.SameSite != http.SameSiteStrictMode || b.cookie.Value == b.csrf {
		t.Fatal("invalid local session cookie")
	}
	return b
}

func released(t *testing.T, origin string) {
	t.Helper()
	u, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("closed panel still accepted a connection")
	}
	ln, err := net.Listen("tcp", u.Host)
	if err != nil {
		t.Fatal("closed panel still owns the port", err)
	}
	ln.Close()
}

const adminChange = `{"request_id":"abc","base_revision":"v1","draft":{"service_id":"demo"}}`

func TestPanelLifecycle(t *testing.T) {
	ctx := context.Background()
	opts := options(t)
	f := start(t, opts)
	if status, err := f.control.Status(ctx); err != nil || status.Open {
		t.Fatal("panel was not closed on startup", err)
	}
	opening := f.open(t)
	guest := browser{origin: opening.URL}
	if data := guest.call(t, "/", "", 200); !strings.Contains(data, "Pair") || strings.Contains(data, opening.Code) {
		t.Fatal("invalid setup page")
	}
	guest.call(t, "/api/status", "", 401)
	b := pair(t, opening)
	guest.call(t, "/api/pair", pairBody(opening.Code), 401)
	if status, err := f.control.Status(ctx); err != nil || !status.Open || !status.Paired || status.URL != opening.URL {
		t.Fatal("control did not report the paired listener", err)
	}
	res, _ := check(t, localHTTP, b.request(t, "/api/status", ""), 200)
	if res.Header.Get("X-CSRF-Token") != b.csrf {
		t.Fatal("page reload lost its CSRF token")
	}
	if !strings.Contains(b.call(t, "/api/preview", adminChange, 200), "demo") || f.app.writes.Load() != 0 {
		t.Fatal("preview did not stay read-only")
	}
	b.call(t, "/api/apply", adminChange, 200)
	b.call(t, "/api/apply", strings.Replace(adminChange, "v1", "v0", 1), 409)
	if f.app.writes.Load() != 1 {
		t.Fatal("unexpected number of writes")
	}
	b.call(t, "/api/close", "{}", 200)
	released(t, opening.URL)
	if _, err := f.agent.Status(ctx); err != nil {
		t.Fatal("closing the panel stopped the Agent", err)
	}
	next := f.open(t)
	b.origin = next.URL
	b.call(t, "/api/status", "", 401)
	b.call(t, "/api/close", "{}", 401)
	pair(t, next)
	if err := f.service.Close(); err != nil {
		t.Fatal(err)
	}
	released(t, next.URL)
	if _, err := f.control.Status(ctx); !errors.Is(err, panel.ErrUnavailable) {
		t.Fatal("stopped service still has a control socket")
	}
	restarted := start(t, opts)
	if status, err := restarted.control.Status(ctx); err != nil || status.Open {
		t.Fatal("restarting the service reopened the panel", err)
	}
	again := restarted.open(t)
	b.origin = again.URL
	b.call(t, "/api/status", "", 401)
	for range 2 {
		if err := restarted.control.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	released(t, again.URL)
}

func TestExpiration(t *testing.T) {
	for _, paired := range []bool{false, true} {
		opts := options(t)
		if paired {
			opts.IdleTimeout = 250 * time.Millisecond
		} else {
			opts.CodeTTL = 100 * time.Millisecond
		}
		f := start(t, opts)
		opening := f.open(t)
		if paired {
			pair(t, opening)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			status, err := f.control.Status(context.Background())
			if err != nil || time.Now().After(deadline) {
				t.Fatal("listener did not expire", err)
			}
			if !status.Open {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		released(t, opening.URL)
	}
}

func TestReopenRevokesCodeAndCancelsBindings(t *testing.T) {
	f := start(t, options(t))
	first := f.open(t)
	second := f.open(t)
	guest := browser{origin: second.URL}
	guest.call(t, "/api/pair", pairBody(first.Code), 401)
	b := pair(t, second)
	bindings := make(chan context.Context, 1)
	f.app.bind = func(ctx context.Context) { bindings <- panel.SessionContext(ctx) }
	b.call(t, "/api/test", adminChange, 200)
	binding := <-bindings
	if binding.Err() != nil {
		t.Fatal("binding ended with the HTTP request")
	}
	b.origin = f.open(t).URL
	select {
	case <-binding.Done():
	case <-time.After(time.Second):
		t.Fatal("reopening left the old binding active")
	}
	b.call(t, "/api/status", "", 401)
}

func TestConcurrentPairing(t *testing.T) {
	f := start(t, options(t))
	opening := f.open(t)
	b := browser{origin: opening.URL}
	results := make(chan int, 12)
	for range cap(results) {
		req := b.request(t, "/api/pair", pairBody(opening.Code))
		go func() {
			res, err := localHTTP.Do(req)
			if err != nil {
				results <- 0
				return
			}
			res.Body.Close()
			results <- res.StatusCode
		}()
	}
	accepted := 0
	for range cap(results) {
		switch code := <-results; code {
		case http.StatusOK:
			accepted++
		case http.StatusUnauthorized:
		default:
			t.Fatalf("unexpected pairing status %d", code)
		}
	}
	if accepted != 1 {
		t.Fatalf("one-time code created %d sessions", accepted)
	}
}

func TestReopenWhileReadingAnAuthorizedBody(t *testing.T) {
	f := start(t, options(t))
	b := pair(t, f.open(t))
	u, err := url.Parse(b.origin)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	// 100 Continue proves the old request has passed authorization and is waiting for its body.
	_, err = fmt.Fprintf(conn, "POST /api/apply HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nCookie: %s=%s\r\nX-CSRF-Token: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
		u.Host, b.origin, b.cookie.Name, b.cookie.Value, b.csrf, len(adminChange))
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	before, err := http.ReadResponse(reader, nil)
	if err != nil || before.StatusCode != http.StatusContinue {
		t.Fatal("request did not reach the body reader", err)
	}
	before.Body.Close()
	next := f.open(t)
	if _, err := io.WriteString(conn, adminChange); err != nil {
		t.Fatal(err)
	}
	after, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	after.Body.Close()
	if after.StatusCode < 400 || f.app.writes.Load() != 0 {
		t.Fatalf("revoked request returned %d with %d writes", after.StatusCode, f.app.writes.Load())
	}
	pair(t, next)
}
