//go:build linux || darwin

package panel_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func TestOriginAndSession(t *testing.T) {
	f := start(t, options(t))
	opening := f.open(t)
	guest := browser{origin: opening.URL}
	page, _ := check(t, localHTTP, guest.request(t, "/", ""), 200)
	if page.Header.Get("Cache-Control") != "no-store" || page.Header.Get("Content-Security-Policy") == "" || len(page.Cookies()) != 0 {
		t.Fatal("page cached or sent a credential before pairing")
	}
	guest.call(t, "/app.js", "", 200)
	guest.call(t, "/hidden.txt", "", 404)
	guest.call(t, "/../index.html", "", 404)
	guest.call(t, "/api/pair?code=forbidden", "{}", 400)
	guest.call(t, "/api/pair", strings.Repeat(" ", 1025), 413)
	guest.call(t, "/api/apply", adminChange, 401)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Host = "unrelated.example" },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "https://unrelated.example") },
		func(r *http.Request) { r.Header.Add("Origin", opening.URL) },
		func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") },
		func(r *http.Request) { r.Header.Set("Forwarded", "proto=https") },
	} {
		req := guest.request(t, "/api/pair", pairBody(opening.Code))
		change(req)
		check(t, localHTTP, req, 403)
	}
	b := pair(t, opening)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("X-CSRF-Token") },
		func(r *http.Request) { r.Header.Add("X-CSRF-Token", b.csrf) },
		func(r *http.Request) { r.Header.Set("X-CSRF-Token", "mismatch") },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "null") },
		func(r *http.Request) { r.Host = "unrelated.example" },
	} {
		req := b.request(t, "/api/apply", adminChange)
		change(req)
		check(t, localHTTP, req, 403)
	}
	req := b.request(t, "/api/status", "")
	req.Header.Set("Origin", "https://unrelated.example")
	check(t, localHTTP, req, 403)
	req = b.request(t, "/api/status", "")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	check(t, localHTTP, req, 403)
	b.call(t, "/api/close", "", 405)
	b.call(t, "/api/execute", adminChange, 404)
	b.call(t, "/panel/open", "{}", 405)
	b.call(t, "/agent/status", "", 404)
	b.call(t, "/api/apply", "", 405)
	b.call(t, "/api/test", strings.Replace(adminChange, `"service_id":"demo"`, `"credential":"private diagnostic"`, 1), 503)
	if f.app.writes.Load() != 0 {
		t.Fatal("a rejected request reached the write API")
	}
	b.call(t, "/api/apply", adminChange, 200)
}

func TestRequestBody(t *testing.T) {
	f := start(t, options(t))
	b := pair(t, f.open(t))
	for _, body := range []string{
		"{}", "null", adminChange + "{}", adminChange + " trailing",
		`{"request_id":"abc","base_revision":"v1","draft":null}`,
		`{"request_id":"abc","draft":{}}`,
		`{"base_revision":"v1","draft":{}}`,
		strings.Replace(adminChange, "abc", "../abc", 1),
		strings.Replace(adminChange, "service_id", "path", 1),
		strings.Replace(adminChange, "draft", "command", 1),
	} {
		b.call(t, "/api/apply", body, 400)
	}
	for _, contentType := range []string{"text/plain", "application/x-www-form-urlencoded", ""} {
		req := b.request(t, "/api/apply", adminChange)
		req.Header.Set("Content-Type", contentType)
		check(t, localHTTP, req, 415)
	}
	body := adminChange + strings.Repeat(" ", 128<<10)
	b.call(t, "/api/apply", body, 413)
	req := b.request(t, "/api/apply", body)
	req.ContentLength = -1
	check(t, localHTTP, req, 413)
	if f.app.writes.Load() != 0 {
		t.Fatal("a malformed or oversized request reached the application")
	}
}

func TestPairingLimit(t *testing.T) {
	f := start(t, options(t))
	opening := f.open(t)
	guest := browser{origin: opening.URL}
	for range 5 {
		guest.call(t, "/api/pair", pairBody("wrong"), 401)
	}
	guest.call(t, "/api/pair", pairBody(opening.Code), 429)
	pair(t, f.open(t))
}

func TestInsecureNetworkRejected(t *testing.T) {
	app := new(application)
	for _, tc := range []struct {
		addr, origin, proxy string
	}{
		{"0.0.0.0:7571", "", ""},
		{"0.0.0.0:7571", "http://127.0.0.1:7571", ""},
		{"127.0.0.1:0", "http://panel.example", ""},
		{"127.0.0.1:0", "https://panel.example", ""},
		{"127.0.0.1:0", "", "127.0.0.1"},
		{"127.0.0.1:0", "https://panel.example", "0.0.0.0"},
		{"127.0.0.1:0", "http://panel.example", "127.0.0.1"},
		{"127.0.0.1:0", "https://user@panel.example", "127.0.0.1"},
		{"127.0.0.1:0", "https://panel.example/api", "127.0.0.1"},
		{"127.0.0.1:0", "https://panel.example?x", "127.0.0.1"},
		{"127.0.0.1:0", "https://panel.example:65536", "127.0.0.1"},
		{"127.0.0.1:0", "https://panel.example:0", "127.0.0.1"},
	} {
		opts := options(t)
		opts.Addr, opts.Origin = tc.addr, tc.origin
		if tc.proxy != "" {
			opts.TrustedProxy = netip.MustParseAddr(tc.proxy)
		}
		if service, err := panel.Start(opts, app, app); err == nil {
			service.Close()
			t.Fatalf("accepted insecure network options %+v", tc)
		}
	}
}

func TestDirectTLS(t *testing.T) {
	cert := httptest.NewTLSServer(http.NotFoundHandler())
	defer cert.Close()
	opts := options(t)
	opts.TLSConfig = &tls.Config{Certificates: cert.TLS.Certificates}
	f := start(t, opts)
	opening := f.open(t)
	if !strings.HasPrefix(opening.URL, "https://") {
		t.Fatal("missing HTTPS URL")
	}
	b := browser{origin: opening.URL}
	res, _ := check(t, cert.Client(), b.request(t, "/api/pair", pairBody(opening.Code)), 200)
	if len(res.Cookies()) != 1 || !res.Cookies()[0].Secure {
		t.Fatal("HTTPS sent an insecure cookie")
	}
}

func TestTrustedProxy(t *testing.T) {
	for _, peer := range []string{"127.0.0.2", "127.0.0.1"} {
		opts := options(t)
		ln, err := net.Listen("tcp", opts.Addr)
		if err != nil {
			t.Fatal(err)
		}
		opts.Addr = ln.Addr().String()
		ln.Close()
		opts.Origin = "https://panel.example:443/"
		opts.TrustedProxy = netip.MustParseAddr(peer)
		f := start(t, opts)
		opening := f.open(t)
		if opening.URL != "https://panel.example" {
			t.Fatal("wrong external entry")
		}
		b := browser{origin: opening.URL}
		request := func() *http.Request {
			req := b.request(t, "/api/pair", pairBody(opening.Code))
			req.URL.Scheme, req.URL.Host = "http", opts.Addr
			req.Header.Set("X-Forwarded-For", peer)
			req.Header.Set("X-Forwarded-Proto", "https")
			return req
		}
		if peer == "127.0.0.2" {
			check(t, localHTTP, request(), 403)
			continue
		}
		bad := request()
		bad.Header.Add("X-Forwarded-Proto", "http")
		check(t, localHTTP, bad, 403)
		bad = request()
		bad.Header.Set("X-Forwarded-Host", "unrelated.example")
		check(t, localHTTP, bad, 403)
		bad = request()
		bad.Header.Del("X-Forwarded-Proto")
		check(t, localHTTP, bad, 403)
		res, _ := check(t, localHTTP, request(), 200)
		if len(res.Cookies()) != 1 || !res.Cookies()[0].Secure {
			t.Fatal("trusted HTTPS proxy sent an insecure cookie")
		}
		if err := f.control.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}
