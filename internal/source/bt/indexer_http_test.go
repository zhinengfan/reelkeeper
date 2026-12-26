package bt

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIndexerRebuildsForeignRequests(t *testing.T) {
	const key = "fixture-credential"
	for _, search := range []bool{true, false} {
		client, err := NewProwlarr(ProwlarrConfig{URL: "https://index.example", APIKey: key})
		if err != nil {
			t.Fatal(err)
		}
		jar, _ := cookiejar.New(nil)
		client.hc.Jar = jar
		target, _ := url.Parse("https://other.example")
		jar.SetCookies(target, []*http.Cookie{{Name: "session", Value: "fixture-cookie"}})
		calls := 0
		client.hc.Transport.(*prowlarrTransport).next = prowlarrRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			res := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("[]"))}
			if calls == 1 {
				if r.Header.Get("X-Api-Key") != key {
					t.Error("configured origin did not get its key")
				}
				res.StatusCode = http.StatusFound
				res.Header.Set("Location", "https://other.example/file?ID=42&Api%4Bey="+key+"&toKen=cookie&copy="+key)
				return res, nil
			}
			for _, h := range []string{"X-Api-Key", "Authorization", "Cookie", "Referer", "Origin"} {
				if r.Header.Get(h) != "" {
					t.Errorf("foreign request received %s", h)
				}
			}
			if r.URL.Host != "other.example" || r.URL.RawQuery != "ID=42" {
				t.Error("foreign URL retained credentials or lost the file ID")
			}
			return res, nil
		})
		if search {
			_, err = client.Search(context.Background(), "Show", nil)
		} else {
			_, err = client.Download(context.Background(), "https://index.example/file?apikey="+key)
		}
		if err != nil || calls != 2 {
			t.Fatalf("search=%t, requests=%d, err=%v", search, calls, err)
		}
	}
}

func TestIndexerRejectsForeignPrivateTargets(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("[]"))
	}))
	defer other.Close()
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/own" {
			w.Write([]byte("torrent"))
			return
		}
		http.Redirect(w, r, other.URL+"/foreign", http.StatusFound)
	}))
	defer own.Close()
	client, err := NewProwlarr(ProwlarrConfig{URL: own.URL, APIKey: "fixture-key"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := client.Download(ctx, own.URL+"/own"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Search(ctx, "Show", nil); err == nil {
		t.Error("search followed an unapproved private redirect")
	}
	for _, target := range []string{other.URL, own.URL + "/redirect", strings.Replace(own.URL, "http://", "http://user:pass@", 1) + "/own"} {
		if _, err := client.Download(ctx, target); err == nil {
			t.Error("download allowed a private target or user info")
		}
	}
	if hits.Load() != 0 {
		t.Errorf("foreign private server received %d requests", hits.Load())
	}
}

func TestIndexerRedactsFailuresAndBoundsResponses(t *testing.T) {
	const key = "fixture-credential"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("query") {
		case "oversize":
			io.WriteString(w, "[]"+strings.Repeat(" ", maxSearchBody))
		case "trailing":
			io.WriteString(w, "[]{}")
		default:
			http.Error(w, "rejected "+key, http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{"token=" + key, "oversize", "trailing"} {
		if _, err := client.Search(ctx, q, nil); err == nil || strings.Contains(err.Error(), key) {
			t.Error("accepted invalid search response or exposed request or response data")
		}
	}
	for _, raw := range []string{"http://%zz/" + key, srv.URL + "/file?token=" + key} {
		if _, err := client.Download(ctx, raw); err == nil || strings.Contains(err.Error(), key) {
			t.Error("download error exposed the URL or response")
		}
		if _, err := NewProwlarr(ProwlarrConfig{URL: raw, APIKey: key}); err == nil || strings.Contains(err.Error(), key) {
			t.Error("configuration error exposed the URL")
		}
	}
	receipt, err := json.Marshal(Release{Title: "Show", GUID: key, MagnetURL: key, DownloadURL: key, InfoURL: key})
	if err != nil || strings.Contains(string(receipt), key) {
		t.Error("release receipt exposed transient data")
	}
}

func TestIndexerDownloadLimitsAndRedactsInvalidMagnet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "16777217")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: "fixture-key"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Download(context.Background(), "/file"); !errors.Is(err, errResponseSize) {
		t.Fatalf("oversized torrent should fail, got %v", err)
	}
	for _, raw := range []string{
		"https://index.example/file?apikey=fixture-key",
		"magnet://%zz/?apikey=fixture-key",
		"magnet:?xt=urn:btih:fixture-key" + strings.Repeat("x", 29),
	} {
		if _, err := MagnetInfoHash(raw); err == nil || strings.Contains(err.Error(), "fixture-key") {
			t.Error("malformed magnet echoed private data")
		}
	}
}

func TestTorznabForeignRedirectStripsKeyAtEveryHop(t *testing.T) {
	var foreign atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreign.Add(1)
		if r.URL.RawQuery != "id=7" || r.Header.Get("Referer") != "" || r.Header.Get("Cookie") != "" ||
			r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
			t.Error("foreign server received credentials or origin details")
		}
		io.WriteString(w, "torrent")
	}))
	defer target.Close()
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("apikey") != "fixture-key" {
			t.Error("missing configured key")
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "fixture-cookie"})
		http.Redirect(w, r, "https://cdn.example/file?apikey=fixture-key&id=7&token=fixture-token", http.StatusFound)
	}))
	defer own.Close()
	c, err := NewTorznab(TorznabConfig{URL: own.URL + "/api", APIKey: "fixture-key"})
	if err != nil {
		t.Fatal(err)
	}
	c.hc.Jar, _ = cookiejar.New(nil)
	transport := c.hc.Transport.(*prowlarrTransport)
	local := transport.next
	// Route the simulated public host to a second loopback test server.
	transport.next = prowlarrRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "cdn.example" {
			r = r.Clone(r.Context())
			r.URL.Scheme = "http"
			r.URL.Host = target.Listener.Addr().String()
			return http.DefaultTransport.RoundTrip(r)
		}
		return local.RoundTrip(r)
	})
	if _, err := c.Download(context.Background(), "/file"); err != nil || foreign.Load() != 1 {
		t.Fatalf("foreign requests=%d err=%v", foreign.Load(), err)
	}
}

func TestCanceledIndexerMakesNoRequests(t *testing.T) {
	var requests atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, client := range []Indexer{newSearchClient(t, 0, handler), newTorznabFixture(t, "/api", handler)} {
		result, err := client.SearchWithStatus(ctx, []string{"Show"}, nil, nil)
		if !errors.Is(err, context.Canceled) || result.Status != SearchFailed {
			t.Errorf("canceled search = %v, err=%v", result.Status, err)
		}
		if _, err := client.Download(ctx, "/file"); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled download = %v", err)
		}
	}
	if requests.Load() != 0 {
		t.Errorf("canceled requests = %d", requests.Load())
	}
}

func TestIndexerRejectsNonPublicDialAddresses(t *testing.T) {
	// Exercise the socket guard with resolved addresses, without dialing them.
	for _, address := range []string{
		"10.0.0.1:80", "100.64.0.1:80", "169.254.0.1:80", "172.16.0.1:80", "192.168.0.1:80",
		"[::1]:80", "[::ffff:127.0.0.1]:80", "[fc00::1]:80", "[fe80::1]:80", "[64:ff9b::a00:1]:80",
	} {
		if !errors.Is(checkIndexerAddress(context.Background(), "tcp", address, nil), errUnsafeTarget) {
			t.Errorf("non-public address was allowed: %s", address)
		}
	}
}
