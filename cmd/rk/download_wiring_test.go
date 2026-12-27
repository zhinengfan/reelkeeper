package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Distinctive values make any credential leak in an error/log/DB row obvious.
const (
	wiringProwlarrKey = "mock-indexer-credential"
	wiringQBUser      = "SECRET-QB-USER-4c21"
	wiringQBPass      = "SECRET-QB-PASS-77bd"
)

type wiringEnv struct {
	dir       string
	mediaRoot string
	savePath  string

	prowlarr      *httptest.Server
	qb            *httptest.Server
	mu            sync.Mutex
	prowlarrCalls int
	qbCalls       map[string]int
	torrents      map[string]bool
}

func (e *wiringEnv) counts() (int, map[string]int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	copyCounts := make(map[string]int, len(e.qbCalls))
	for path, n := range e.qbCalls {
		copyCounts[path] = n
	}
	return e.prowlarrCalls, copyCounts
}

func newWiringEnv(t *testing.T) *wiringEnv {
	t.Helper()
	root := t.TempDir()
	e := &wiringEnv{
		dir:       filepath.Join(root, "data"),
		mediaRoot: filepath.Join(root, "media"),
		savePath:  filepath.Join(root, "qb-downloads"),
		qbCalls:   map[string]int{},
		torrents:  map[string]bool{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": true},
	}
	for _, dir := range []string{e.dir, e.mediaRoot, e.savePath} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	e.prowlarr = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		if r.URL.Path == "/api/v1/search" {
			e.prowlarrCalls++
		}
		key := r.Header.Get("X-Api-Key")
		e.mu.Unlock()
		if key != wiringProwlarrKey {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/indexer" {
			_, _ = w.Write([]byte(`[{"id":1,"enable":true}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(e.prowlarr.Close)

	e.qb = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.qbCalls[r.URL.Path]++
		e.mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case "/api/v2/torrents/delete":
			// Counted above; the body is ignored so a delete would be visible
			// in e.qbCalls but could not actually destroy the fake torrent.
			_, _ = w.Write([]byte(""))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(e.qb.Close)

	t.Setenv("WIRING_PROWLARR_KEY", wiringProwlarrKey)
	t.Setenv("WIRING_QB_USER", wiringQBUser)
	t.Setenv("WIRING_QB_PASS", wiringQBPass)
	return e
}

func (e *wiringEnv) sourcesYAML(t *testing.T, btEntries string) string {
	t.Helper()
	path := filepath.Join(e.dir, "sources.yaml")
	body := fmt.Sprintf(`%s
fntv:
  media_root: %s
`, btEntries, e.mediaRoot)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return path
}

func (e *wiringEnv) goodBTEntries() string {
	return fmt.Sprintf(`bt:
  - key: broken-first
    url: %s
    apikey_env: WIRING_PROWLARR_KEY
    downloader:
      kind: qbittorrent
      url: %s
      username_env: WIRING_QB_USER
      password_env: WIRING_QB_PASS
      save_path: %s
  - key: good-second
    url: %s
    apikey_env: WIRING_PROWLARR_KEY
    downloader:
      kind: qbittorrent
      url: %s
      username_env: WIRING_QB_USER
      password_env: WIRING_QB_PASS
      save_path: %s
      category: rk-tv
`, e.prowlarr.URL, e.qb.URL, e.savePath, e.prowlarr.URL, e.qb.URL, e.savePath)
}

func (e *wiringEnv) writeRules(t *testing.T, downloadBlock string) {
	t.Helper()
	body := fmt.Sprintf(`match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [bt]
    target_quality: 1080p
lifecycle:
  prune:
    enabled: false
%s`, downloadBlock)
	if err := os.WriteFile(filepath.Join(e.dir, "rules.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write rules.yaml: %v", err)
	}
}

func (e *wiringEnv) deps(t *testing.T) downloadWiringDeps {
	t.Helper()
	ruleEngine, err := rules.Load(e.dir)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	s, err := store.Open(filepath.Join(e.dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return downloadWiringDeps{
		Policy: ruleEngine, Store: s, DataDir: e.dir,
		SourcesPath: filepath.Join(e.dir, "sources.yaml"),
		MediaRoot:   e.mediaRoot, Timeout: 2 * time.Second,
	}
}

func containsSecret(items ...string) bool {
	for _, item := range items {
		for _, secret := range []string{wiringProwlarrKey, wiringQBUser, wiringQBPass} {
			if strings.Contains(item, secret) {
				return true
			}
		}
	}
	return false
}

func TestBuildDownloadRunnerPicksFirstUsableBTAndHidesSecrets(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	deps := e.deps(t)

	runner, result, err := buildDownloadRunner(deps)
	if err != nil {
		t.Fatalf("buildDownloadRunner: %v", err)
	}
	if runner == nil || result.InstanceID != "good-second" || result.Category != "rk-tv" ||
		result.SavePath != e.savePath {
		t.Fatalf("result = %+v runner=%v", result, runner != nil)
	}
	if !strings.Contains(result.Summary, "good-second") || !strings.Contains(result.Summary, "rk-tv") {
		t.Fatalf("summary = %q", result.Summary)
	}
	if containsSecret(result.Summary) {
		t.Fatalf("summary leaked a credential: %q", result.Summary)
	}
	// YAML carries the category explicitly (no guessed label).
	sources, err := config.LoadSources(filepath.Join(e.dir, "sources.yaml"))
	if err != nil || len(sources.BT) != 2 || sources.BT[1].Downloader.Category != "rk-tv" {
		t.Fatalf("category not parsed: sources=%+v err=%v", sources.BT, err)
	}
	prowlarrCalls, qbCalls := e.counts()
	if prowlarrCalls != 0 || len(qbCalls) != 0 {
		t.Fatalf("construction made external calls: prowlarr=%d qb=%v", prowlarrCalls, qbCalls)
	}
}

func TestBuildDownloadRunnerDegradesOnMissingBTAndIsLoudOnMisconfiguration(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, "cms: []\n")
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	deps := e.deps(t)
	_, _, err := buildDownloadRunner(deps)
	if !errors.Is(err, errNoBTSource) {
		t.Fatalf("missing bt[]: err=%v, want errNoBTSource", err)
	}

	// The stack degrades to channel-unsupported rather than silently enabling.
	stack, err := newAutoStack(&globalOptions{config: e.dir}, autoBuildOptions{
		sourcesPath: filepath.Join(e.dir, "sources.yaml"), mediaRoot: e.mediaRoot,
		download: true, timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("newAutoStack without bt[]: %v", err)
	}
	defer stack.Close()
	if stack.downloadRunner != nil {
		t.Fatal("missing bt[] installed a download runner")
	}

	// A bt[] entry that exists but omits the explicit category is loud.
	e.sourcesYAML(t, fmt.Sprintf(`bt:
  - key: broken
    url: %s
    apikey_env: WIRING_PROWLARR_KEY
    downloader:
      kind: qbittorrent
      url: %s
      username_env: WIRING_QB_USER
      password_env: WIRING_QB_PASS
      save_path: %s
`, e.prowlarr.URL, e.qb.URL, e.savePath))
	_, _, err = buildDownloadRunner(e.deps(t))
	if err == nil || !strings.Contains(err.Error(), "category") {
		t.Fatalf("misconfigured bt[]: err=%v, want explicit category error", err)
	}
	_, err = newAutoStack(&globalOptions{config: e.dir}, autoBuildOptions{
		sourcesPath: filepath.Join(e.dir, "sources.yaml"), mediaRoot: e.mediaRoot,
		download: true, timeout: 2 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "enable BT downloads") {
		t.Fatalf("newAutoStack with misconfigured bt[]: err=%v", err)
	}
}

func TestAutoDryRunInstallsNoPlannerAndMakesZeroExternalCalls(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	stack, err := newAutoStack(&globalOptions{config: e.dir}, autoBuildOptions{
		sourcesPath: filepath.Join(e.dir, "sources.yaml"), mediaRoot: e.mediaRoot,
		download: true, dryRun: true, timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("newAutoStack dry-run: %v", err)
	}
	defer stack.Close()
	if stack.downloadRunner != nil {
		t.Fatal("dry-run installed a download runner/planner")
	}
	if _, err := stack.Run(context.Background(), pipeline.Options{DryRun: true}); err != nil {
		t.Fatalf("dry Run: %v", err)
	}
	prowlarrCalls, qbCalls := e.counts()
	if prowlarrCalls != 0 || len(qbCalls) != 0 {
		t.Fatalf("dry-run made external calls: prowlarr=%d qb=%v", prowlarrCalls, qbCalls)
	}
	s, err := store.Open(filepath.Join(e.dir, "registry.db"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	jobs, err := s.ListJobs(context.Background(), store.JobFilter{})
	if err != nil || len(jobs) != 0 {
		t.Fatalf("dry-run created jobs: %+v err=%v", jobs, err)
	}
}

func TestEnabledWiringRunsDueOnceAgainstHttptestServices(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n  capacity:\n    headroom_gb: 0.001\n    minimum_reserve_gb: 0.001\n")
	ctx := context.Background()

	// Seed an authorized job so the real executor reaches Prowlarr. An empty
	// indexer answer fails the job without ever touching qB.
	s, err := store.Open(filepath.Join(e.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	year := 2024
	name := "测试剧"
	english := "Test Show"
	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: 501, MediaType: "tv", NameZH: &name, NameEN: &english, Year: &year, State: registry.StateAvailable}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	aired := "20240101"
	if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 501, Season: 1, Episode: 1, AirDate: &aired}); err != nil {
		t.Fatal(err)
	}
	intent, err := s.CreateSaveIntent(ctx, registry.LocalSaveIntent{
		TMDBID: 501, MediaType: "tv", Scope: registry.SaveScopeEpisode,
		Season: intPtrCLI(1), Episode: intPtrCLI(1), Mode: registry.SaveModeOn, TargetQuality: "1080p",
	})
	if err != nil {
		t.Fatalf("CreateSaveIntent: %v", err)
	}
	job, err := s.CreateJob(ctx, registry.DownloadJob{
		TMDBID: 501, MediaType: "tv", Season: intPtrCLI(1), Episode: intPtrCLI(1),
		TargetQuality: "1080p", Authorization: registry.JobAuthorizationIntent, IntentID: int64PtrCLI(intent.ID), IntentRevision: int64PtrCLI(intent.Revision),
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	// Put the job on the searching step so one RunDue performs exactly one
	// real Prowlarr query (the state machine advances one step per call).
	if _, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobSearching, registry.JobTransition{}); err != nil {
		t.Fatalf("TransitionJob(searching): %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	stack, err := newAutoStack(&globalOptions{config: e.dir}, autoBuildOptions{
		sourcesPath: filepath.Join(e.dir, "sources.yaml"), mediaRoot: e.mediaRoot,
		download: true, timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	defer stack.Close()
	if stack.downloadRunner == nil {
		t.Fatal("explicit --download did not install a runner")
	}

	report, err := advanceDownloadsOnce(ctx, stack, 1)
	if err != nil {
		t.Fatalf("advanceDownloadsOnce: %v", err)
	}
	prowlarrCalls, qbCalls := e.counts()
	stored, err := stack.store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if report.Advanced != 1 || prowlarrCalls < 1 || qbCalls["/api/v2/torrents/delete"] != 0 {
			t.Fatalf("search: report=%+v prowlarr=%d qb=%v", report, prowlarrCalls, qbCalls)
		}
		if stored.State != registry.JobWaiting && stored.State != registry.JobFailed {
			t.Fatalf("job state = %s, want waiting/failed after empty search", stored.State)
		}
	} else if stored.State != registry.JobSearching || len(report.Steps) != 1 || report.Steps[0].Reason != "capacity" ||
		len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "unsupported on this platform") || prowlarrCalls != 0 || len(qbCalls) != 0 {
		t.Fatalf("unsupported capacity: job=%s report=%+v prowlarr=%d qb=%v", stored.State, report, prowlarrCalls, qbCalls)
	}
	// No credential from the environment is written into any DB event.
	rows, err := stack.store.EventsSince(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		body, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if containsSecret(string(body)) {
			t.Fatal("event row contains fixture credentials")
		}
	}
}

func TestBTAdapterCancelDoesNotDeleteOrTouchExternalState(t *testing.T) {
	e := newWiringEnv(t)
	qb, err := bt.NewQB(bt.QBConfig{URL: e.qb.URL, Username: wiringQBUser, Password: wiringQBPass, Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewQB: %v", err)
	}
	adapter, err := download.NewQBDownloader("test-instance", qb)
	if err != nil {
		t.Fatalf("NewQBDownloader: %v", err)
	}
	if adapter.Capabilities().Delete {
		t.Fatal("BT adapter advertises Delete; qB tasks/data must be retained")
	}
	handle := download.ExternalHandle{InstanceID: "test-instance", ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	if err := adapter.Cancel(context.Background(), handle); err != nil {
		t.Fatalf("adapter.Cancel: %v", err)
	}
	_, qbCalls := e.counts()
	if len(qbCalls) != 0 {
		t.Fatalf("adapter.Cancel made qB calls: %v", qbCalls)
	}
	e.mu.Lock()
	stillThere := e.torrents[handle.ID]
	e.mu.Unlock()
	if !stillThere {
		t.Fatal("fake qB torrent was removed by Cancel")
	}
}

func int64PtrCLI(value int64) *int64 { return &value }

func TestAutoCobraDryRunWithDownloadMakesNoCalls(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	out, _, err := runRK(t, "--config", e.dir, "--json", "auto", "--dry-run", "--download")
	if err != nil {
		t.Fatalf("auto --dry-run --download: %v\nstdout=%s", err, out)
	}
	prowlarrCalls, qbCalls := e.counts()
	if prowlarrCalls != 0 || len(qbCalls) != 0 {
		t.Fatalf("auto dry-run made external calls: prowlarr=%d qb=%v", prowlarrCalls, qbCalls)
	}
	s, err := store.Open(filepath.Join(e.dir, "registry.db"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	jobs, err := s.ListJobs(context.Background(), store.JobFilter{})
	if err != nil || len(jobs) != 0 {
		t.Fatalf("auto dry-run created jobs: %+v err=%v", jobs, err)
	}
}

func TestAutoDownloadKeepsLocksWithRegistryWhenSourcesOverridden(t *testing.T) {
	e := newWiringEnv(t)
	sources := e.sourcesYAML(t, e.goodBTEntries())
	overrideDir := t.TempDir()
	override := filepath.Join(overrideDir, "sources.yaml")
	if err := os.Rename(sources, override); err != nil {
		t.Fatal(err)
	}
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	stack, err := newAutoStack(&globalOptions{config: e.dir}, autoBuildOptions{
		sourcesPath: override, mediaRoot: e.mediaRoot, download: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	if _, err := advanceDownloadsOnce(context.Background(), stack, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(overrideDir, "downloads")); !os.IsNotExist(err) {
		t.Errorf("downloads beside sources override: stat = %v, want absent", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "downloads", "locks", "scheduler")); err != nil {
		t.Fatalf("scheduler lock directory beside registry: %v", err)
	}
}

func TestAutoDownloadAcceptsRelativeConfigDir(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.Rel(cwd, e.dir)
	if err != nil {
		t.Fatal(err)
	}
	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{download: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	if stack.downloadRunner == nil {
		t.Fatal("no download runner")
	}
}

func TestDownloaderCanRunWithoutSearchService(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, fmt.Sprintf(`downloaders:
  - id: selected
    driver: qbittorrent
    url: %s
    username_env: WIRING_QB_USER
    password_env: WIRING_QB_PASS
    save_path: %s
    category: rk-tv
default_downloader_id: selected
`, e.qb.URL, e.savePath))
	e.writeRules(t, "download:\n  kinds: [bt]\n")
	_, result, err := buildDownloadRunner(e.deps(t))
	if err != nil || result.InstanceID != "selected" || !strings.Contains(result.Summary, "indexers=0") {
		t.Fatal(result, err)
	}
	if calls, requests := e.counts(); calls != 0 || len(requests) > 0 {
		t.Fatal("setup started a network operation")
	}
}

func TestDriveOnlyAndNamedDevices(t *testing.T) {
	for _, kind := range []string{"pan", "fnos", "transmission"} {
		t.Run(kind, func(t *testing.T) {
			e := newWiringEnv(t)
			entry := fmt.Sprintf("downloaders:\n  - {id: test, driver: %s, save_path: %q, category: rk-tv, url: %q}\ndefault_downloader_id: test\n", kind, e.savePath, e.qb.URL)
			if kind == "pan" {
				entry = fmt.Sprintf("drives:\n  - {id: test, provider: aliyun, root: %q}\n", e.savePath)
			}
			e.sourcesYAML(t, entry)
			e.writeRules(t, "download:\n  kinds: [bt, pan]\n")
			r, result, err := buildDownloadRunner(e.deps(t))
			if err != nil || r == nil {
				t.Fatal(result, err)
			}
			switch kind {
			case "pan":
				if result.Kind != "pan" || !strings.Contains(result.Summary, "drives=1") {
					t.Fatal(result)
				}
			case "fnos":
				if result.InstanceID != "test" || !strings.Contains(result.Summary, "manual") {
					t.Fatal(result)
				}
			default:
				if result.InstanceID != "test" || !strings.Contains(result.Summary, "indexers=0") {
					t.Fatal(result)
				}
			}
			if calls, requests := e.counts(); calls != 0 || len(requests) > 0 {
				t.Fatal("construction contacted a service")
			}
		})
	}
}

func TestLegacyBTRequiresUnambiguousKeysBeforeDispatch(t *testing.T) {
	e := newWiringEnv(t)
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	deps := e.deps(t)
	for _, key := range []string{"''", "'  '", "broken-first"} {
		e.sourcesYAML(t, strings.Replace(e.goodBTEntries(), "key: good-second", "key: "+key, 1))
		if r, _, err := buildDownloadRunner(deps); err == nil || r != nil || !strings.Contains(err.Error(), "bt[") {
			t.Fatalf("key %q: runner=%v err=%v", key, r != nil, err)
		}
	}
	if searches, calls := e.counts(); searches != 0 || len(calls) != 0 {
		t.Fatal("ambiguous bt[] contacted a service")
	}
}
