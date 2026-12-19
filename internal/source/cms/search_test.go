package cms

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchNormal(t *testing.T) {
	var sawAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		sawAccept = r.Header.Get("Accept")
		if r.URL.Path != "/api.php/provide/vod/" {
			t.Errorf("path = %q, want API base", r.URL.Path)
		}
		if got := r.URL.Query().Get("ac"); got != "detail" {
			t.Errorf("ac = %q, want detail", got)
		}
		if got := r.URL.Query().Get("wd"); got != "爱的迫降" {
			t.Errorf("wd = %q, want 爱的迫降", got)
		}
		if got := r.URL.Query().Get("token"); got != "abc" {
			t.Errorf("token = %q, want preserved query param abc", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": 1,
			"msg": "数据列表",
			"list": [
				{
					"vod_id": 39567,
					"vod_name": "爱的迫降",
					"vod_year": "2019",
					"vod_area": "韩国",
					"vod_class": "剧情,喜剧,爱情,韩剧",
					"vod_remarks": "第16集",
					"vod_play_from": "lineweb$$$linehls",
					"vod_play_url": "第01集$https://a/1.m3u8#第02集$https://a/2.m3u8$$$第01集$https://b/1.m3u8"
				},
				{
					"vod_id": "42",
					"vod_name": "另一部韩剧",
					"vod_year": 2024,
					"vod_area": "韩国",
					"type_name": "韩剧",
					"vod_play_from": "m3u8",
					"vod_play_url": "第01集$https://c/1.m3u8"
				}
			]
		}`))
	}))
	defer srv.Close()

	c := testClient(t, srv.URL+"/api.php/provide/vod/?token=abc")
	items, err := c.Search(context.Background(), "爱的迫降")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	if sawAccept != "application/json" {
		t.Errorf("Accept = %q, want application/json", sawAccept)
	}

	first := items[0]
	if first.VodID != 39567 || first.VodName != "爱的迫降" || first.VodYear != "2019" ||
		first.VodArea != "韩国" || first.VodClass != "剧情,喜剧,爱情,韩剧" || first.VodRemarks != "第16集" {
		t.Errorf("first item = %+v", first)
	}
	if first.PlayFrom != "lineweb$$$linehls" {
		t.Errorf("PlayFrom = %q", first.PlayFrom)
	}

	// Numeric id/year and the type_name alias must survive decoding.
	second := items[1]
	if second.VodID != 42 {
		t.Errorf("second.VodID = %d, want 42 (numeric string)", second.VodID)
	}
	if second.VodYear != "2024" {
		t.Errorf("second.VodYear = %q, want \"2024\" (numeric JSON)", second.VodYear)
	}
	if second.VodClass != "韩剧" {
		t.Errorf("second.VodClass = %q, want type_name fallback 韩剧", second.VodClass)
	}
}

func TestSearchCodeNotOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		_, _ = w.Write([]byte(`{"code":0,"msg":"没有数据","list":[{"vod_id":1,"vod_name":"x"}]}`))
	}))
	defer srv.Close()

	items, err := testClient(t, srv.URL).Search(context.Background(), "x")
	if err != nil {
		t.Fatalf("Search: %v, want nil error for code!=1", err)
	}
	if items == nil || len(items) != 0 {
		t.Fatalf("items = %#v, want empty non-nil slice", items)
	}
}

func TestSearchEmptyList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		_, _ = w.Write([]byte(`{"code":1,"msg":"数据列表","list":[]}`))
	}))
	defer srv.Close()

	items, err := testClient(t, srv.URL).Search(context.Background(), "不存在的剧")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if items == nil || len(items) != 0 {
		t.Fatalf("items = %#v, want empty non-nil slice", items)
	}
}

func TestSearchNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	items, err := testClient(t, srv.URL).Search(context.Background(), "x")
	if err == nil {
		t.Fatal("Search: nil error, want HTTP error")
	}
	if items != nil {
		t.Fatalf("items = %#v, want nil on error", items)
	}
	if !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("error = %q, want the HTTP status", err)
	}
	// The upstream body is not part of the message: it can echo the request
	// (including an API key in the query) and travels into player responses.
	if strings.Contains(err.Error(), "upstream down") {
		t.Fatalf("error = %q, want no upstream response body", err)
	}
}

func TestSearchBadJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		_, _ = w.Write([]byte(`{"code":1,"list":[{"vod_id":`))
	}))
	defer srv.Close()

	items, err := testClient(t, srv.URL).Search(context.Background(), "x")
	if err == nil {
		t.Fatal("Search: nil error, want JSON decode error")
	}
	if items != nil {
		t.Fatalf("items = %#v, want nil on error", items)
	}
	if !strings.Contains(err.Error(), "decode JSON") {
		t.Fatalf("error = %q, want decode JSON context", err)
	}
	// The json error itself stays reachable: the message is context, not the
	// whole cause (the old %s form broke errors.Is/As here).
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Errorf("error = %v, want the json syntax error reachable", err)
	}
}

func TestSearchRejectsEmptyKeyword(t *testing.T) {
	c := New(Config{Key: "test"})
	if _, err := c.Search(context.Background(), "   "); err == nil {
		t.Fatal("Search: nil error for empty keyword")
	}
}

func TestSearchRejectsInvalidAPI(t *testing.T) {
	c := New(Config{Key: "test", API: "not-a-url"})
	if _, err := c.Search(context.Background(), "x"); err == nil {
		t.Fatal("Search: nil error for non-absolute API")
	}
}

func TestSearchPreservesExactIntegerIDs(t *testing.T) {
	server := newEndpointTestServer(t, http.StatusOK, `{"code":1,"list":[{"vod_id":"9007199254740993.0"},{"vod_id":7e2}]}`)
	items, err := testClient(t, server.URL).Search(context.Background(), "test")
	if err != nil || len(items) != 2 {
		t.Fatalf("search returned %v, %v", items, err)
	}
	if items[0].VodID != 9007199254740993 || items[1].VodID != 700 {
		t.Errorf("decoded ids = %d and %d", items[0].VodID, items[1].VodID)
	}
}

func TestDetailRejectsFractionalID(t *testing.T) {
	server := newEndpointTestServer(t, http.StatusOK, `{"code":1,"list":[{"vod_id":7.9}]}`)
	if item, err := testClient(t, server.URL).DetailByID(context.Background(), 7); err == nil {
		t.Fatalf("accepted fractional vod_id as %d", item.VodID)
	}
}

func TestSearchNonfiniteScore(t *testing.T) {
	server := newEndpointTestServer(t, http.StatusOK, `{"code":1,"list":[{"vod_id":7,"vod_score":"NaN"}]}`)
	items, err := testClient(t, server.URL).Search(context.Background(), "test")
	if err != nil || len(items) != 1 {
		t.Fatalf("search returned %v, %v", items, err)
	}
	if items[0].VodScore != 0 {
		t.Errorf("invalid score decoded as %v, want 0", items[0].VodScore)
	}
}
