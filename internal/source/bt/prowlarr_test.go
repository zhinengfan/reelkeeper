package bt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProwlarrSearchOK(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/api/v1/search" {
			t.Errorf("path = %q, want /api/v1/search", r.URL.Path)
		}
		if got := r.Header.Get("X-Api-Key"); got != "test-key" {
			t.Errorf("X-Api-Key = %q, want test-key", got)
		}
		if got := r.URL.Query().Get("query"); got != "爱的迫降" {
			t.Errorf("query = %q", got)
		}
		if got := r.URL.Query().Get("type"); got != "search" {
			t.Errorf("type = %q, want search", got)
		}
		if got := r.URL.Query()["categories"]; len(got) != 2 || got[0] != "5000" || got[1] != "2000" {
			t.Errorf("categories = %v, want [5000 2000]", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"guid": "https://indexer/1",
				"title": "爱的迫降 S01 1080p WEB-DL",
				"size": 1234567890,
				"seeders": 42,
				"leechers": 3,
				"indexer": "TestIndexer",
				"downloadUrl": "http://indexer/download/1",
				"magnetUrl": "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
				"infoUrl": "http://indexer/info/1",
				"publishDate": "2026-10-01T12:34:56Z",
				"protocol": "torrent"
			},
			{
				"guid": "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"title": "爱的迫降 S01 2160p",
				"size": 9876543210,
				"seeders": 7,
				"indexer": "Other",
				"downloadUrl": null,
				"magnetUrl": null,
				"publishDate": "",
				"protocol": "torrent"
			},
			{
				"guid": "https://indexer/nzb",
				"title": "Usenet release",
				"size": 1000,
				"seeders": 0,
				"indexer": "Usenet",
				"downloadUrl": "http://indexer/download/nzb",
				"protocol": "usenet"
			}
		]`))
	}))
	defer srv.Close()

	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: "test-key", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	releases, err := client.Search(context.Background(), "爱的迫降", nil)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
	// The usenet entry must be dropped: qBittorrent cannot download it.
	if len(releases) != 2 {
		t.Fatalf("len(releases) = %d, want 2", len(releases))
	}

	first := releases[0]
	if first.Title != "爱的迫降 S01 1080p WEB-DL" || first.Size != 1234567890 ||
		first.Seeders != 42 || first.Indexer != "TestIndexer" ||
		first.DownloadURL != "http://indexer/download/1" ||
		first.MagnetURL != "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("first release = %+v", first)
	}
	if !first.PublishDate.Equal(time.Date(2026, 10, 1, 12, 34, 56, 0, time.UTC)) {
		t.Errorf("PublishDate = %v", first.PublishDate)
	}
	// guid carrying a magnet must be promoted, or the release has no way to
	// reach qBittorrent.
	if releases[1].MagnetURL != "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("guid magnet not promoted: %+v", releases[1])
	}
	if !releases[1].PublishDate.IsZero() {
		t.Errorf("empty publishDate = %v, want zero", releases[1].PublishDate)
	}
}

func TestProwlarrSearchEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	releases, err := client.Search(context.Background(), "nothing", nil)
	if err != nil {
		t.Fatalf("Search empty: %v", err)
	}
	if releases == nil {
		t.Fatal("releases is nil, want an empty non-nil slice")
	}
	if len(releases) != 0 {
		t.Fatalf("len(releases) = %d, want 0", len(releases))
	}
}

func TestProwlarrSearchUnauthorized(t *testing.T) {
	const secret = "super-secret-key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: secret})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	_, err = client.Search(context.Background(), "query", nil)
	if err == nil {
		t.Fatal("Search succeeded on 401, want error")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error = %v, want ErrUnauthorized", err)
	}
	if !strings.Contains(err.Error(), "PROWLARR_API_KEY") {
		t.Errorf("error %q should tell the operator which env var to check", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the API key: %q", err)
	}
}

func TestProwlarrSearchTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()

	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: "k", Timeout: 60 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	start := time.Now()
	_, err = client.Search(context.Background(), "slow", nil)
	if err == nil {
		t.Fatal("Search succeeded despite timeout, want error")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Search took %v; the client timeout was not applied", elapsed)
	}
}

func TestProwlarrSearchHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	_, err = client.Search(context.Background(), "query", nil)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("error = %v, want an HTTP 500 error", err)
	}
}

func TestProwlarrDownloadUsesAPIKey(t *testing.T) {
	payload := []byte("d4:infod4:name8:test.mkveee")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download/7" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("X-Api-Key"); got != "download-key" {
			t.Errorf("X-Api-Key = %q", got)
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: "download-key"})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	data, err := client.Download(context.Background(), srv.URL+"/download/7")
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if string(data) != string(payload) {
		t.Fatalf("Download = %q, want %q", data, payload)
	}
}

func TestNewProwlarrValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  ProwlarrConfig
	}{
		{"empty url", ProwlarrConfig{APIKey: "k"}},
		{"bad scheme", ProwlarrConfig{URL: "ftp://host", APIKey: "k"}},
		{"no host", ProwlarrConfig{URL: "http://", APIKey: "k"}},
		{"empty key", ProwlarrConfig{URL: "http://host:9696"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewProwlarr(tc.cfg); err == nil {
				t.Fatal("NewProwlarr accepted an invalid config")
			}
		})
	}
}

// Prowlarr reports its own HTTP /download proxy in magnetUrl for
// indexers like Mikan and Nyaa. MagnetURL must therefore mean "a real magnet"
// and the proxy URL must become DownloadURL, or addBTRelease tries to parse it
// as a magnet and every candidate dies before the .torrent route is reached.
func TestProwlarrSearchNormalizesMagnetURL(t *testing.T) {
	const proxy = "http://legacy-host-12.example:9696/1/download?apikey=secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"guid": "https://indexer/proxy-only",
				"title": "proxy only",
				"magnetUrl": "` + proxy + `",
				"downloadUrl": null,
				"protocol": "torrent"
			},
			{
				"guid": "https://indexer/both",
				"title": "proxy and download",
				"magnetUrl": "` + proxy + `",
				"downloadUrl": "https://indexer/file.torrent",
				"protocol": "torrent"
			},
			{
				"guid": "https://indexer/real-magnet",
				"title": "real magnet",
				"magnetUrl": "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"downloadUrl": "",
				"protocol": "torrent"
			}
		]`))
	}))
	defer srv.Close()

	client, err := NewProwlarr(ProwlarrConfig{URL: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	releases, err := client.Search(context.Background(), "query", nil)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(releases) != 3 {
		t.Fatalf("len(releases) = %d, want 3", len(releases))
	}

	// Proxy-only: the HTTP URL is a download URL, never a magnet.
	if releases[0].MagnetURL != "" || releases[0].DownloadURL != proxy {
		t.Fatalf("proxy-only release = %+v, want DownloadURL=%q MagnetURL empty", releases[0], proxy)
	}
	// Both present: keep the indexer's downloadUrl and ignore the proxy.
	if releases[1].MagnetURL != "" || releases[1].DownloadURL != "https://indexer/file.torrent" {
		t.Fatalf("both release = %+v, want DownloadURL=https://indexer/file.torrent", releases[1])
	}
	// A real magnet stays in MagnetURL.
	wantMagnet := "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if releases[2].MagnetURL != wantMagnet || releases[2].DownloadURL != "" {
		t.Fatalf("magnet release = %+v", releases[2])
	}
}

type prowlarrRoundTripFunc func(*http.Request) (*http.Response, error)

func (f prowlarrRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestProwlarrOriginHeaderPolicy(t *testing.T) {
	const placeholder = "placeholder"
	type hop struct {
		url string
		key bool
	}
	for _, tc := range []struct {
		name   string
		base   string
		search bool
		hops   []hop
	}{
		{"search follows relative and external redirects", "https://prowlarr.test/app", true, []hop{
			{"", true},
			{"/results", true},
			{"https://cdn.prowlarr.test/results", false},
		}},
		{"external download returns through proxy", "https://prowlarr.test:443/app", false, []hop{
			{"https://indexer.test/file", false},
			{"https://PROWLARR.test/proxy", true},
			{"https://prowlarr.test:9696/file", false},
			{"http://prowlarr.test:443/file", false},
		}},
		{"non-default port", "http://prowlarr.test:9696", false, []hop{
			{"http://prowlarr.test:9696/file", true},
			{"http://prowlarr.test/file", false},
		}},
		{"default HTTP port", "http://prowlarr.test", false, []hop{
			{"http://prowlarr.test:80/file", true},
			{"http://prowlarr.test:080/file", true},
		}},
		{"IPv6 proxy", "https://[::1]/proxy", false, []hop{
			{"https://[0:0:0:0:0:0:0:1]:443/file", true},
			{"https://[::2]/file", false},
		}},
		{"external file", "https://prowlarr.test", false, []hop{
			{"https://indexer.test/file", false},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewProwlarr(ProwlarrConfig{URL: tc.base, APIKey: placeholder})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			client.hc.Transport.(*prowlarrTransport).next = prowlarrRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls >= len(tc.hops) {
					t.Fatalf("unexpected request %d", calls+1)
				}
				if calls == 0 && tc.search && req.URL.Path != "/app/api/v1/search" {
					t.Errorf("search path = %q", req.URL.Path)
				}
				wantKey := ""
				if tc.hops[calls].key {
					wantKey = placeholder
				}
				if req.Header.Get("X-Api-Key") != wantKey {
					t.Errorf("incorrect key policy at hop %d", calls+1)
				}
				calls++
				status := http.StatusOK
				header := make(http.Header)
				if calls < len(tc.hops) {
					status = http.StatusFound
					header.Set("Location", tc.hops[calls].url)
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader("[]"))}, nil
			})
			if tc.search {
				_, err = client.Search(context.Background(), "show", nil)
			} else {
				var payload []byte
				payload, err = client.Download(context.Background(), tc.hops[0].url)
				if err == nil && string(payload) != "[]" {
					t.Errorf("unexpected download body %q", payload)
				}
			}
			if err != nil || calls != len(tc.hops) {
				t.Fatalf("requests=%d, err=%v", calls, err)
			}
		})
	}
}
