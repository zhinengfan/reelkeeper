package discover

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// cmsTestList is one AppleCMS list response with a site duplicate and an
// unusable entry, so the mapping test also covers dedupe/skip.
const cmsTestList = `{"code":1,"msg":"数据列表","page":1,"list":[
	{"vod_id":39567,"vod_name":"黑暗荣耀","vod_year":"2022","vod_area":"韩国","vod_class":"韩剧","vod_remarks":"更新至16集","vod_score":"8.9"},
	{"vod_id":39567,"vod_name":"黑暗荣耀 重复","vod_year":"2022","vod_area":"韩国","vod_class":"韩剧","vod_remarks":"","vod_score":8.9},
	{"vod_id":0,"vod_name":"   ","vod_year":"","vod_area":"","vod_class":"","vod_remarks":"","vod_score":""},
	{"vod_id":39568,"vod_name":"财阀家的小儿子","vod_year":2022,"vod_area":"韩国","vod_class":"韩剧","vod_remarks":"","vod_score":8.1}
]}`

// cmsTestServer serves class-list responses and records the query keys it saw.
type cmsTestServer struct {
	*httptest.Server
	mu      sync.Mutex
	queries []string
}

// newCMSTestServer starts a server whose handler decides the response from the
// request query. ac=detail is always required.
func newCMSTestServer(t *testing.T, respond func(url string, query map[string]string) (status int, body string)) *cmsTestServer {
	t.Helper()
	server := &cmsTestServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api.php/provide/vod/" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("User-Agent"); !strings.HasPrefix(got, "Mozilla/5.0") {
			t.Errorf("User-Agent = %q, want the adapter's browser UA", got)
		}
		if got := r.Header.Get("Referer"); got != "https://www.alpha.example/" {
			t.Errorf("Referer = %q, want the configured site domain", got)
		}
		query := make(map[string]string, len(r.URL.Query()))
		for key := range r.URL.Query() {
			query[key] = r.URL.Query().Get(key)
		}
		if query["ac"] != "detail" {
			t.Errorf("ac = %q, want detail (query %q)", query["ac"], r.URL.RawQuery)
		}
		server.mu.Lock()
		server.queries = append(server.queries, r.URL.RawQuery)
		server.mu.Unlock()

		status, body := respond(r.URL.String(), query)
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *cmsTestServer) recordedQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.queries))
	copy(out, s.queries)
	return out
}

// newCMSTestSource builds a CMS source pointing at the test server.
func newCMSTestSource(server *cmsTestServer) *CMSSource {
	return NewCMS(CMSConfig{Site: cms.Config{
		Key:     "demoalpha",
		Name:    "示例甲",
		API:     server.URL + "/api.php/provide/vod/",
		Referer: "https://www.alpha.example/",
	}})
}

// TestCMSPullTriesTypeIDFirst, first half: a numeric
// category is requested as t=<number>; when it works, class is never tried.
func TestCMSPullTriesTypeIDFirst(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, query map[string]string) (int, string) {
		if query["t"] == "3" {
			return http.StatusOK, cmsTestList
		}
		return http.StatusOK, `{"code":0,"list":[]}`
	})

	candidates, err := newCMSTestSource(server).Pull(context.Background(), Options{Class: "3", Limit: 10})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	queries := server.recordedQueries()
	if len(queries) != 1 {
		t.Fatalf("requests = %v, want one (t worked)", queries)
	}
	if !strings.Contains(queries[0], "t=3") || strings.Contains(queries[0], "class=") {
		t.Errorf("query = %q, want ac=detail&t=3 only", queries[0])
	}
	// The duplicate vod_id and the empty title are dropped.
	if len(candidates) != 2 {
		t.Fatalf("candidates = %d, want 2: %+v", len(candidates), candidates)
	}

	first := candidates[0]
	if first.Title != "黑暗荣耀" {
		t.Errorf("Title = %q", first.Title)
	}
	if first.Year != 2022 {
		t.Errorf("Year = %d, want 2022", first.Year)
	}
	if first.MediaType != MediaTV {
		t.Errorf("MediaType = %q, want tv", first.MediaType)
	}
	if first.Origin != "KR" {
		t.Errorf("Origin = %q, want KR", first.Origin)
	}
	if first.ExternalID != "39567" {
		t.Errorf("ExternalID = %q, want 39567", first.ExternalID)
	}
	if first.Source != "cms:demoalpha" {
		t.Errorf("Source = %q, want cms:demoalpha", first.Source)
	}
	if want := "更新至16集 · site=demoalpha"; first.Remark != want {
		t.Errorf("Remark = %q, want %q", first.Remark, want)
	}
	if first.Score != 8.9 {
		t.Errorf("Score = %v, want 8.9", first.Score)
	}
	// A missing vod_remarks keeps the site key so sourcing still knows the site.
	if want := "site=demoalpha"; candidates[1].Remark != want {
		t.Errorf("second Remark = %q, want %q", candidates[1].Remark, want)
	}
}

// TestCMSPullFallsBackToClassName, second half: t=<id>
// returns nothing, so the source retries with class=<name> and succeeds.
func TestCMSPullFallsBackToClassName(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, query map[string]string) (int, string) {
		if query["class"] == "韩剧" {
			return http.StatusOK, cmsTestList
		}
		return http.StatusOK, `{"code":0,"list":[]}`
	})

	candidates, err := newCMSTestSource(server).Pull(context.Background(), Options{Class: "韩剧", Limit: 10})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	queries := server.recordedQueries()
	if len(queries) != 1 {
		t.Fatalf("requests = %v, want one (a non-numeric class cannot use t)", queries)
	}
	if !strings.Contains(queries[0], "class=%E9%9F%A9%E5%89%A7") {
		t.Errorf("query = %q, want the URL-encoded class name", queries[0])
	}
	if len(candidates) != 2 {
		t.Fatalf("candidates = %d, want 2", len(candidates))
	}
}

// TestCMSPullTriesTThenClass pins the probe order for a numeric class.
func TestCMSPullTriesTThenClass(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, query map[string]string) (int, string) {
		if query["class"] == "3" {
			return http.StatusOK, cmsTestList
		}
		// t=3 exists but returns nothing for this site.
		return http.StatusOK, `{"code":1,"list":[]}`
	})

	if _, err := newCMSTestSource(server).Pull(context.Background(), Options{Class: "3"}); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	queries := server.recordedQueries()
	if len(queries) != 2 {
		t.Fatalf("requests = %v, want 2 (t then class)", queries)
	}
	if !strings.Contains(queries[0], "t=3") {
		t.Errorf("first request = %q, want t=3", queries[0])
	}
	if !strings.Contains(queries[1], "class=3") {
		t.Errorf("second request = %q, want class=3", queries[1])
	}
}

// TestCMSPullFailsWithoutFabricating: when neither
// parameter yields items, Pull must return an explicit error — never an empty
// list pretending there is nothing new.
func TestCMSPullFailsWithoutFabricating(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, _ map[string]string) (int, string) {
		return http.StatusOK, `{"code":0,"msg":"not found","list":[]}`
	})

	candidates, err := newCMSTestSource(server).Pull(context.Background(), Options{Class: "3", Limit: 5})
	if err == nil {
		t.Fatal("Pull succeeded on two empty responses, want an error")
	}
	if candidates != nil {
		t.Errorf("candidates = %+v, want nil (no fabricated results)", candidates)
	}
	for _, want := range []string{"demoalpha", "category", "t=3", "class=3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to mention %q", err, want)
		}
	}
	if got := server.recordedQueries(); len(got) != 2 {
		t.Errorf("requests = %v, want 2 (both parameters tried)", got)
	}
}

// TestCMSPullTriesClassAfterHTTPError covers a site that rejects t= with a
// 500 but serves class= normally.
func TestCMSPullTriesClassAfterHTTPError(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, query map[string]string) (int, string) {
		if query["class"] == "3" {
			return http.StatusOK, cmsTestList
		}
		return http.StatusInternalServerError, "<html>boom</html>"
	})

	candidates, err := newCMSTestSource(server).Pull(context.Background(), Options{Class: "3"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 2 {
		t.Errorf("candidates = %d, want 2 (class fallback)", len(candidates))
	}
}

// TestCMSPullFailsOverToEndpointMirror pins that discovery uses the same
// endpoint policy as search: a network-failing primary is put into cooldown,
// the shared mirror answers with its own Referer, and the category items are
// mapped normally. (An HTTP status does not cool an endpoint — see the cms
// package tests — so this uses a closed listener for the primary.)
func TestCMSPullFailsOverToEndpointMirror(t *testing.T) {
	const mirrorReferer = "https://mirror.example.test/"
	var mirrorHits atomic.Int64

	primary := httptest.NewServer(http.NotFoundHandler())
	primaryURL := primary.URL
	primary.Close()

	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorHits.Add(1)
		if got := r.Header.Get("Referer"); got != mirrorReferer {
			t.Errorf("mirror Referer = %q, want %q", got, mirrorReferer)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, cmsTestList)
	}))
	t.Cleanup(mirror.Close)

	source := NewCMS(CMSConfig{Site: cms.Config{
		Key:     "demoalpha",
		Name:    "示例甲",
		Referer: "https://www.alpha.example/",
		Endpoints: []cms.Endpoint{
			{API: primaryURL + "/api.php/provide/vod/", Referer: "https://www.alpha.example/", SharedID: true},
			{API: mirror.URL + "/api.php/provide/vod/", Referer: mirrorReferer, SharedID: true},
		},
	}})

	candidates, err := source.Pull(context.Background(), Options{Class: "韩剧", Limit: 10})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 2 {
		t.Fatalf("candidates = %d, want 2 from the mirror", len(candidates))
	}
	if mirrorHits.Load() != 1 {
		t.Errorf("mirror hits = %d, want 1 (one failover)", mirrorHits.Load())
	}
	// A second pull inside the cooldown must go straight to the mirror; the
	// primary is a closed listener, so any attempt would be visible as a slow
	// network failure rather than a successful pull.
	if _, err := source.Pull(context.Background(), Options{Class: "韩剧", Limit: 10}); err != nil {
		t.Fatalf("second Pull: %v", err)
	}
	if mirrorHits.Load() != 2 {
		t.Errorf("mirror hits = %d, want 2 (second pull served by the mirror)", mirrorHits.Load())
	}
}

// TestCMSPullRequiresClass rejects an empty category instead of guessing one.
func TestCMSPullRequiresClass(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, _ map[string]string) (int, string) {
		return http.StatusOK, cmsTestList
	})
	if _, err := newCMSTestSource(server).Pull(context.Background(), Options{}); err == nil {
		t.Fatal("Pull with an empty class succeeded, want an error")
	}
	if got := server.recordedQueries(); len(got) != 0 {
		t.Errorf("requests = %v, want none", got)
	}
}

// TestCMSPullHonorsLimitAndAnimeInference checks Limit and the media-type hint.
func TestCMSPullHonorsLimitAndAnimeInference(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, _ map[string]string) (int, string) {
		return http.StatusOK, cmsTestList
	})
	source := NewCMS(CMSConfig{Site: cms.Config{
		Key: "demoalpha", API: server.URL + "/api.php/provide/vod/",
		Referer: "https://www.alpha.example/",
	}})
	candidates, err := source.Pull(context.Background(), Options{Class: "动漫", Limit: 1})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(candidates))
	}
	if candidates[0].MediaType != MediaAnime {
		t.Errorf("MediaType = %q, want anime for a 动漫 category", candidates[0].MediaType)
	}
	// No explicit Referer: the API origin is used, so the request is still
	// browser-like.
}

// TestCMSClassParamsOrder documents the probe order rule.
func TestCMSClassParamsOrder(t *testing.T) {
	numeric := cmsClassParams("3")
	if len(numeric) != 2 || numeric[0].key != "t" || numeric[1].key != "class" {
		t.Errorf("numeric params = %+v, want t then class", numeric)
	}
	named := cmsClassParams("韩剧")
	if len(named) != 1 || named[0].key != "class" {
		t.Errorf("named params = %+v, want class only", named)
	}
}

// TestCMSOriginFromArea covers the vod_area heuristics.
func TestCMSOriginFromArea(t *testing.T) {
	cases := map[string]string{
		"韩国":   "KR",
		"中国香港": "HK",
		"台湾":   "TW",
		"中国大陆": "CN",
		"内地":   "CN",
		"日本":   "JP",
		"美国":   "US",
		"英国":   "GB",
		"泰国":   "TH",
		"":     "",
		"其它":   "",
		// Bare "UK" is matched as a token, so it no longer claims Ukraine as GB.
		"Ukraine": "",
		// A co-production keeps the historical first-match answer (scoring and
		// discovery semantics are unchanged); the hard region filter is the layer
		// that refuses to collapse it, see internal/select.
		"韩国 / 中国香港": "HK",
	}
	for area, want := range cases {
		if got := CMSOriginFromArea(area); got != want {
			t.Errorf("CMSOriginFromArea(%q) = %q, want %q", area, got, want)
		}
	}
}

// TestCMSYearParsing only accepts a plausible four-digit year.
func TestCMSYearParsing(t *testing.T) {
	cases := map[string]int{
		"2022":       2022,
		"2022-10-05": 2022,
		"":           0,
		"202":        0,
		"abcd":       0,
		"1202":       0,
	}
	for raw, want := range cases {
		if got := cmsYear(raw); got != want {
			t.Errorf("cmsYear(%q) = %d, want %d", raw, got, want)
		}
	}
}

// TestCMSInferMediaType covers the class-name heuristics.
func TestCMSInferMediaType(t *testing.T) {
	cases := []struct {
		class, vodClass, want string
	}{
		{"动漫", "", MediaAnime},
		{"", "国产动漫", MediaAnime},
		{"动作片", "", MediaMovie},
		{"电影", "", MediaMovie},
		{"韩剧", "韩剧", MediaTV},
	}
	for _, tc := range cases {
		if got := inferCMSMediaType(tc.class, tc.vodClass); got != tc.want {
			t.Errorf("inferCMSMediaType(%q, %q) = %q, want %q",
				tc.class, tc.vodClass, got, tc.want)
		}
	}
}

// TestCMSCandidateMapsSharedItem pins that discovery consumes the adapter's
// cms.Item contract (vod_score included) instead of decoding its own copy of the
// wire format. Scalar/schema decoding is the adapter's test (internal/source/cms).
func TestCMSCandidateMapsSharedItem(t *testing.T) {
	source := NewCMS(CMSConfig{Site: cms.Config{Key: "demoalpha", API: "https://example.test/api.php/provide/vod/"}})
	candidates := source.toCandidates([]cms.Item{{
		VodID: 42, VodName: "黑暗荣耀", VodYear: "2022", VodArea: "韩国", VodClass: "韩剧", VodScore: 8.9,
	}}, "韩剧", 5)
	if len(candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(candidates))
	}
	item := candidates[0]
	if item.ExternalID != "42" || item.Year != 2022 || item.Score != 8.9 || item.Source != "cms:demoalpha" {
		t.Errorf("candidate = %+v", item)
	}
}

func TestCMSPullRequiresUsableClassResults(t *testing.T) {
	server := newCMSTestServer(t, func(_ string, query map[string]string) (int, string) {
		if query["class"] == "3" {
			return http.StatusOK, `{"list":[{"vod_name":"Example","type_name":"动作片"}]}`
		}
		return http.StatusOK, `{"list":[{"vod_name":" "}]}`
	})
	source := newCMSTestSource(server)
	candidates, err := source.Pull(context.Background(), Options{Class: "3"})
	if err != nil || len(candidates) != 1 || candidates[0].MediaType != MediaMovie {
		t.Errorf("numeric class = %+v, err %v, want one movie", candidates, err)
	}
	if _, err := source.Pull(context.Background(), Options{Class: "韩剧"}); err == nil {
		t.Error("nameless class response succeeded")
	}
}
