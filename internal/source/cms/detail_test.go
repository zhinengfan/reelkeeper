package cms

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const detailTestReferer = "https://www.example.test/"

// TestDetailByID (normal case): the request really uses
// ac=detail&ids=<id>, carries the site headers, and the item decodes.
func TestDetailByID(t *testing.T) {
	const body = `{"code":1,"msg":"ok","list":[{
		"vod_id":39567,
		"vod_name":"爱的迫降",
		"vod_year":"2019",
		"vod_area":"韩国",
		"vod_class":"韩剧",
		"vod_remarks":"全16集",
		"vod_play_from":"lineweb$$$linehls",
		"vod_play_url":"第01集$https://vv.example.test/play/a#第02集$https://vv.example.test/play/b"
	}]}`

	var gotQuery []string
	var gotReferer, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = append(gotQuery, r.URL.Query().Get("ac"), r.URL.Query().Get("ids"))
		gotReferer = r.Header.Get("Referer")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	client := New(Config{
		Key:     "test",
		API:     srv.URL + "/api.php/provide/vod/",
		Referer: detailTestReferer,
		Timeout: 5 * time.Second,
	})
	item, err := client.DetailByID(context.Background(), 39567)
	if err != nil {
		t.Fatalf("DetailByID: %v", err)
	}
	if item.VodID != 39567 || item.VodName != "爱的迫降" || item.VodYear != "2019" {
		t.Errorf("item = %+v, want vod_id=39567 name=爱的迫降 year=2019", item)
	}
	if len(gotQuery) != 2 || gotQuery[0] != "detail" || gotQuery[1] != "39567" {
		t.Errorf("query ac/ids = %q, want [detail 39567]", gotQuery)
	}
	if gotReferer != detailTestReferer {
		t.Errorf("Referer = %q, want %q", gotReferer, detailTestReferer)
	}
	if gotUA != desktopUA {
		t.Errorf("User-Agent = %q, want the desktop UA", gotUA)
	}

	lines := ParseLines(item.PlayFrom, item.PlayURL)
	if len(lines) != 1 || len(lines[0].Episodes) != 2 {
		t.Errorf("parsed lines = %+v, want 1 line with 2 episodes", lines)
	}
}

// TestDetailByIDNotFound (empty result): both an empty
// list and code != 1 are ErrNotFound so the handler can answer 404.
func TestDetailByIDNotFound(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty list", `{"code":1,"msg":"ok","list":[]}`},
		{"code zero", `{"code":0,"msg":"no data","list":[]}`},
		{"missing list", `{"code":1,"msg":"ok"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			client := New(Config{Key: "test", API: srv.URL + "/api.php/provide/vod/"})
			_, err := client.DetailByID(context.Background(), 1)
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("error = %v, want ErrNotFound", err)
			}
		})
	}
}

// TestDetailByIDBadJSON covers the malformed-response branch.
func TestDetailByIDBadJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<html>rate limited</html>`)
	}))
	defer srv.Close()

	client := New(Config{Key: "test", API: srv.URL + "/api.php/provide/vod/"})
	_, err := client.DetailByID(context.Background(), 1)
	if err == nil {
		t.Fatal("DetailByID accepted malformed JSON")
	}
	if !strings.Contains(err.Error(), "decode JSON") {
		t.Errorf("error = %q, want it to mention decode JSON", err)
	}
}

// TestDetailByIDHTTPError keeps transport failures contextual.
func TestDetailByIDHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden by referer", http.StatusForbidden)
	}))
	defer srv.Close()

	client := New(Config{Key: "test", API: srv.URL + "/api.php/provide/vod/"})
	_, err := client.DetailByID(context.Background(), 1)
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("error = %v, want an HTTP 403 error", err)
	}
}

// TestDetailByIDRejectsBadID and the ID-mismatch guard protect the strm
// contract: a wrong ID must never silently resolve to another show.
func TestDetailByIDRejectsBadID(t *testing.T) {
	client := New(Config{Key: "test", API: "https://example.test/api.php/provide/vod/"})
	for _, id := range []int64{0, -1} {
		if _, err := client.DetailByID(context.Background(), id); err == nil {
			t.Errorf("DetailByID(%d) returned nil error", id)
		}
	}
}

func TestDetailByIDRejectsMismatchedItem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"code":1,"list":[{"vod_id":999,"vod_name":"别的剧"}]}`)
	}))
	defer srv.Close()

	client := New(Config{Key: "test", API: srv.URL + "/api.php/provide/vod/"})
	_, err := client.DetailByID(context.Background(), 39567)
	if err == nil || !strings.Contains(err.Error(), "returned vod_id=999") {
		t.Fatalf("error = %v, want an ID mismatch error", err)
	}
}

// TestEpisodeCandidates covers the shared ep-index helper used by both the
// strm writer and playback.
func TestEpisodeCandidates(t *testing.T) {
	lines := []Line{
		{Name: "short", Episodes: []Episode{{URL: "a1"}, {URL: "a2"}}},
		{Name: "long", Episodes: []Episode{{URL: "b1"}, {URL: "b2"}, {URL: "b3"}}},
	}
	if got := MaxEpisodes(lines); got != 3 {
		t.Errorf("MaxEpisodes = %d, want 3", got)
	}
	got := EpisodeCandidates(lines, 2)
	if len(got) != 2 || got[0].URL != "a2" || got[1].URL != "b2" {
		t.Errorf("EpisodeCandidates(2) = %+v, want a2 then b2", got)
	}
	if got := EpisodeCandidates(lines, 3); len(got) != 1 || got[0].URL != "b3" {
		t.Errorf("EpisodeCandidates(3) = %+v, want only b3", got)
	}
	if got := EpisodeCandidates(lines, 4); len(got) != 0 {
		t.Errorf("EpisodeCandidates(4) = %+v, want none", got)
	}
}

func TestDetailByIDCanceledCacheHit(t *testing.T) {
	server := newEndpointTestServer(t, http.StatusOK, `{"code":1,"list":[{"vod_id":7}]}`)
	client := testClient(t, server.URL)
	if _, err := client.DetailByID(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.DetailByID(ctx, 7); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled detail lookup returned %v", err)
	}
}

func TestDetailByIDWithCoolingMirror(t *testing.T) {
	clock := freezeHealthClock(t)
	primary := newEndpointTestServer(t, http.StatusOK, `{"code":1,"list":[]}`)
	mirror := newEndpointTestServer(t, http.StatusForbidden, "")
	client := New(Config{Key: t.Name(), Endpoints: []Endpoint{
		{API: primary.URL, SharedID: true}, {API: mirror.URL, SharedID: true},
	}})
	ctx := context.Background()
	if _, err := client.DetailByID(ctx, 7); err == nil {
		t.Fatal("expected initial mirror failure")
	}
	mirror.setAnswer(http.StatusOK, `{"code":1,"list":[{"vod_id":7}]}`)
	if _, err := client.DetailByID(ctx, 7); !errors.Is(err, ErrEndpointsCoolingDown) {
		t.Errorf("mirror still cooling: %v, want cooldown", err)
	}
	clock.advance(endpointCooldownBase + egressPlaybackWindow)
	if item, err := client.DetailByID(ctx, 7); err != nil || item == nil || item.Endpoint.API != mirror.URL {
		t.Errorf("mirror recovered: item=%v err=%v", item, err)
	}
}
