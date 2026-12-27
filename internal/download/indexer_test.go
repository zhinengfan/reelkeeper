package download

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func TestMixedInstancesRecordSeparateDiagnostics(t *testing.T) {
	f := newFixture(t)
	var count atomic.Int32
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		switch r.URL.Path {
		case "/api/v1/indexer":
			fmt.Fprint(w, `[{"id":1,"enable":true},{"id":2,"enable":true},{"id":3,"enable":false}]`)
		case "/api/v1/indexerstatus":
			fmt.Fprint(w, "[]")
		case "/api/v1/search":
			if r.URL.Query().Get("indexerIds") != "2" {
				t.Error("unexpected indexer")
			}
			w.Header().Set("Retry-After", "90")
			http.Error(w, "private detail", 429)
		default:
			t.Error("unexpected provider request")
		}
	}))
	defer p.Close()
	n := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.Header.Get("X-Api-Key") != "" {
			t.Error("received another indexer's credentials")
		}
		switch {
		case r.URL.Query().Get("t") == "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/></searching><categories><category id="5000"/></categories></caps>`)
		case r.URL.Path == "/torrent":
			w.Write(f.payload)
		default:
			fmt.Fprintf(w, `<rss xmlns:torznab="urn:torznab"><channel><title>fixture</title><item><title>Test Show S01E01 1080p WEB-DL</title><guid>private-guid</guid><enclosure url="/torrent?apikey=private-feed" length="%d" type="application/x-bittorrent"/><torznab:attr name="category" value="5000"/><torznab:attr name="seeders" value="11"/></item></channel></rss>`, f.adapter.candidates[0].Size)
		}
	}))
	defer n.Close()
	a, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: p.URL, APIKey: "private-key", IndexerIDs: []int{2}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := bt.NewTorznab(bt.TorznabConfig{URL: n.URL + "/api/v2.0/indexers/all/results/torznab"})
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Indexer = Indexers{{ID: "filtered", Client: a}, {ID: "feed", Client: b}}
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobDownloading, 4)
	before := count.Load()
	info, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 1, Limit: 2})
	if err != nil || len(info.Rounds) == 0 {
		t.Fatal("missing evidence", err)
	}
	round := info.Rounds[0]
	data, _ := json.Marshal(round)
	if !round.Partial || len(round.Sources) != 4 || round.Sources[1].Reason != "http_429" || round.Sources[1].RetryAt == 0 || !round.Sources[3].Aggregate || strings.Contains(string(data), "private") || count.Load() != before {
		t.Fatalf("bad status or repeated search: %+v", round.Sources)
	}
}
