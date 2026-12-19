package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/discover"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// discoverCLIBangumiStub serves one Bangumi rank subject.
func discoverCLIBangumiStub(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/subjects" {
			t.Errorf("bangumi path = %q", r.URL.Path)
		}
		if r.Header.Get("User-Agent") == "" {
			t.Errorf("bangumi request had an empty User-Agent")
		}
		fmt.Fprint(w, `{"data":[{"id":326,"name":"攻殻機動隊 S.A.C. 2nd GIG",
			"name_cn":"攻壳机动队 S.A.C. 2nd GIG","date":"2004-01-01",
			"platform":"TV","rating":{"score":9.2}}],"total":1,"limit":20,"offset":0}`)
	}))
	t.Cleanup(server.Close)
	return server
}

// discoverCLIMikanStub serves one episode of a real Mikan Classic feed.
func discoverCLIMikanStub(t *testing.T) *httptest.Server {
	t.Helper()
	const feed = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0"><channel><title>test</title>
<item>
  <title>[ANi] FX Senshi KURUMICHAN /  FX 战士久留美 - 04 [1080P][Baha][WEB-DL][AAC AVC][CHT][MP4]</title>
  <guid>https://feed.example/Home/Episode/abc</guid>
  <link>https://feed.example/Home/Episode/abc</link>
  <pubDate>2026-10-23T02:30:46.648847</pubDate>
</item>
</channel></rss>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/RSS/Classic" {
			t.Errorf("mikan path = %q", r.URL.Path)
		}
		if ua := r.Header.Get("User-Agent"); !strings.HasPrefix(ua, "Mozilla/5.0") {
			t.Errorf("mikan User-Agent = %q, want a browser UA", ua)
		}
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		fmt.Fprint(w, feed)
	}))
	t.Cleanup(server.Close)
	return server
}

// discoverCMSStub is a CMS classification endpoint that records which
// parameter each request used.
type discoverCMSStub struct {
	*httptest.Server
	mu      sync.Mutex
	queries []string
}

// newDiscoverCMSStub starts a stub whose respond func sees the request query.
// Path is the AppleCMS API base.
func newDiscoverCMSStub(t *testing.T, respond func(query map[string]string) (status int, body string)) *discoverCMSStub {
	t.Helper()
	stub := &discoverCMSStub{}
	stub.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api.php/provide/vod/" {
			t.Errorf("cms path = %q", r.URL.Path)
		}
		query := make(map[string]string, len(r.URL.Query()))
		for key := range r.URL.Query() {
			query[key] = r.URL.Query().Get(key)
		}
		if query["ac"] != "detail" {
			t.Errorf("cms ac = %q, want detail", query["ac"])
		}
		stub.mu.Lock()
		stub.queries = append(stub.queries, r.URL.RawQuery)
		stub.mu.Unlock()

		status, body := respond(query)
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(stub.Close)
	return stub
}

func (s *discoverCMSStub) recordedQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.queries))
	copy(out, s.queries)
	return out
}

// writeDiscoverSourcesYAML writes a one-site sources.yaml into dir.
func writeDiscoverSourcesYAML(t *testing.T, dir, key, api string) {
	t.Helper()
	body := fmt.Sprintf(`cms:
  - key: %s
    name: 测试站
    api: %s
    referer: https://www.alpha.example/
    alive: true
`, key, api)
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
}

// discoverCLIStoredTitles is defined in discover_pull_test.go; this file only
// adds stubs and the pull tests.

// TestDiscoverPullBangumiWritesRows at the unit level:
// the CLI pulls Bangumi and the candidate really lands in the registry.
func TestDiscoverPullBangumiWritesRows(t *testing.T) {
	dir := t.TempDir()
	server := discoverCLIBangumiStub(t)

	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "bangumi",
		"--bangumi-base", server.URL, "--limit", "1", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("pull: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverPull(t, stdout)
	if result.Pulled != 1 || result.New != 1 {
		t.Fatalf("result = pulled %d new %d, want 1/1", result.Pulled, result.New)
	}
	item := result.Items[0]
	if item.Source != "bangumi" || item.Year != 2004 || item.Origin != "JP" {
		t.Errorf("item = %+v", item)
	}
	if item.Status != discoverStatusNew || item.TMDBID >= 0 {
		t.Errorf("item = %+v, want new with a negative ID", item)
	}

	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) != 1 {
		t.Fatalf("titles = %d, want 1", len(titles))
	}
	if got := titles[0].DiscoveredFrom; got == nil || *got != "bangumi:rank" {
		t.Errorf("discovered_from = %v, want bangumi:rank", got)
	}
	if titles[0].MediaType != discover.MediaTV {
		t.Errorf("media_type = %q, want tv (registry only allows tv|movie)", titles[0].MediaType)
	}
}

// TestDiscoverPullMikanWritesRows is the other half of.
func TestDiscoverPullMikanWritesRows(t *testing.T) {
	dir := t.TempDir()
	server := discoverCLIMikanStub(t)

	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "mikan",
		"--mikan-base", server.URL, "--limit", "1", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("pull: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverPull(t, stdout)
	if result.Pulled != 1 || result.New != 1 {
		t.Fatalf("result = pulled %d new %d, want 1/1", result.Pulled, result.New)
	}
	item := result.Items[0]
	if item.Source != "mikan" || item.Title == "" || item.Origin != "JP" {
		t.Errorf("item = %+v", item)
	}

	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) != 1 {
		t.Fatalf("titles = %d, want 1", len(titles))
	}
	if got := titles[0].DiscoveredFrom; got == nil || *got != "mikan:classic" {
		t.Errorf("discovered_from = %v, want mikan:classic", got)
	}
}

// TestDiscoverPullCMSFallsBackToClass end to end: the
// site key comes from sources.yaml, t=<id> returns nothing, class=<name> works,
// and the row records "cms:<siteKey>" so sourcing knows which site has it.
func TestDiscoverPullCMSFallsBackToClass(t *testing.T) {
	dir := t.TempDir()
	stub := newDiscoverCMSStub(t, func(query map[string]string) (int, string) {
		if query["class"] == "韩剧" {
			return http.StatusOK, `{"code":1,"list":[{"vod_id":39567,"vod_name":"黑暗荣耀",
				"vod_year":"2022","vod_area":"韩国","vod_class":"韩剧",
				"vod_remarks":"更新至16集","vod_score":"8.9"}]}`
		}
		return http.StatusOK, `{"code":1,"list":[]}`
	})
	writeDiscoverSourcesYAML(t, dir, "demoalpha", stub.URL+"/api.php/provide/vod/")

	// t is not tried for a non-numeric class, so the single request is class.
	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "cms",
		"--site", "demoalpha", "--class", "韩剧", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("pull: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverPull(t, stdout)
	if result.Pulled != 1 || result.New != 1 {
		t.Fatalf("result = pulled %d new %d, want 1/1", result.Pulled, result.New)
	}
	queries := stub.recordedQueries()
	if len(queries) != 1 || !strings.Contains(queries[0], "class=%E9%9F%A9%E5%89%A7") {
		t.Errorf("queries = %v, want one URL-encoded class request", queries)
	}

	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) != 1 {
		t.Fatalf("titles = %d, want 1", len(titles))
	}
	if got := titles[0].DiscoveredFrom; got == nil || *got != "cms:demoalpha" {
		t.Errorf("discovered_from = %v, want cms:demoalpha", got)
	}
	if titles[0].Year == nil || *titles[0].Year != 2022 {
		t.Errorf("year = %v, want 2022", titles[0].Year)
	}
	if titles[0].Origin == nil || *titles[0].Origin != "KR" {
		t.Errorf("origin = %v, want KR", titles[0].Origin)
	}
}

// TestDiscoverPullCMSNumericTriesBothParameters: the other
// half — a numeric --class is requested as t=<id> first, then class=<name>.
func TestDiscoverPullCMSNumericTriesBothParameters(t *testing.T) {
	dir := t.TempDir()
	stub := newDiscoverCMSStub(t, func(query map[string]string) (int, string) {
		if query["class"] == "3" {
			return http.StatusOK, `{"code":1,"list":[{"vod_id":1,"vod_name":"黑暗荣耀",
				"vod_year":"2022","vod_area":"韩国","vod_class":"韩剧"}]}`
		}
		return http.StatusOK, `{"code":0,"list":[]}`
	})
	writeDiscoverSourcesYAML(t, dir, "demoalpha", stub.URL+"/api.php/provide/vod/")

	if _, stderr, err := runRoot(t, "discover", "pull", "--source", "cms",
		"--site", "demoalpha", "--class", "3", "--config", dir, "--json"); err != nil {
		t.Fatalf("pull: %v\nstderr=%s", err, stderr)
	}
	queries := stub.recordedQueries()
	if len(queries) != 2 || !strings.Contains(queries[0], "t=3") || !strings.Contains(queries[1], "class=3") {
		t.Errorf("queries = %v, want t=3 then class=3", queries)
	}
}

// TestDiscoverPullCMSFailureWritesNothing end to end:
// both parameters fail → the command errors and no row is fabricated.
func TestDiscoverPullCMSFailureWritesNothing(t *testing.T) {
	dir := t.TempDir()
	stub := newDiscoverCMSStub(t, func(_ map[string]string) (int, string) {
		return http.StatusOK, `{"code":0,"msg":"empty","list":[]}`
	})
	writeDiscoverSourcesYAML(t, dir, "demoalpha", stub.URL+"/api.php/provide/vod/")

	_, _, err := runRoot(t, "discover", "pull", "--source", "cms",
		"--site", "demoalpha", "--class", "3", "--config", dir)
	if err == nil {
		t.Fatal("cms pull succeeded on empty responses, want an error")
	}
	if !strings.Contains(err.Error(), "no class parameter worked") {
		t.Errorf("error = %v, want the class probe failure", err)
	}
	if titles := discoverCLIStoredTitles(t, dir); len(titles) != 0 {
		t.Errorf("titles = %d, want 0 (never fabricate results)", len(titles))
	}
}

// TestDiscoverPullCMSRequiresSiteAndClass keeps the flag contract explicit.
func TestDiscoverPullCMSRequiresSiteAndClass(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := runRoot(t, "discover", "pull", "--source", "cms",
		"--class", "3", "--config", dir); err == nil {
		t.Error("cms pull without --site succeeded")
	}
	if _, _, err := runRoot(t, "discover", "pull", "--source", "cms",
		"--site", "demoalpha", "--config", dir); err == nil {
		t.Error("cms pull without --class succeeded")
	}
}

// TestDiscoverPullTemporaryIDMatchesSharedRule through
// the CLI: the row's ID equals the shared deterministic rule.
func TestDiscoverPullTemporaryIDMatchesSharedRule(t *testing.T) {
	dir := t.TempDir()
	server, _ := discoverCLIDoubanStub(t,
		`{"title":"醉梦","id":"37042229","episodes_info":"18集全","rate":""}`)

	if _, stderr, err := runRoot(t, "discover", "pull", "--source", "douban",
		"--douban-base", server.URL, "--limit", "1", "--config", dir, "--json"); err != nil {
		t.Fatalf("pull: %v\nstderr=%s", err, stderr)
	}
	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) != 1 {
		t.Fatalf("titles = %d, want 1", len(titles))
	}
	want := discover.TemporaryTitleID("醉梦", 0)
	if titles[0].TMDBID != want {
		t.Errorf("TMDBID = %d, want the shared temporary ID %d", titles[0].TMDBID, want)
	}
}

// seedDiscoverCLITitle inserts one registry row for list tests.
func seedDiscoverCLITitle(t *testing.T, dir string, tmdbID int64, name string, year int, state registry.State) {
	t.Helper()
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer registryStore.Close()

	from := "manual"
	now := time.Now().Unix()
	row := &registry.Title{
		TMDBID:         tmdbID,
		MediaType:      discover.MediaTV,
		NameZH:         &name,
		Year:           &year,
		State:          state,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}
	if err := registryStore.CreateTitle(context.Background(), row); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

// TestDiscoverListFiltersByState: --state filters, the
// default is Discovered, and all lists every state.
func TestDiscoverListFiltersByState(t *testing.T) {
	dir := t.TempDir()
	seedDiscoverCLITitle(t, dir, 1001, "已发现一", 2023, registry.StateDiscovered)
	seedDiscoverCLITitle(t, dir, 1002, "已发现二", 2024, registry.StateDiscovered)
	seedDiscoverCLITitle(t, dir, 2001, "已匹配", 2022, registry.StateMatched)

	// JSON with an explicit state.
	stdout, stderr, err := runRoot(t, "discover", "list",
		"--state", "Matched", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("list: %v\nstderr=%s", err, stderr)
	}
	var matched discoverListResult
	if err := json.Unmarshal([]byte(stdout), &matched); err != nil {
		t.Fatalf("decode JSON %q: %v", stdout, err)
	}
	if matched.State != "Matched" || matched.Count != 1 || len(matched.Items) != 1 {
		t.Fatalf("result = %+v, want exactly the Matched row", matched)
	}
	if matched.Items[0].TMDBID != 2001 || matched.Items[0].State != string(registry.StateMatched) {
		t.Errorf("item = %+v", matched.Items[0])
	}

	// Default state is Discovered.
	stdout, _, err = runRoot(t, "discover", "list", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("default list: %v", err)
	}
	var discovered discoverListResult
	if err := json.Unmarshal([]byte(stdout), &discovered); err != nil {
		t.Fatalf("decode JSON %q: %v", stdout, err)
	}
	if discovered.State != "Discovered" || discovered.Count != 2 {
		t.Errorf("default result = %+v, want 2 Discovered rows", discovered)
	}

	// --state all sees every row.
	stdout, _, err = runRoot(t, "discover", "list", "--state", "all", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("all list: %v", err)
	}
	var all discoverListResult
	if err := json.Unmarshal([]byte(stdout), &all); err != nil {
		t.Fatalf("decode JSON %q: %v", stdout, err)
	}
	if all.Count != 3 {
		t.Errorf("all count = %d, want 3", all.Count)
	}

	// Human output is readable and mentions the state filter.
	stdout, _, err = runRoot(t, "discover", "list", "--state", "Matched", "--config", dir)
	if err != nil {
		t.Fatalf("human list: %v", err)
	}
	for _, want := range []string{"[Matched]", "已匹配", "state=Matched count=1"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output = %q, want it to contain %q", stdout, want)
		}
	}

	// An unknown state is a flag error, not an empty list.
	if _, _, err := runRoot(t, "discover", "list", "--state", "Nope", "--config", dir); err == nil {
		t.Error("--state Nope was accepted")
	}
}

// TestDiscoverPullAllIncludesCMSOnlyWhenConfigured documents the all-mode rule.
func TestDiscoverPullAllIncludesOptionalSourcesOnlyWhenConfigured(t *testing.T) {
	t.Setenv("MIKAN_BASE", "")
	opts := &discoverPullOptions{source: "all"}
	sources, err := parseDiscoverSources(opts)
	if err != nil {
		t.Fatalf("parseDiscoverSources: %v", err)
	}
	if containsDiscoverSource(sources, "cms") {
		t.Errorf("all without --site/--class includes cms: %v", sources)
	}
	if containsDiscoverSource(sources, "mikan") {
		t.Fatalf("unconfigured RSS in all: %v", sources)
	}
	t.Setenv("MIKAN_BASE", "https://feed.example")
	opts.site = "demoalpha"
	opts.class = "3"
	sources, err = parseDiscoverSources(opts)
	if err != nil {
		t.Fatalf("parseDiscoverSources: %v", err)
	}
	if !containsDiscoverSource(sources, "mikan") {
		t.Errorf("configured RSS missing: %v", sources)
	}
	if !containsDiscoverSource(sources, "cms") {
		t.Errorf("all with --site/--class omits cms: %v", sources)
	}
}
