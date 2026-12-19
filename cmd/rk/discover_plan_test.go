package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// writeDiscoverConfigDir writes the minimum data directory newAutoStack needs
// plus the sources.yaml the test wants.
func writeDiscoverConfigDir(t *testing.T, sourcesYAML string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"rules.yaml": `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`,
		"sources.yaml": sourcesYAML,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// tmdbDiscoverStub serves one /discover/tv page and records the query strings.
type tmdbDiscoverStub struct {
	*httptest.Server
	mu      sync.Mutex
	queries []url.Values
}

func newTMDBDiscoverStub(t *testing.T) *tmdbDiscoverStub {
	t.Helper()
	stub := &tmdbDiscoverStub{}
	stub.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.queries = append(stub.queries, r.URL.Query())
		stub.mu.Unlock()
		if r.URL.Path != "/discover/tv" {
			t.Errorf("tmdb path = %q, want /discover/tv (the region branch)", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[
			{"id":1001,"name":"测试韩剧一","original_name":"Test KR One",
			 "first_air_date":"2024-01-01","origin_country":["KR"],
			 "popularity":50.0,"vote_average":8.0},
			{"id":1002,"name":"测试韩剧二","original_name":"Test KR Two",
			 "first_air_date":"2023-05-01","origin_country":["KR"],
			 "popularity":40.0,"vote_average":7.5}
		]}`)
	}))
	t.Cleanup(stub.Close)
	return stub
}

func (s *tmdbDiscoverStub) recordedQueries() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]url.Values, len(s.queries))
	for i, query := range s.queries {
		out[i] = url.Values{}
		for key, values := range query {
			out[i][key] = append([]string(nil), values...)
		}
	}
	return out
}

// cmsDiscoverTestStub serves two Korean-drama items for class=韩剧.
func cmsDiscoverTestStub(t *testing.T) *discoverCMSStub {
	t.Helper()
	return newDiscoverCMSStub(t, func(query map[string]string) (int, string) {
		if query["class"] != "韩剧" {
			return http.StatusOK, `{"code":1,"list":[]}`
		}
		return http.StatusOK, `{"code":1,"list":[
			{"vod_id":7747,"vod_name":"黑暗荣耀","vod_year":"2022","vod_area":"韩国",
			 "vod_class":"韩剧","vod_remarks":"更新至16集"},
			{"vod_id":7748,"vod_name":"我的解放日志","vod_year":"2022","vod_area":"韩国",
			 "vod_class":"韩剧","vod_remarks":"16集全"}
		]}`
	})
}

// TestConfiguredDiscoverReachesRegionAndCMS at the unit
// level: a discover: row's region reaches TMDB's endpoint (with_origin_country),
// a cms row's site/class reach the CMS adapter, and each candidate's
// discovered_from names the row that pulled it.
func TestConfiguredDiscoverReachesRegionAndCMS(t *testing.T) {
	tmdb := newTMDBDiscoverStub(t)
	cms := cmsDiscoverTestStub(t)
	t.Setenv("TMDB_API_KEY", "auto-discover-test-key")

	sourcesYAML := fmt.Sprintf(`discover:
  - source: tmdb
    region: KR
    limit: 2
  - source: cms
    site: stub
    class: 韩剧
    limit: 2
cms:
  - key: stub
    name: 测试站
    api: %s/api.php/provide/vod/
    alive: true
`, cms.URL)
	dir := writeDiscoverConfigDir(t, sourcesYAML)

	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		sourcesPath: filepath.Join(dir, "sources.yaml"),
		tmdbBase:    tmdb.URL,
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	defer stack.Close()

	wantSummary := "tmdb region=KR limit=2 → cms:stub class=韩剧 limit=2"
	if got := stack.discover.Summary(); got != wantSummary {
		t.Errorf("Summary = %q, want %q", got, wantSummary)
	}

	discovery, err := stack.discover.DiscoverFunc(false)(context.Background())
	if err != nil {
		t.Fatalf("DiscoverFunc: %v", err)
	}
	if discovery.New != 4 {
		t.Errorf("new = %d, want 4 (2 tmdb + 2 cms)", discovery.New)
	}
	if len(discovery.Added) != 4 {
		t.Fatalf("added = %+v, want 4 titles", discovery.Added)
	}

	queries := tmdb.recordedQueries()
	if len(queries) == 0 {
		t.Fatal("the tmdb discover stub was never called")
	}
	if got := queries[0].Get("with_origin_country"); got != "KR" {
		t.Errorf("with_origin_country = %q, want KR (region from sources.yaml)", got)
	}
	if got := queries[0].Get("sort_by"); got != "popularity.desc" {
		t.Errorf("sort_by = %q, want popularity.desc", got)
	}
	if got := queries[0].Get("api_key"); got != "auto-discover-test-key" {
		t.Errorf("api_key = %q, want the test environment key", got)
	}
	cmsQueries := cms.recordedQueries()
	if len(cmsQueries) != 1 || !strings.Contains(cmsQueries[0], "class=%E9%9F%A9%E5%89%A7") {
		t.Errorf("cms queries = %v, want one class=韩剧 request", cmsQueries)
	}

	type storedRow struct{ origin, from string }
	rows := make(map[string]storedRow, 4)
	for _, state := range discoverRegistryStates {
		titles, listErr := stack.store.ListTitlesByState(context.Background(), state, 0)
		if listErr != nil {
			t.Fatalf("ListTitlesByState(%s): %v", state, listErr)
		}
		for _, title := range titles {
			if title.NameZH == nil || title.DiscoveredFrom == nil {
				t.Fatalf("row %d has an empty name/discovered_from", title.TMDBID)
			}
			row := storedRow{from: *title.DiscoveredFrom}
			if title.Origin != nil {
				row.origin = *title.Origin
			}
			rows[*title.NameZH] = row
		}
	}
	if len(rows) != 4 {
		t.Fatalf("stored rows = %d, want 4 (%v)", len(rows), rows)
	}
	for _, name := range []string{"测试韩剧一", "测试韩剧二"} {
		row, ok := rows[name]
		if !ok {
			t.Errorf("tmdb candidate %q was not stored", name)
			continue
		}
		if row.from != "tmdb:discover:KR" {
			t.Errorf("%s discovered_from = %q, want tmdb:discover:KR", name, row.from)
		}
		if row.origin != "KR" {
			t.Errorf("%s origin = %q, want KR", name, row.origin)
		}
	}
	for _, name := range []string{"黑暗荣耀", "我的解放日志"} {
		row, ok := rows[name]
		if !ok {
			t.Errorf("cms candidate %q was not stored", name)
			continue
		}
		if row.from != "cms:stub" {
			t.Errorf("%s discovered_from = %q, want cms:stub", name, row.from)
		}
	}
}

// TestConfiguredDiscoverKeepsFailureIsolation at the CLI
// level: one row points at a dead server, the other works. The healthy rows are
// stored, the failure is reported, and the round itself does not error.
func TestConfiguredDiscoverKeepsFailureIsolation(t *testing.T) {
	brokenTMDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream exploded", http.StatusInternalServerError)
	}))
	t.Cleanup(brokenTMDB.Close)
	cms := cmsDiscoverTestStub(t)
	t.Setenv("TMDB_API_KEY", "auto-discover-test-key")

	sourcesYAML := fmt.Sprintf(`discover:
  - source: tmdb
    region: KR
    limit: 2
  - source: cms
    site: stub
    class: 韩剧
    limit: 2
cms:
  - key: stub
    name: 测试站
    api: %s/api.php/provide/vod/
    alive: true
`, cms.URL)
	dir := writeDiscoverConfigDir(t, sourcesYAML)

	var warnings []string
	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		sourcesPath: filepath.Join(dir, "sources.yaml"),
		tmdbBase:    brokenTMDB.URL,
		warnf: func(format string, args ...any) {
			warnings = append(warnings, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	defer stack.Close()

	discovery, err := stack.discover.DiscoverFunc(false)(context.Background())
	if err != nil {
		t.Fatalf("DiscoverFunc returned an error even though the cms row worked: %v", err)
	}
	if discovery.New != 2 {
		t.Errorf("new = %d, want 2 (only the healthy cms row)", discovery.New)
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "discover source tmdb failed") || !strings.Contains(joined, "500") {
		t.Errorf("warnings = %q, want a loud tmdb HTTP 500 failure", joined)
	}

	titles, listErr := stack.store.ListTitlesByState(context.Background(), registry.StateDiscovered, 0)
	if listErr != nil {
		t.Fatalf("ListTitlesByState: %v", listErr)
	}
	if len(titles) != 2 {
		t.Fatalf("stored titles = %d, want 2", len(titles))
	}
	for _, title := range titles {
		if title.DiscoveredFrom == nil || *title.DiscoveredFrom != "cms:stub" {
			t.Errorf("title %d discovered_from = %v, want cms:stub", title.TMDBID, title.DiscoveredFrom)
		}
	}
}

// TestDiscoverWithoutSectionKeepsBuiltinAllOrder: with no
// discover: section the builder runs the built-in `all` order (douban → tmdb →
// bangumi → mikan) with the shared limit-only Options and the original labels.
func TestDiscoverWithoutSectionKeepsBuiltinAllOrder(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	douban, _ := discoverCLIDoubanStub(t, `{"title":"醉梦","id":"37042229","episodes_info":"18集全","rate":""}`)
	tmdb := discoverCLITMDBStub(t)
	bangumi := discoverCLIBangumiStub(t)
	mikan := discoverCLIMikanStub(t)
	t.Setenv("TMDB_API_KEY", "cli-test-key")

	builder := DiscoverBuilder{
		opts: &discoverPullOptions{
			source:      discoverSourceAll,
			mediaType:   "tv",
			limit:       autoDiscoverLimit,
			doubanBase:  douban.URL,
			tmdbBase:    tmdb.URL,
			bangumiBase: bangumi.URL,
			mikanBase:   mikan.URL,
		},
		store: st,
		warnf: func(format string, args ...any) { t.Logf(format, args...) },
	}
	if builder.plan != nil {
		t.Fatal("a builder without a discover: section must not have a plan")
	}
	wantSummary := "douban limit=20 → tmdb limit=20 → bangumi limit=20 → mikan limit=20(built-in all order)"
	if got := builder.Summary(); got != wantSummary {
		t.Errorf("Summary = %q, want %q", got, wantSummary)
	}
	sources, err := builder.sources()
	if err != nil {
		t.Fatalf("sources: %v", err)
	}
	if len(sources) != 4 {
		t.Fatalf("sources = %d, want 4", len(sources))
	}
	for i, want := range []string{"douban", "tmdb", "bangumi", "mikan"} {
		if got := sources[i].Name(); got != want {
			t.Errorf("sources[%d] = %q, want %q (built-in order)", i, got, want)
		}
	}

	discovery, err := builder.DiscoverFunc(false)(context.Background())
	if err != nil {
		t.Fatalf("DiscoverFunc: %v", err)
	}
	if discovery.New != 4 {
		t.Errorf("new = %d, want 4 (one per built-in source)", discovery.New)
	}

	// The labels are the built-in contract: trending (no region), not
	// discover:<region>; the other three unchanged.
	titles, listErr := st.ListTitlesByState(context.Background(), registry.StateDiscovered, 0)
	if listErr != nil {
		t.Fatalf("ListTitlesByState: %v", listErr)
	}
	labels := make(map[string]bool, len(titles))
	for _, title := range titles {
		if title.DiscoveredFrom != nil {
			labels[*title.DiscoveredFrom] = true
		}
	}
	for _, want := range []string{"douban:热门", "tmdb:trending", "bangumi:rank", "mikan:classic"} {
		if !labels[want] {
			t.Errorf("discovered_from %q missing (got %v)", want, labels)
		}
	}
}

// TestAutoDryRunPrintsDiscoverPlan: `rk auto --dry-run
// --discover` names the rows it would run. The cms row points at a local stub so
// the test stays offline; --json must stay clean on stdout.
func TestAutoDryRunPrintsDiscoverPlan(t *testing.T) {
	cms := cmsDiscoverTestStub(t)
	dir := writeDiscoverConfigDir(t, fmt.Sprintf(`discover:
  - source: cms
    site: stub
    class: 韩剧
    limit: 2
cms:
  - key: stub
    name: 测试站
    api: %s/api.php/provide/vod/
    alive: true
`, cms.URL))

	stdout, stderr, err := runRoot(t, "auto", "--dry-run", "--discover", "--serve-url", testServeURL,
		"--config", dir, "--json")
	if err != nil {
		t.Fatalf("auto --dry-run --discover: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(stderr, "discovery preview") || !strings.Contains(stderr, "cms:stub class=韩剧 limit=2") {
		t.Errorf("stderr = %q, want the discovery plan line", stderr)
	}
	if strings.Contains(stdout, "发现源") {
		t.Errorf("stdout = %q, want only the JSON report", stdout)
	}
	if !strings.Contains(stdout, `"dry_run": true`) {
		t.Errorf("stdout = %q, want the JSON report", stdout)
	}
}

// TestServeStartupLogsDiscoverPlan: the serve startup log
// carries the real discovery list, so an operator can see their KR row took
// effect without waiting for a round.
func TestServeStartupLogsDiscoverPlan(t *testing.T) {
	dir := writeDiscoverConfigDir(t, `discover:
  - source: tmdb
    region: KR
    limit: 2
cms:
  - key: stub
    name: 测试站
    api: https://example.test/api.php/provide/vod/
    alive: true
`)

	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the server shuts down as soon as it is up

	opts := &serveOptions{addr: "127.0.0.1:0", autoInterval: 15 * time.Minute}
	if err := runServe(ctx, &globalOptions{config: dir}, opts); err != nil {
		t.Fatalf("runServe: %v", err)
	}
	logs := buf.String()
	if !strings.Contains(logs, "discovery sources") {
		t.Fatalf("startup log has no discovery list:\n%s", logs)
	}
	if !strings.Contains(logs, "tmdb region=KR limit=2") {
		t.Errorf("startup log does not show the region row:\n%s", logs)
	}
}

// TestBuildDiscoverPlanSkipsDisabledCMS keeps alive: false meaningful without
// making the whole plan unusable: the row is skipped and the rest still runs.
func TestBuildDiscoverPlanSkipsDisabledCMS(t *testing.T) {
	sites := []config.CMSSource{{Key: "stub", Name: "测试站", API: "https://example.test/api.php/provide/vod/", Alive: false}}
	var warnings []string
	plan, err := buildDiscoverPlan(
		[]config.DiscoverSource{
			{Source: "tmdb", Region: "KR", Limit: 3},
			{Source: "cms", Site: "stub", Class: "韩剧"},
		},
		sites,
		&discoverPullOptions{mediaType: "tv"},
		func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) },
	)
	if err != nil {
		t.Fatalf("buildDiscoverPlan: %v", err)
	}
	if got := plan.summary(); got != "tmdb region=KR limit=3" {
		t.Errorf("summary = %q, want only the tmdb row", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "alive: false") {
		t.Errorf("warnings = %v, want one alive: false skip", warnings)
	}
}

// TestBuildDiscoverPlanWithOnlyDisabledCMSIsNotFatal: a legal
// document whose only discover row points at an alive: false site must not take
// the process down. alive: false is the operator switch; "one CMS site,
// switched off" is a valid deployment. The plan stays empty and no error is
// returned; the failure belongs to the round that really discovers.
func TestBuildDiscoverPlanWithOnlyDisabledCMSIsNotFatal(t *testing.T) {
	sites := []config.CMSSource{{Key: "stub", Alive: false}}
	var warnings []string
	plan, err := buildDiscoverPlan(
		[]config.DiscoverSource{{Source: "cms", Site: "stub", Class: "韩剧"}},
		sites, nil,
		func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) })
	if err != nil {
		t.Fatalf("buildDiscoverPlan: %v (a served process must survive alive: false)", err)
	}
	if plan == nil {
		t.Fatal("plan = nil, want a non-nil empty plan (nil would mean the built-in all order)")
	}
	if len(plan.entries) != 0 {
		t.Errorf("plan entries = %d, want 0", len(plan.entries))
	}
	if got := plan.summary(); got != "none" {
		t.Errorf("summary = %q, want none", got)
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "alive: false") {
		t.Errorf("warnings = %v, want the per-row skip", warnings)
	}
	if !strings.Contains(joined, "skipped all") {
		t.Errorf("warnings = %v, want the all-skipped note", warnings)
	}
}

// deadDiscoverConfig is the dead-site reproduction document:
// one CMS site switched off and a discover: row pointing at it.
func deadDiscoverConfig(t *testing.T) string {
	t.Helper()
	return writeDiscoverConfigDir(t, `cms:
  - key: dead
    name: 死站
    api: http://127.0.0.1:1/api.php/provide/vod/
    alive: false
fntv:
  media_root: `+t.TempDir()+`
discover:
  - source: cms
    site: dead
    class: 韩剧
`)
}

// TestEmptyDiscoverPlanFailsOnlyTheDiscoveryStep at
// the stack level: newAutoStack succeeds, a round that does not discover is
// clean, and a round that does discover records the error in RunReport.Errors
// instead of failing the process.
func TestEmptyDiscoverPlanFailsOnlyTheDiscoveryStep(t *testing.T) {
	dir := deadDiscoverConfig(t)

	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		sourcesPath: filepath.Join(dir, "sources.yaml"),
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v (a dead CMS row must not kill the stack)", err)
	}
	defer stack.Close()

	if !stack.discoverConfigured() {
		t.Error("discoverConfigured() = false, want true (the section exists)")
	}
	if got := stack.discover.Summary(); got != "none" {
		t.Errorf("Summary = %q, want none", got)
	}

	quiet, err := stack.Run(context.Background(), pipeline.Options{MatchLimit: 20, AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("round without discovery: %v", err)
	}
	if len(quiet.Errors) != 0 {
		t.Errorf("round without discovery reported errors: %v (discovery was not requested)", quiet.Errors)
	}

	loud, err := stack.Run(context.Background(), pipeline.Options{Discover: true, MatchLimit: 20, AdvanceLimit: 50})
	if err != nil {
		t.Fatalf("round with discovery returned a fatal error: %v", err)
	}
	if loud.Discovered != 0 {
		t.Errorf("discovered = %d, want 0", loud.Discovered)
	}
	joined := strings.Join(loud.ErrorMessages, "\n")
	if !strings.Contains(joined, "No discovery sources available") {
		t.Errorf("errors = %v, want the no-runnable-source failure", loud.ErrorMessages)
	}
}

// TestAutoDiscoverWithEmptyPlanStillRunsOtherSteps end to end:
// `rk auto --discover` on the dead-site document exits 0, reports the
// discovery failure, and still matches a title in the same round.
func TestAutoDiscoverWithEmptyPlanStillRunsOtherSteps(t *testing.T) {
	dir := deadDiscoverConfig(t)
	corrections := `corrections:
  - pattern: "^死站测试剧$"
    tmdb_id: 78001
    media_type: tv
`
	if err := os.WriteFile(filepath.Join(dir, "corrections.yaml"), []byte(corrections), 0o644); err != nil {
		t.Fatalf("write corrections: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	now := time.Now().Unix()
	name := "死站测试剧"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: -78001, MediaType: "tv", NameZH: &name,
		State: registry.StateDiscovered, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	stdout, stderr, err := runRoot(t, "auto", "--discover", "--json", "--serve-url", testServeURL, "--config", dir)
	if err != nil {
		t.Fatalf("rk auto --discover = %v, want exit 0 (a failed discovery is data, not a crash)\nstderr=%s", err, stderr)
	}
	report := decodeAutoReport(t, stdout)
	if got, _ := report["matched"].(float64); got != 1 {
		t.Errorf("matched = %v, want 1 (the rest of the round must keep running)", report["matched"])
	}
	messages, _ := report["errors"].([]any)
	joined := fmt.Sprint(messages...)
	if !strings.Contains(joined, "No discovery sources available") {
		t.Errorf("errors = %v, want the no-runnable-source failure in RunReport.Errors", messages)
	}
	if runs := automationRuns(t, dir); runs != 1 {
		t.Errorf("automation.run events = %d, want 1 (the round really closed)", runs)
	}
}

// TestServeSurvivesAllSkippedDiscoverPlan for `rk serve`:
// the dead-site document keeps the HTTP server (the TV's only playback entry) alive.
// /health is covered by the manual reproduction; here the contract is that
// runServe returns nil instead of exiting 1 during wiring.
func TestServeSurvivesAllSkippedDiscoverPlan(t *testing.T) {
	dir := deadDiscoverConfig(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the server shuts down as soon as it is up

	opts := &serveOptions{addr: "127.0.0.1:0", autoInterval: 15 * time.Minute}
	if err := runServe(ctx, &globalOptions{config: dir}, opts); err != nil {
		t.Fatalf("runServe: %v (a dead CMS row must not stop /hls and /seg.ts)", err)
	}
}

// TestServeDiscoverSwitchFollowsTheSection: a discover: section turns the
// timer's discovery on without --auto-discover, no section keeps the original
// behaviour byte for byte, and the log says which switch was used.
func TestServeDiscoverSwitchFollowsTheSection(t *testing.T) {
	sectionConfig := `discover:
  - source: tmdb
    region: KR
    limit: 2
`
	noSectionConfig := `cms:
  - key: stub
    name: 测试站
    api: https://example.test/api.php/provide/vod/
    alive: true
`
	cases := []struct {
		name        string
		config      string
		autoDisover bool
		wantOn      bool
		wantReason  string
	}{
		{name: "section enables discovery", config: sectionConfig, wantOn: true, wantReason: "discovery enabled by sources.yaml"},
		{name: "no section and no flag keeps it off", config: noSectionConfig, wantOn: false, wantReason: "discovery disabled"},
		{name: "flag alone still works", config: noSectionConfig, autoDisover: true, wantOn: true, wantReason: "--auto-discover"},
		{name: "flag is named as the reason", config: sectionConfig, autoDisover: true, wantOn: true, wantReason: "--auto-discover"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeDiscoverConfigDir(t, tc.config)

			var buf bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(previous) })

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			opts := &serveOptions{addr: "127.0.0.1:0", autoInterval: 15 * time.Minute, autoDiscover: tc.autoDisover}
			if err := runServe(ctx, &globalOptions{config: dir}, opts); err != nil {
				t.Fatalf("runServe: %v", err)
			}
			logs := buf.String()
			wantTimer := fmt.Sprintf("(discover=%t)", tc.wantOn)
			if !strings.Contains(logs, wantTimer) {
				t.Errorf("startup log missing %q:\n%s", wantTimer, logs)
			}
			if !strings.Contains(logs, tc.wantReason) {
				t.Errorf("startup log does not explain the switch (%q):\n%s", tc.wantReason, logs)
			}
		})
	}
}

// TestBrokenDiscoverSectionDoesNotFallBackToBuiltinAll is the unified rule.
// An unknown discover.source is a sources.yaml validation error; the old
// behaviour was that `newAutoStack` warned and silently rebuilt the
// `all` order (douban → tmdb → …), i.e. one discover: problem fell back softly
// while an all-skipped section failed hard. Both now follow one rule: the
// stack still builds, and the discovery step of a round that really discovers
// fails with the configuration error instead of running something else.
func TestBrokenDiscoverSectionDoesNotFallBackToBuiltinAll(t *testing.T) {
	dir := writeDiscoverConfigDir(t, `discover:
  - source: anilist
cms:
  - key: stub
    name: 测试站
    api: https://example.test/api.php/provide/vod/
    alive: true
`)

	var warnings []string
	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		sourcesPath: filepath.Join(dir, "sources.yaml"),
		warnf: func(format string, args ...any) {
			warnings = append(warnings, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v (a bad discover row must not kill the stack)", err)
	}
	defer stack.Close()

	if !stack.discoverConfigured() {
		t.Error("discoverConfigured() = false, want true (the section exists)")
	}
	if got := stack.discover.Summary(); !strings.HasPrefix(got, "invalid: ") {
		t.Errorf("Summary = %q, want an invalid: line instead of a fallback plan", got)
	}
	if sources, err := stack.discover.sources(); err == nil || len(sources) != 0 {
		t.Fatalf("sources() = %v, %v; want an error and no built-in fallback", sources, err)
	}

	report, runErr := stack.Run(context.Background(), pipeline.Options{Discover: true, MatchLimit: 20, AdvanceLimit: 50})
	if runErr != nil {
		t.Fatalf("round with discovery returned a fatal error: %v", runErr)
	}
	joined := strings.Join(report.ErrorMessages, "\n")
	if !strings.Contains(joined, "unknown source") {
		t.Errorf("errors = %v, want the unknown-source configuration error", report.ErrorMessages)
	}
	if report.Discovered != 0 {
		t.Errorf("discovered = %d, want 0 (the built-in all order must not run)", report.Discovered)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "cannot load") {
		t.Errorf("warnings = %v, want a loud load failure at startup", warnings)
	}
}
