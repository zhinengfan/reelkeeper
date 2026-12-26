package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

// panFixtureBody has four hits but only three unique URLs: the 4K and 1080p
// copies of .../aaa must collapse to one row, and the 4K copy must win.
const panFixtureBody = `{"code":0,"message":"success","data":{"total":4,"merged_by_type":{"quark":[
  {"url":"https://drive.example/s/aaa","password":"","note":"黑暗荣耀 4K 2160p","source":"tg:aaa"},
  {"url":"https://drive.example/s/aaa","password":"p","note":"黑暗荣耀 1080p","source":"plugin:sample"},
  {"url":"https://drive.example/s/bbb","password":"","note":"黑暗荣耀 1080p 中字","source":"plugin:sample"},
  {"url":"https://drive.example/s/ccc","password":"","note":"黑暗荣耀 第1-2季","source":"plugin:sample"}
]}}}`

type panEpisodeEnv struct {
	server  *httptest.Server
	request *panStubRequest
	dir     string
	sources string
}

func newPanEpisodeEnv(t *testing.T, body string) *panEpisodeEnv {
	t.Helper()
	server, got := newPanSearchStub(t, http.StatusOK, body)
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.yaml")
	content := fmt.Sprintf(`pan:
  - key: quark
    provider: quark
    base: %s
    mount_root: /mnt/example-drive
`, server.URL)
	if err := os.WriteFile(sources, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return &panEpisodeEnv{server: server, request: got, dir: dir, sources: sources}
}

func (e *panEpisodeEnv) opts() *episodeFetchOptions {
	return &episodeFetchOptions{
		title:   "黑暗荣耀",
		season:  1,
		source:  "pan",
		sources: e.sources,
		tmdbID:  1234,
	}
}

func countPanSources(t *testing.T, dbPath string) (total, distinct int) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT locator) FROM source WHERE kind = 'pan'`).
		Scan(&total, &distinct); err != nil {
		t.Fatalf("count source rows: %v", err)
	}
	return total, distinct
}

// TestFetchPanLinksRecordsAndDedupes: two runs over the
// same links leave one row per URL, with priority derived from the note. The
// quality column stays NULL so a changed note can never create a second row.
func TestFetchPanLinksRecordsAndDedupes(t *testing.T) {
	env := newPanEpisodeEnv(t, panFixtureBody)
	global := &globalOptions{config: env.dir}
	ctx := context.Background()

	first, err := fetchPanLinks(ctx, global, env.opts())
	if err != nil {
		t.Fatalf("first fetchPanLinks: %v", err)
	}
	if first.Total != 4 {
		t.Errorf("Total = %d, want 4 raw hits", first.Total)
	}
	if first.Recorded != 3 {
		t.Errorf("Recorded = %d, want 3 unique URLs", first.Recorded)
	}
	if first.Transferred != 0 || first.Warning != panTransferWarning {
		t.Errorf("Transferred/Warning = %d/%q, want 0/%q", first.Transferred, first.Warning, panTransferWarning)
	}
	if len(first.Links) != 3 {
		t.Fatalf("Links = %+v, want 3", first.Links)
	}
	if first.Links[0].URL != "https://drive.example/s/aaa" ||
		first.Links[0].Quality != pan.Quality2160p ||
		first.Links[0].Priority != pan.Priority2160p {
		t.Errorf("links[0] = %+v, want the 4K copy first", first.Links[0])
	}
	if first.Links[0].Source != "tg:aaa" {
		t.Errorf("links[0].Source = %q, want the 4K copy's source preserved", first.Links[0].Source)
	}
	if first.Links[1].URL != "https://drive.example/s/bbb" || first.Links[1].Quality != pan.Quality1080p {
		t.Errorf("links[1] = %+v", first.Links[1])
	}
	if first.Links[2].Quality != "" || first.Links[2].Priority != pan.PriorityUnknown {
		t.Errorf("links[2] = %+v, want unknown quality/priority", first.Links[2])
	}
	for _, link := range first.Links {
		if link.SourceID == 0 {
			t.Errorf("link %s was not upserted", link.URL)
		}
	}
	if env.request.KW != "黑暗荣耀" || env.request.Res != "merge" {
		t.Errorf("PanSou request = %+v", env.request)
	}

	second, err := fetchPanLinks(ctx, global, env.opts())
	if err != nil {
		t.Fatalf("second fetchPanLinks: %v", err)
	}
	firstIDs := make(map[string]int64, len(first.Links))
	for _, link := range first.Links {
		firstIDs[link.URL] = link.SourceID
	}
	for _, link := range second.Links {
		if firstIDs[link.URL] != link.SourceID {
			t.Errorf("second run changed source id for %s: %d → %d (dedupe broken)",
				link.URL, firstIDs[link.URL], link.SourceID)
		}
	}

	dbPath := filepath.Join(env.dir, "registry.db")
	total, distinct := countPanSources(t, dbPath)
	if total != 3 || distinct != 3 {
		t.Fatalf("source rows = %d (distinct locator %d), want 3/3 after two runs", total, distinct)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	defer db.Close()

	var quality sql.NullString
	var priority int
	var tmdbID sql.NullInt64
	var season, episode sql.NullInt64
	if err := db.QueryRow(`
SELECT quality, priority, tmdb_id, season, episode
FROM source WHERE id=? AND locator LIKE 'share:%'`, first.Links[0].SourceID).
		Scan(&quality, &priority, &tmdbID, &season, &episode); err != nil {
		t.Fatalf("read recorded row: %v", err)
	}
	if quality.Valid {
		t.Errorf("aaa row quality = %q, want NULL (quality would break URL dedupe)", quality.String)
	}
	if priority != pan.Priority2160p {
		t.Errorf("aaa row priority = %d, want %d", priority, pan.Priority2160p)
	}
	if !tmdbID.Valid || tmdbID.Int64 != 1234 {
		t.Errorf("tmdb_id = %v, want 1234", tmdbID)
	}
	if season.Valid || episode.Valid {
		t.Errorf("season/episode = %v/%v, want NULL for a whole-show link", season, episode)
	}

	var unknownQuality sql.NullString
	if err := db.QueryRow(`SELECT quality FROM source WHERE id=? AND locator LIKE 'share:%'`, first.Links[2].SourceID).
		Scan(&unknownQuality); err != nil {
		t.Fatalf("read unknown-quality row: %v", err)
	}
	if unknownQuality.Valid {
		t.Errorf("ccc quality = %q, want NULL", unknownQuality.String)
	}
}

func TestFetchPanLinksDryRunWritesNothing(t *testing.T) {
	env := newPanEpisodeEnv(t, panFixtureBody)
	opts := env.opts()
	opts.dryRun = true

	result, err := fetchPanLinks(context.Background(), &globalOptions{config: env.dir}, opts)
	if err != nil {
		t.Fatalf("fetchPanLinks: %v", err)
	}
	if result.Recorded != 0 || len(result.Links) != 3 {
		t.Errorf("result = %+v, want 0 recorded and 3 previewed links", result)
	}
	if _, err := os.Stat(filepath.Join(env.dir, "registry.db")); !os.IsNotExist(err) {
		t.Errorf("dry-run created registry.db (stat err = %v)", err)
	}
}

func TestFetchPanLinksReportsSearchFailure(t *testing.T) {
	env := newPanEpisodeEnv(t, `{"code":5,"message":"upstream exploded"}`)
	result, err := fetchPanLinks(context.Background(), &globalOptions{config: env.dir}, env.opts())
	if err == nil {
		t.Fatal("fetchPanLinks returned nil for code != 0")
	}
	if !strings.Contains(err.Error(), "code 5") || !strings.Contains(err.Error(), "upstream exploded") {
		t.Errorf("error = %q", err)
	}
	if result == nil || result.Source != "pan" {
		t.Errorf("partial result = %+v, want source=pan", result)
	}
}

func TestFetchPanLinksRequiresSiteWhenAmbiguous(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.yaml")
	content := "pan:\n  - key: quark\n    provider: quark\n  - key: aliyun\n    provider: aliyun\n"
	if err := os.WriteFile(sources, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	_, err := fetchPanLinks(context.Background(), &globalOptions{config: dir}, &episodeFetchOptions{
		title:   "x",
		source:  "pan",
		sources: sources,
	})
	if err == nil || !strings.Contains(err.Error(), "pass --site") {
		t.Fatalf("error = %v, want a pass --site error", err)
	}
}

func TestFindPanSite(t *testing.T) {
	if _, err := findPanSite(nil, ""); err == nil {
		t.Fatal("expected an error without a configured pan source")
	}

	sites := []pan.Site{{Key: "quark", Provider: "quark"}, {Key: "aliyun", Provider: "aliyun"}}
	if _, err := findPanSite(sites, ""); err == nil {
		t.Fatal("findPanSite accepted an ambiguous empty key")
	}
	if site, err := findPanSite(sites, "aliyun"); err != nil || site.Key != "aliyun" {
		t.Errorf("findPanSite(aliyun) = %+v, %v", site, err)
	}
	if _, err := findPanSite(sites, "nope"); err == nil || !strings.Contains(err.Error(), "available: quark, aliyun") {
		t.Errorf("findPanSite(nope) error = %v", err)
	}
}

func TestRejectPanFlags(t *testing.T) {
	cases := []struct {
		name string
		opts episodeFetchOptions
		want string
	}{
		{"wait", episodeFetchOptions{wait: true}, "only valid with --source bt"},
		{"media root", episodeFetchOptions{mediaRoot: "/data"}, "only valid with --source cms or bt"},
		{"query", episodeFetchOptions{query: "x"}, "only valid with --source bt"},
		{"episodes", episodeFetchOptions{episodes: "1-3"}, "--episodes is not supported"},
		{"media type", episodeFetchOptions{mediaType: "movie"}, "only valid with --source bt"},
		{"year", episodeFetchOptions{year: 2024}, "only valid with --source bt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rejectPanFlags(nil, &tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	if err := rejectPanFlags(nil, &episodeFetchOptions{mediaType: "tv"}); err != nil {
		t.Fatalf("valid pan flags rejected: %v", err)
	}
}

// captureMainStdout runs fn with os.Stdout redirected to a pipe.
func captureMainStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	oldStdout := os.Stdout
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = writeEnd
	fnErr := fn()
	if closeErr := writeEnd.Close(); closeErr != nil {
		t.Fatalf("close pipe: %v", closeErr)
	}
	os.Stdout = oldStdout
	raw, readErr := io.ReadAll(readEnd)
	if readErr != nil {
		t.Fatalf("read stdout: %v", readErr)
	}
	return string(raw), fnErr
}

func TestPanCLIJSON(t *testing.T) {
	env := newPanEpisodeEnv(t, panFixtureBody)
	global := &globalOptions{}
	root := &cobra.Command{Use: "rk"}
	root.PersistentFlags().StringVar(&global.config, "config", "", "")
	root.PersistentFlags().BoolVar(&global.json, "json", false, "")
	root.AddCommand(newEpisodeCmd(global))
	root.SetArgs([]string{
		"episode", "fetch",
		"--source", "pan",
		"--title", "黑暗荣耀",
		"--sources", env.sources,
		"--config", env.dir,
		"--json",
	})

	output, execErr := captureMainStdout(t, root.Execute)
	if execErr != nil {
		t.Fatalf("rk episode fetch --source pan: %v (output=%s)", execErr, output)
	}
	var result panFetchResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("decode JSON output: %v\n%s", err, output)
	}
	if result.Source != "pan" || result.Site != "quark" {
		t.Errorf("result = %+v", result)
	}
	if result.Recorded != 3 || result.Transferred != 0 || result.Warning != panTransferWarning {
		t.Errorf("recorded/transferred/warning = %d/%d/%q, want 3/0/%q",
			result.Recorded, result.Transferred, result.Warning, panTransferWarning)
	}
	if strings.Contains(output, "drive.example") || strings.Contains(output, "password") {
		t.Fatal("private share fields in command output")
	}
	if !strings.Contains(output, `"recorded": 3`) || !strings.Contains(output, `"transferred": 0`) {
		t.Errorf("JSON output missing required counters:\n%s", output)
	}
}

func TestPrintPanFetchResultHidesPrivateInputs(t *testing.T) {
	result := &panFetchResult{
		Source: "pan",
		Site:   "quark",
		Title:  "黑暗荣耀",
		Query:  "黑暗荣耀",

		CloudTypes: []string{"quark"},
		Recorded:   3,
		Warning:    panTransferWarning,
		Links: []panFetchLink{
			{URL: "https://drive.example/s/aaa", Quality: pan.Quality2160p, Priority: pan.Priority2160p},
			{URL: "https://drive.example/s/bbb", Quality: pan.Quality1080p, Priority: pan.Priority1080p},
			{URL: "https://drive.example/s/ccc", Priority: pan.PriorityUnknown},
		},
	}
	output, err := captureMainStdout(t, func() error { return printPanFetchResult(result, false) })
	if err != nil {
		t.Fatalf("printPanFetchResult: %v", err)
	}
	if strings.Contains(output, "drive.example") {
		t.Fatal("share leaked to terminal")
	}
	for _, want := range []string{
		"registered=3",
		"transferred=0",
		"private share references",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("output missing %q:\n%s", want, output)
		}
	}
}

// TestFetchPanLinksDedupesWhenNoteQualityChanges is the case that
// used to fail: the same URL comes back with a 4K note first and without any
// resolution keyword second. Writing source.quality would make those two
// different identities (2160p vs NULL) and create two rows; the implementation
// therefore leaves quality NULL and refreshes priority instead.
func TestFetchPanLinksDedupesWhenNoteQualityChanges(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body := `{"code":0,"data":{"total":1,"merged_by_type":{"quark":[
			{"url":"https://drive.example/s/same","note":"黑暗荣耀 4K 2160p","source":"plugin:sample"}
		]}}}`
		if calls.Add(1) > 1 {
			body = `{"code":0,"data":{"total":1,"merged_by_type":{"quark":[
				{"url":"https://drive.example/s/same","note":"黑暗荣耀","source":"plugin:sample"}
			]}}}`
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.yaml")
	content := fmt.Sprintf("pan:\n  - key: quark\n    provider: quark\n    base: %s\n", server.URL)
	if err := os.WriteFile(sources, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	global := &globalOptions{config: dir}
	opts := &episodeFetchOptions{title: "黑暗荣耀", source: "pan", sources: sources}

	first, err := fetchPanLinks(context.Background(), global, opts)
	if err != nil {
		t.Fatalf("first fetchPanLinks: %v", err)
	}
	if len(first.Links) != 1 || first.Links[0].Priority != pan.Priority2160p {
		t.Fatalf("first links = %+v, want one 2160p link", first.Links)
	}
	firstID := first.Links[0].SourceID

	second, err := fetchPanLinks(context.Background(), global, opts)
	if err != nil {
		t.Fatalf("second fetchPanLinks: %v", err)
	}
	if len(second.Links) != 1 || second.Links[0].Priority != pan.PriorityUnknown {
		t.Fatalf("second links = %+v, want one unknown-quality link", second.Links)
	}
	if second.Links[0].SourceID != firstID {
		t.Fatalf("source id changed when the note changed: %d → %d", firstID, second.Links[0].SourceID)
	}

	dbPath := filepath.Join(dir, "registry.db")
	total, distinct := countPanSources(t, dbPath)
	if total != 1 || distinct != 1 {
		t.Fatalf("source rows = %d (distinct locator %d), want 1/1", total, distinct)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	defer db.Close()
	var quality sql.NullString
	var priority int
	if err := db.QueryRow(`SELECT quality, priority FROM source WHERE id=? AND locator LIKE 'share:%'`, firstID).
		Scan(&quality, &priority); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if quality.Valid {
		t.Errorf("quality = %q, want NULL", quality.String)
	}
	if priority != pan.PriorityUnknown {
		t.Errorf("priority = %d, want %d after the note lost its 4K keyword", priority, pan.PriorityUnknown)
	}
}

func TestPanShareStoredOutsideRegistryAndDiagnostics(t *testing.T) {
	const input = `{"code":0,"data":{"total":1,"merged_by_type":{"quark":[{"url":"https://drive.example/s/private123","password":"samplephrase","note":"黑暗荣耀 4K sensitive-note","source":"plugin:private-name"}]}}}`
	env := newPanEpisodeEnv(t, input)
	result, err := fetchPanLinks(context.Background(), &globalOptions{config: env.dir}, env.opts())
	if err != nil || result.Recorded != 1 {
		t.Fatal("search", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var locator string
	if err = db.QueryRow("SELECT locator FROM source WHERE id=?", result.Links[0].SourceID).Scan(&locator); err != nil || !strings.HasPrefix(locator, "share:") {
		t.Fatal("missing private reference")
	}
	file := filepath.Join(env.dir, "downloads", "private", strings.TrimPrefix(locator, "share:")+".payload")
	body, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(body), "samplephrase") || !strings.Contains(string(body), "private123") {
		t.Fatal("missing private payload")
	}
	info, err := os.Lstat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("insecure payload")
	}
	for _, formatted := range []bool{false, true} {
		out, err := captureMainStdout(t, func() error { return printPanFetchResult(result, formatted) })
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"drive.example", "private123", "samplephrase", "sensitive-note", "private-name"} {
			if strings.Contains(out, secret) || strings.Contains(locator, secret) {
				t.Fatal("share input in public output")
			}
		}
	}
	hidden := newPanEpisodeEnv(t, strings.Replace(input, "4K", "竖屏短剧", 1))
	_, err = fetchPanLinks(context.Background(), &globalOptions{config: hidden.dir}, hidden.opts())
	if err == nil || strings.Contains(err.Error(), "private123") || strings.Contains(err.Error(), "samplephrase") || strings.Contains(err.Error(), "sensitive-note") {
		t.Fatal("private selection failure")
	}
}
