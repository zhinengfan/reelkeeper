package download

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func TestBTAdapterUsesExistingClientsAndNeutralFacts(t *testing.T) {
	hash := strings.Repeat("a", 40)
	var addCalls int32
	qb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/add":
			atomic.AddInt32(&addCalls, 1)
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			if r.FormValue("savepath") != "/downloads" || r.FormValue("category") != "rk-tv" || r.FormValue("tags") != "reelkeeper,job-7" || r.FormValue("autoTMM") != "false" {
				t.Errorf("add form=%v", r.Form)
			}
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			_, _ = w.Write([]byte(`[{"hash":"` + hash + `","name":"Show","size":123,"progress":1,"state":"uploading","save_path":"/downloads","category":"rk-tv","downloaded":123,"amount_left":0}]`))
		case "/api/v2/torrents/files":
			_, _ = w.Write([]byte(`[{"name":"Show S01E01.mkv","size":123,"progress":1,"priority":1,"is_seed":true}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer qb.Close()
	prowlarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveIndexList(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/search" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Api-Key") != "secret" {
			t.Error("missing Prowlarr API key")
		}
		_, _ = w.Write([]byte(`[{"guid":"guid-1","title":"Show S01E01 1080p","size":123,"seeders":4,"indexer":"idx","protocol":"torrent","magnetUrl":"magnet:?xt=urn:btih:` + hash + `","categories":[{"id":5000}]}]`))
	}))
	defer prowlarr.Close()
	prowlarrClient, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: prowlarr.URL, APIKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	qbClient, err := bt.NewQB(bt.QBConfig{URL: qb.URL})
	if err != nil {
		t.Fatal(err)
	}
	index := ReleaseIndex{Client: prowlarrClient}
	adapter, err := NewQBDownloader("qb-main", qbClient)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := index.Search(context.Background(), SearchQuery{Titles: []string{"Show"}, MediaType: "tv", Season: 1, Episode: 1})
	if err != nil || len(candidates) != 1 {
		t.Fatalf("candidates=%+v err=%v", candidates, err)
	}
	candidate := candidates[0]
	if err := index.Hydrate(context.Background(), &candidate); err != nil {
		t.Fatal(err)
	}
	if candidate.ExternalID != hash || candidate.PayloadSHA256 == "" {
		t.Fatalf("candidate=%+v", candidate)
	}
	if err := adapter.Submit(context.Background(), SubmitRequest{Handle: ExternalHandle{InstanceID: "qb-main", ID: hash}, Payload: candidate.Payload, PayloadKind: candidate.PayloadKind, PayloadSHA256: candidate.PayloadSHA256, SavePath: "/downloads", Category: "rk-tv", Tags: []string{"reelkeeper", "job-7"}}); err != nil {
		t.Fatal(err)
	}
	state, found, err := adapter.Inspect(context.Background(), ExternalHandle{InstanceID: "qb-main", ID: hash})
	if err != nil || !found || !state.Complete || state.SavePath != "/downloads" || state.Category != "rk-tv" {
		t.Fatalf("state=%+v found=%v err=%v", state, found, err)
	}
	files, err := adapter.ListFiles(context.Background(), ExternalHandle{InstanceID: "qb-main", ID: hash})
	if err != nil || len(files) != 1 || files[0].Name != "Show S01E01.mkv" {
		t.Fatalf("files=%+v err=%v", files, err)
	}
	if atomic.LoadInt32(&addCalls) != 1 {
		t.Fatalf("add calls=%d", addCalls)
	}
	if adapter.Capabilities().Delete || adapter.Capabilities().ExternalReuse {
		t.Fatal("BT adapter advertised delete/reuse")
	}
}

func TestBTAdapterHydratesTorrentBytesAndRejectsUnknownHash(t *testing.T) {
	torrent := []byte("d4:infod6:lengthi1e4:name4:test12:piece lengthi1e6:pieces0:ee")
	expected, err := bt.InfoHashV1(torrent)
	if err != nil {
		t.Fatal(err)
	}
	var base string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveIndexList(w, r) {
			return
		}
		switch r.URL.Path {
		case "/api/v1/search":
			_, _ = w.Write([]byte(`[{"guid":"g","title":"Show S01E01","size":123,"seeders":1,"protocol":"torrent","downloadUrl":"` + base + `/torrent","categories":[{"id":5000}]}]`))
		case "/torrent":
			_, _ = w.Write(torrent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	base = server.URL
	client, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: server.URL, APIKey: "key"})
	if err != nil {
		t.Fatal(err)
	}
	index := ReleaseIndex{Client: client}
	candidates, err := index.Search(context.Background(), SearchQuery{Titles: []string{"Show"}, MediaType: "tv", Season: 1, Episode: 1})
	if err != nil || len(candidates) != 1 {
		t.Fatalf("candidates=%+v err=%v", candidates, err)
	}
	candidate := candidates[0]
	if err := index.Hydrate(context.Background(), &candidate); err != nil {
		t.Fatal(err)
	}
	if candidate.ExternalID != expected || string(candidate.Payload) != string(torrent) {
		t.Fatalf("candidate=%+v", candidate)
	}
	candidate = Candidate{Title: "unknown", PayloadKind: "torrent", Attributes: map[string]string{}}
	if err := index.Hydrate(context.Background(), &candidate); !errors.Is(err, ErrUnknownHash) {
		t.Fatalf("unknown hash error=%v", err)
	}
}

func TestQBAddFailsIsUncertainSentinel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = w.Write([]byte("Ok."))
			return
		}
		if r.URL.Path == "/api/v2/torrents/add" {
			_, _ = w.Write([]byte("Fails."))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	client, err := bt.NewQB(bt.QBConfig{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Add(context.Background(), "magnet:?xt=urn:btih:"+strings.Repeat("a", 40), "/downloads"); !errors.Is(err, bt.ErrAddRejected) {
		t.Fatalf("Add error=%v", err)
	}
}

func TestBTAdapterRetriesGapsUsingRotatedAliasAndExactCoordinate(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveIndexList(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/search" || r.URL.Query().Get("query") == "" {
			t.Error("unexpected request")
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer s.Close()
	client, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: s.URL, APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	a := ReleaseIndex{Client: client}
	for attempt, required := range []string{"Name S01,Name,别名 S01,别名", "别名 S01,别名,别名 S01E12,Alias S01"} {
		var seen []string
		_, err := a.Search(context.Background(), SearchQuery{Titles: []string{"Name", "别名", "Alias"}, Season: 1, Episode: 12, BySeason: true, Attempt: attempt, Observe: func(q string, _ int, _ error) { seen = append(seen, q) }})
		if err != nil || strings.Join(seen, ",") != required {
			t.Fatalf("actual queries %v, need %s, %v", seen, required, err)
		}
	}
}

func serveIndexList(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/api/v1/indexer":
		_, _ = w.Write([]byte(`[{"id":1,"enable":true}]`))
	case "/api/v1/indexerstatus":
		_, _ = w.Write([]byte("[]"))
	default:
		return false
	}
	return true
}
