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
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// discoverCLIDoubanStub serves a fixed douban list and counts requests.
func discoverCLIDoubanStub(t *testing.T, subjects string) (*httptest.Server, *int32) {
	t.Helper()
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		if r.URL.Path != "/j/search_subjects" {
			t.Errorf("douban path = %q", r.URL.Path)
		}
		fmt.Fprintf(w, `{"subjects":[%s]}`, subjects)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

// discoverCLITMDBStub serves one trending page.
func discoverCLITMDBStub(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/trending/") && !strings.HasPrefix(r.URL.Path, "/discover/") {
			t.Errorf("tmdb path = %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[
			{"id":94796,"name":"爱的迫降","original_name":"사랑의 불시착",
			 "first_air_date":"2019-12-14","origin_country":["KR"],
			 "popularity":120.5,"vote_average":8.2}
		]}`)
	}))
	t.Cleanup(server.Close)
	return server
}

// decodeDiscoverPull reads the --json body of one pull.
func decodeDiscoverPull(t *testing.T, stdout string) discoverPullResult {
	t.Helper()
	var result discoverPullResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode JSON %q: %v", stdout, err)
	}
	return result
}

// discoverCLIStoredTitles loads every title of a test registry.
func discoverCLIStoredTitles(t *testing.T, dir string) []registry.Title {
	t.Helper()
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer registryStore.Close()

	var titles []registry.Title
	for _, state := range discoverRegistryStates {
		found, err := registryStore.ListTitlesByState(context.Background(), state, 0)
		if err != nil {
			t.Fatalf("ListTitlesByState(%s): %v", state, err)
		}
		titles = append(titles, found...)
	}
	return titles
}

// TestTemporaryTitleIDIsDeterministic.
func TestTemporaryTitleIDIsDeterministic(t *testing.T) {
	first := temporaryTitleID("爱的迫降", 2019)
	second := temporaryTitleID("爱的迫降", 2019)
	if first != second {
		t.Fatalf("temporaryTitleID is not deterministic: %d != %d", first, second)
	}
	if first >= 0 {
		t.Fatalf("temporaryTitleID = %d, want a negative ID", first)
	}
	// Normalization is part of the key, so cosmetic differences agree.
	if other := temporaryTitleID("  爱的迫降 ", 2019); other != first {
		t.Errorf("normalized title got %d, want %d", other, first)
	}
	if other := temporaryTitleID("爱的迫降", 2020); other == first {
		t.Errorf("different year got the same ID %d", other)
	}
	if other := temporaryTitleID("另一部剧", 2019); other == first {
		t.Errorf("different title got the same ID %d", other)
	}
	if temporaryTitleID("", 0) >= 0 {
		t.Error("empty title must still produce a negative ID")
	}
}

// TestDiscoverPullDedupesAcrossRuns: pulling the same
// candidate twice must leave exactly one title row, and the second run must
// report it as skipped.
func TestDiscoverPullDedupesAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	server, requests := discoverCLIDoubanStub(t, strings.Join([]string{
		`{"title":"醉梦","id":"37042229","episodes_info":"18集全","rate":""}`,
		`{"title":"新手上路","id":"37485048","episodes_info":"","rate":"6.8"}`,
	}, ","))

	args := []string{
		"discover", "pull", "--source", "douban",
		"--douban-base", server.URL, "--limit", "2",
		"--config", dir, "--json",
	}
	firstOut, firstErr, err := runRoot(t, args...)
	if err != nil {
		t.Fatalf("first pull: %v\nstdout=%s\nstderr=%s", err, firstOut, firstErr)
	}
	first := decodeDiscoverPull(t, firstOut)
	if first.Pulled != 2 || first.New != 2 || first.Skipped != 0 {
		t.Errorf("first pull = pulled %d new %d skipped %d, want 2/2/0", first.Pulled, first.New, first.Skipped)
	}
	for _, item := range first.Items {
		if item.Status != discoverStatusNew {
			t.Errorf("item %+v, want status new", item)
		}
		if item.TMDBID >= 0 {
			t.Errorf("item %+v, want a negative temporary ID", item)
		}
	}

	// The rows really landed with the Discovered contract.
	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) != 2 {
		t.Fatalf("titles = %d, want 2", len(titles))
	}
	for _, title := range titles {
		if title.State != registry.StateDiscovered {
			t.Errorf("title %d state = %s, want Discovered", title.TMDBID, title.State)
		}
		if title.DiscoveredFrom == nil || *title.DiscoveredFrom != "douban:热门" {
			t.Errorf("title %d discovered_from = %v, want douban:热门", title.TMDBID, title.DiscoveredFrom)
		}
		if title.Year != nil {
			t.Errorf("title %d year = %d, want NULL (douban gives no year)", title.TMDBID, *title.Year)
		}
	}

	// ExternalID → alias must point at the temporary row.
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer registryStore.Close()
	aliasID, found, err := registryStore.GetAlias(context.Background(), "discover:douban:37042229")
	if err != nil || !found {
		t.Fatalf("GetAlias = %d found=%v err=%v", aliasID, found, err)
	}
	if aliasID >= 0 {
		t.Errorf("alias tmdb_id = %d, want a temporary negative ID", aliasID)
	}

	secondOut, secondErr, err := runRoot(t, args...)
	if err != nil {
		t.Fatalf("second pull: %v\nstdout=%s\nstderr=%s", err, secondOut, secondErr)
	}
	second := decodeDiscoverPull(t, secondOut)
	if second.Pulled != 2 || second.New != 0 || second.Skipped != 2 {
		t.Errorf("second pull = pulled %d new %d skipped %d, want 2/0/2", second.Pulled, second.New, second.Skipped)
	}
	if got := len(discoverCLIStoredTitles(t, dir)); got != 2 {
		t.Errorf("titles after second pull = %d, want 2", got)
	}
	if got := atomic.LoadInt32(requests); got != 2 {
		t.Errorf("douban requests = %d, want 2 (one per run)", got)
	}
}

// TestDiscoverPullAllIsolatesSourceFailure: a douban 403
// must not stop the other sources from being pulled and written.
//
// `all` also covers Bangumi / Mikan, so they get httptest servers here too —
// unit tests must never hit the real network.
func TestDiscoverPullAllIsolatesSourceFailure(t *testing.T) {
	dir := t.TempDir()
	// douban always 403 ("blocked"); the CLI must warn and continue.
	douban := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "blocked")
	}))
	defer douban.Close()
	tmdb := discoverCLITMDBStub(t)
	bangumi := discoverCLIBangumiStub(t)
	mikan := discoverCLIMikanStub(t)
	t.Setenv("TMDB_API_KEY", "cli-test-key")

	stdout, stderr, err := runRoot(t,
		"discover", "pull", "--source", "all",
		"--douban-base", douban.URL, "--tmdb-base", tmdb.URL,
		"--bangumi-base", bangumi.URL, "--mikan-base", mikan.URL,
		"--limit", "1", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("all-mode pull returned an error even though tmdb worked: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverPull(t, stdout)
	if result.Pulled != 3 || result.New != 3 {
		t.Errorf("result = pulled %d new %d, want 3/3 (tmdb + bangumi + mikan)", result.Pulled, result.New)
	}
	if len(result.Errors) != 1 || result.Errors[0].Source != discoverSourceDouban {
		t.Fatalf("errors = %+v, want one douban failure", result.Errors)
	}
	if !strings.Contains(result.Errors[0].Error, "403") {
		t.Errorf("douban error = %q, want HTTP 403", result.Errors[0].Error)
	}
	if !strings.Contains(stderr, "warn:") || !strings.Contains(stderr, "403") {
		t.Errorf("stderr = %q, want a douban warning", stderr)
	}
	if strings.Contains(stdout+stderr, "cli-test-key") {
		t.Error("CLI output leaks TMDB_API_KEY")
	}

	titles := discoverCLIStoredTitles(t, dir)
	if len(titles) != 3 {
		t.Fatalf("titles = %d, want 3 (douban contributed nothing)", len(titles))
	}
	var title *registry.Title
	for i := range titles {
		if titles[i].DiscoveredFrom != nil && *titles[i].DiscoveredFrom == "tmdb:trending" {
			title = &titles[i]
		}
	}
	if title == nil {
		t.Fatal("no tmdb row was written")
	}
	if title.NameZH == nil || *title.NameZH != "爱的迫降" {
		t.Errorf("name_zh = %v", title.NameZH)
	}
	if title.Year == nil || *title.Year != 2019 {
		t.Errorf("year = %v, want 2019", title.Year)
	}
	if title.Origin == nil || *title.Origin != "KR" {
		t.Errorf("origin = %v, want KR", title.Origin)
	}
	if title.Popularity == nil || *title.Popularity != 120.5 {
		t.Errorf("popularity = %v, want 120.5", title.Popularity)
	}
}

// TestDiscoverPullSingleSourceFailureIsFatal keeps the strict behaviour for an
// explicitly requested single source.
func TestDiscoverPullSingleSourceFailureIsFatal(t *testing.T) {
	dir := t.TempDir()
	douban := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer douban.Close()

	_, _, err := runRoot(t, "discover", "pull", "--source", "douban",
		"--douban-base", douban.URL, "--config", dir)
	if err == nil {
		t.Fatal("single-source pull succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("error = %v, want HTTP 403", err)
	}
}

// TestDiscoverPullDryRunWritesNothing checks that --dry-run never opens the
// registry.
func TestDiscoverPullDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	server, _ := discoverCLIDoubanStub(t, `{"title":"醉梦","id":"37042229","episodes_info":"18集全","rate":""}`)

	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "douban",
		"--douban-base", server.URL, "--limit", "1",
		"--config", dir, "--dry-run", "--json")
	if err != nil {
		t.Fatalf("dry-run: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverPull(t, stdout)
	if result.Pulled != 1 || result.New != 0 || result.Skipped != 0 {
		t.Errorf("dry-run result = pulled %d new %d skipped %d, want 1/0/0", result.Pulled, result.New, result.Skipped)
	}
	if len(result.Items) != 1 || result.Items[0].Status != discoverStatusDryRun {
		t.Errorf("items = %+v, want one dry-run item", result.Items)
	}
	if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
		t.Errorf("dry-run created registry.db (stat err = %v)", err)
	}
}

// TestDiscoverPullDedupesAgainstMatchedTitle covers the second half of the
// dedupe rule: a title that already moved to Matched with a real TMDB ID is
// still recognised by normalized title+year.
func TestDiscoverPullDedupesAgainstMatchedTitle(t *testing.T) {
	dir := t.TempDir()
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	name := "爱的迫降"
	year := 2019
	from := "manual"
	now := time.Now().Unix()
	err = registryStore.CreateTitle(context.Background(), &registry.Title{
		TMDBID:         94796,
		MediaType:      "tv",
		NameZH:         &name,
		Year:           &year,
		State:          registry.StateMatched,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	})
	if err != nil {
		t.Fatalf("seed Matched title: %v", err)
	}
	registryStore.Close()

	tmdb := discoverCLITMDBStub(t)
	t.Setenv("TMDB_API_KEY", "cli-test-key")
	stdout, stderr, err := runRoot(t, "discover", "pull", "--source", "tmdb",
		"--tmdb-base", tmdb.URL, "--limit", "1", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("pull: %v\nstderr=%s", err, stderr)
	}
	result := decodeDiscoverPull(t, stdout)
	if result.Pulled != 1 || result.New != 0 || result.Skipped != 1 {
		t.Errorf("result = pulled %d new %d skipped %d, want 1/0/1", result.Pulled, result.New, result.Skipped)
	}
	if len(result.Items) != 1 || result.Items[0].Status != discoverStatusExists {
		t.Errorf("items = %+v, want one exists item", result.Items)
	}
	if got := len(discoverCLIStoredTitles(t, dir)); got != 1 {
		t.Errorf("titles = %d, want 1 (no duplicate)", got)
	}
}

// TestDiscoverPullRejectsBadFlags keeps the CLI surface honest.
func TestDiscoverPullRejectsBadFlags(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := runRoot(t, "discover", "pull", "--source", "nope", "--config", dir); err == nil {
		t.Error("--source nope was accepted")
	}
	if _, _, err := runRoot(t, "discover", "pull", "--type", "anime", "--config", dir); err == nil {
		t.Error("--type anime was accepted")
	}
}
