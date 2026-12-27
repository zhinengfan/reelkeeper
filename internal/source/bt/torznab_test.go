package bt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTorznabFixture(t *testing.T, path string, handler http.HandlerFunc) Indexer {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewTorznab(TorznabConfig{URL: server.URL + path, APIKey: "fixture-key", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

const fixtureCaps = `<caps>
	<limits max="1" default="1"/>
	<searching><search available="yes" supportedParams="q"/>
	<tv-search available="yes" supportedParams="q,season,ep"/></searching>
	<categories><category id="5000" name="TV"/></categories>
</caps>`

func TestJackettTVSearchAndDownload(t *testing.T) {
	const path = "/api/v2.0/indexers/all/results/torznab"
	var caps, pages, downloads atomic.Int32
	client := newTorznabFixture(t, path, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("apikey") != "fixture-key" || r.Header.Get("X-Api-Key") != "" {
			t.Error("missing or misplaced key")
		}
		if r.URL.Path == "/file" {
			downloads.Add(1)
			io.WriteString(w, "fixture torrent")
			return
		}
		if r.URL.Path != path+"/api" {
			t.Error("incorrect Jackett API endpoint")
		}
		switch q.Get("t") {
		case "caps":
			caps.Add(1)
			io.WriteString(w, fixtureCaps)
		case "tvsearch":
			pages.Add(1)
			if q.Get("q") != "Show" || q.Get("season") != "1" || q.Get("ep") != "2" || q.Get("cat") != "5000" || q.Get("limit") != "1" {
				t.Error("did not use advertised TV parameters")
			}
			switch q.Get("offset") {
			case "0":
				io.WriteString(w, `<rss xmlns:torznab="urn:torznab"><channel><title>Aggregate</title>
				<torznab:response offset="0" total="2"/><item><title>Show S01E02 1080p</title>
				<guid>private-guid</guid><jackettindexer id="fixture">Sample</jackettindexer>
				<link>/info</link><enclosure url="/file?apikey=fixture-key" length="12345" type="application/x-bittorrent"/>
				<pubDate>Tue, 15 Dec 2026 10:00:00 +0000</pubDate>
				<torznab:attr name="category" value="5040"/><torznab:attr name="seeders" value="17"/>
				</item></channel></rss>`)
			case "1":
				io.WriteString(w, `<rss xmlns:torznab="urn:torznab"><channel><title>Aggregate</title>
				<torznab:response offset="1" total="2"/><item><title>Show S01E02 720p</title>
				<torznab:attr name="magneturl" value="magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"/>
				</item></channel></rss>`)
			default:
				t.Error("unexpected page")
			}
		default:
			t.Error("unexpected search type")
		}
	})
	ctx := context.Background()
	result, err := client.SearchWithStatus(ctx, []string{"Show S01E02"}, []int{5000}, nil)
	if err != nil || result.Status != SearchOK || len(result.Releases) != 2 || caps.Load() != 1 || pages.Load() != 2 || downloads.Load() != 0 || len(result.Sources) != 1 || !result.Sources[0].Aggregate {
		t.Fatalf("status=%v, diagnostics=%+v, err=%v", result.Status, result.Sources, err)
	}
	first, second := result.Releases[0], result.Releases[1]
	if first.Title != "Show S01E02 1080p" || first.Indexer != "Sample" || first.MediaType != "tv" || first.Protocol != "torrent" || first.Seeders != 17 || first.Size != 12345 || first.PublishDate.IsZero() || second.MagnetURL == "" || second.DownloadURL != "" || second.Seeders != 0 {
		t.Error("Torznab fields missing or invented")
	}
	body, err := client.Download(ctx, first.DownloadURL)
	if err != nil || string(body) != "fixture torrent" || downloads.Load() != 1 {
		t.Fatalf("download err=%v calls=%d", err, downloads.Load())
	}
	receipt, err := json.Marshal(result)
	if err != nil || strings.Contains(string(receipt), "fixture-key") || strings.Contains(string(receipt), "private-guid") || strings.Contains(string(receipt), "magnet:") {
		t.Error("Torznab receipt exposed credentials")
	}
}

func TestTorznabSearchCapabilities(t *testing.T) {
	for _, tc := range []struct{ name, caps, cat string }{
		{"category", `<caps><searching><search available="yes" supportedParams="q,cat"/><tv-search available="no"/></searching></caps>`, "5000"},
		{"plain", `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="imdbid"/></searching></caps>`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var caps, search atomic.Int32
			client := newTorznabFixture(t, "/api", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("t") == "caps" {
					caps.Add(1)
					io.WriteString(w, tc.caps)
					return
				}
				search.Add(1)
				if r.URL.Path != "/api" || q.Get("t") != "search" || q.Get("q") == "" || q.Get("cat") != tc.cat || q.Has("season") {
					t.Error("incorrect fallback query")
				}
				io.WriteString(w, `<rss><channel><title>Direct</title></channel></rss>`)
			})
			result, err := client.SearchWithStatus(context.Background(), []string{"Show S01", "Show", "show"}, []int{5000}, nil)
			if err != nil || result.Status != SearchNoResults || caps.Load() != 1 || search.Load() != 2 || result.Sources[0].Aggregate {
				t.Fatalf("unexpected result %+v, err=%v", result.Sources, err)
			}
		})
	}
}

func TestTorznabRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"error", `<error code="100" description="fixture-key"/>`},
		{"malformed", `<rss><channel>`},
		{"wrong root", `<html>fixture-key</html>`},
		{"no channel", `<rss/>`},
		{"trailing", `<rss><channel/></rss><other/>`},
		{"doctype", `<!DOCTYPE rss><rss><channel/></rss>`},
		{"depth", `<rss><channel>` + strings.Repeat("<x>", 40) + strings.Repeat("</x>", 40) + `</channel></rss>`},
		{"items", `<rss><channel>` + strings.Repeat("<item><title>Show</title></item>", 1001) + `</channel></rss>`},
		{"bytes", `<rss><channel/></rss>` + strings.Repeat(" ", maxSearchBody)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTorznabFixture(t, "/api", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("t") == "caps" {
					io.WriteString(w, fixtureCaps)
					return
				}
				io.WriteString(w, tc.body)
			})
			res, err := client.SearchWithStatus(context.Background(), []string{"Show"}, nil, nil)
			if !errors.Is(err, ErrSearchFailed) || res.Status != SearchFailed || strings.Contains(err.Error(), "fixture-key") || (tc.name == "error" && !errors.Is(err, ErrUnauthorized)) {
				t.Errorf("expected redacted failure, got %s %v", res.Status, err)
			}
		})
	}
}

func TestTorznabKeepsFirstPageOnFailure(t *testing.T) {
	client := newTorznabFixture(t, "/api", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("t") == "caps":
			io.WriteString(w, fixtureCaps)
		case q.Get("offset") == "0":
			fmt.Fprint(w, `<rss><channel><response offset="0" total="2"/><item><title>Show</title><link>/file</link></item></channel></rss>`)
		default:
			http.Error(w, "private", 502)
		}
	})
	var observed bool
	result, err := client.SearchWithStatus(context.Background(), []string{"Show"}, []int{5000}, func(_ string, n int, err error) { observed = n == 1 && err != nil })
	if err != nil || result.Status != SearchPartial || len(result.Releases) != 1 || !observed {
		t.Fatalf("lost partial page or diagnostic: %s, observed=%t err=%v", result.Status, observed, err)
	}
}

func TestTorznabDoesNotGuessWhenCapsAreUnavailable(t *testing.T) {
	for _, tc := range []struct{ body, reason string }{
		{`<caps><searching><search available="no"/><tv-search available="yes" supportedParams="imdbid"/></searching></caps>`, "unsupported_search"},
		{`<error code="100" description="fixture-key"/>`, "unauthorized"},
		{`<html>Unexpected response</html>`, "invalid_response"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			var requests atomic.Int32
			c := newTorznabFixture(t, "/api", func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Query().Get("t") != "caps" {
					t.Error("unexpected search without capabilities")
				}
				io.WriteString(w, tc.body)
			})
			got, err := c.SearchWithStatus(context.Background(), []string{"Show", "Alias"}, []int{5000}, nil)
			if !errors.Is(err, ErrSearchFailed) || requests.Load() != 1 || len(got.Sources) != 1 || got.Sources[0].Reason != tc.reason {
				t.Fatalf("requests=%d receipt=%+v err=%v", requests.Load(), got.Sources, err)
			}
		})
	}
}
