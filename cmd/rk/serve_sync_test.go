package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// `rk serve` syncs 飞牛 favorites/progress at the head of every round,
// so user_state stops being an empty table that only a manual `rk library sync`
// ever fills.
//
// Every test below is hermetic: a fake 飞牛 (httptest), a stub CMS for
// discovery, and corrections for matching (no TMDB key, no real network).

// fakeFeiniuFavorite is /v/api/v1/favorite/list: one favorite, identified by
// trim_id (the real shape — imdb_id is not the TMDB id).
const fakeFeiniuFavorite = `{"code":0,"data":{"total":1,"list":[
  {"guid":"fav-1","type":"TV","title":"示例长片",
   "trim_id":"tt900001","is_favorite":1,"episode_number":0}
]}}`

// fakeFeiniuPlays is /v/api/v1/play/list: a bare array without any TMDB id, only
// the Chinese show name.
const fakeFeiniuPlays = `{"code":0,"data":[
  {"guid":"play-1","type":"Episode","tv_title":"示例剧集2","title":"逃出火场",
   "trim_id":null,"season_number":1,"episode_number":1}
]}`

// fakeFeiniu is the 飞牛 API the round sync talks to. It counts requests so the
// switch-off test can prove the timer never touched it.
type fakeFeiniu struct {
	server     *httptest.Server
	mu         sync.Mutex
	hits       int
	fail       bool
	failedFeed string
	emptyFeeds bool
}

func newRoundSyncFeiniu(t *testing.T) *fakeFeiniu {
	t.Helper()
	fake := &fakeFeiniu{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.hits++
		fail := fake.fail
		failedFeed, empty := fake.failedFeed, fake.emptyFeeds
		fake.mu.Unlock()
		if r.URL.Path == failedFeed {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if empty {
			switch r.URL.Path {
			case "/v/api/v1/favorite/list":
				_, _ = io.WriteString(w, `{"code":0,"data":{"total":0,"list":[]}}`)
				return
			case "/v/api/v1/play/list":
				_, _ = io.WriteString(w, `{"code":0,"data":[]}`)
				return
			}
		}
		if fail {
			http.Error(w, `{"code":5000,"msg":"token 已过期"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, fakeFeiniuFavorite)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, fakeFeiniuPlays)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeFeiniu) setFail(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
}

func (f *fakeFeiniu) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

// roundSyncEnv is a data directory whose only external edge is the fake 飞牛.
// Discovery/sourcing use a local CMS stub, matching uses corrections.
type roundSyncEnv struct {
	dir         string
	sourcesPath string
	feiniu      *fakeFeiniu
}

// newRoundSyncEnv writes the four documents (hooks.yaml is left absent: no
// webhook bus). syncSwitch is the raw fntv key line, e.g.
// "sync_user_state: false"; "" leaves the key out, i.e. the default (on).
func newRoundSyncEnv(t *testing.T, syncSwitch string) *roundSyncEnv {
	t.Helper()
	// Hermetic by contract: no TMDB key, no 飞牛 address in the environment.
	t.Setenv("TMDB_API_KEY", "")
	t.Setenv("FNTV_BASE", "")
	t.Setenv("FLYNIU_BASE", "")

	dir := t.TempDir()
	feiniu := newRoundSyncFeiniu(t)
	cms := cmsDiscoverTestStub(t)
	mediaRoot := filepath.Join(t.TempDir(), "media")

	extra := ""
	if strings.TrimSpace(syncSwitch) != "" {
		extra = "  " + strings.TrimSpace(syncSwitch) + "\n"
	}
	sources := fmt.Sprintf(`discover:
  - source: cms
    site: stub
    class: 韩剧
    limit: 2
cms:
  - key: stub
    name: 测试站
    api: %s/api.php/provide/vod/
    referer: %s/
    alive: true
fntv:
  base: %s
  media_root: %s
%s`, cms.URL, cms.URL, feiniu.server.URL, mediaRoot, extra)

	files := map[string]string{
		"rules.yaml": cliRules,
		// No TMDB in these tests: a correction hit bypasses the search, so the
		// discovered CMS titles still reach Matched.
		"corrections.yaml": `corrections:
  - pattern: "^黑暗荣耀$"
    tmdb_id: 70101
    media_type: tv
  - pattern: "^我的解放日志$"
    tmdb_id: 70102
    media_type: tv
  - pattern: "^同步失败测试$"
    tmdb_id: 70103
    media_type: tv
`,
		"sources.yaml": sources,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return &roundSyncEnv{dir: dir, sourcesPath: filepath.Join(dir, "sources.yaml"), feiniu: feiniu}
}

func testRoundLibrarySync(t *testing.T, path string, logf func(string, ...any)) *roundLibrarySync {
	t.Helper()
	doc, err := config.LoadSources(path)
	if err != nil {
		t.Fatal(err)
	}
	return roundSyncForSources(doc, path, logf)
}

func (env *roundSyncEnv) newStack(t *testing.T) *autoStack {
	t.Helper()
	stack, err := newAutoStack(&globalOptions{config: env.dir}, autoBuildOptions{
		sourcesPath: env.sourcesPath,
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	stack.librarySync = testRoundLibrarySync(t, env.sourcesPath, log.Printf)
	return stack
}

// seedTitle inserts one title in the given state, as discovery / a previous
// round would have left it.
func seedRoundSyncTitle(t *testing.T, dir string, tmdbID int64, state registry.State, name string) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	now := time.Now().Unix()
	from := "test"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID:         tmdbID,
		MediaType:      "tv",
		NameZH:         &name,
		State:          state,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

// roundSyncTitlesInState counts the registry rows in one state.
func roundSyncTitlesInState(t *testing.T, dir string, state registry.State) int {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	titles, err := st.ListTitlesByState(context.Background(), state, 0)
	if err != nil {
		t.Fatalf("ListTitlesByState(%s): %v", state, err)
	}
	return len(titles)
}

// roundSyncState reads one title's lifecycle state.
func roundSyncState(t *testing.T, dir string, tmdbID int64) registry.State {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	title, err := st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle(%d): %v", tmdbID, err)
	}
	return title.State
}

// syncLogBuffer is a log.Writer safe to read while the round goroutine writes.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureRoundLog redirects the standard logger (what `rk serve` and
// runAutoRound use) for the duration of one test.
func captureRoundLog(t *testing.T) *syncLogBuffer {
	t.Helper()
	buf := &syncLogBuffer{}
	previous := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return buf
}

// logSyncLines echoes the sync-related lines of a captured log, so `go test -v`
// shows the exact operator-facing output this test is about (records/favorited/
// watching, the skip reason, the failure warning, the named Watching moves).
func logSyncLines(t *testing.T, text string) {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "sync") {
			t.Logf("serve log: %s", line)
		}
	}
}

// waitForRoundSync polls cond until it holds or the deadline expires.
func waitForRoundSync(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// Acceptance #2: fake 飞牛 + token + the serve timer → user_state gets rows, the
// round log carries records/favorited/watching, and the show the sync moved is
// named instead of only counted.
func TestServeTimerSyncsFeiniuEachRound(t *testing.T) {
	env := newRoundSyncEnv(t, "") // switch absent = default on
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-048")
	seedRoundSyncTitle(t, env.dir, 3101, registry.StateAvailable, "示例剧集2")
	seedRoundSyncTitle(t, env.dir, 900001, registry.StateAvailable, "示例长片")
	logs := captureRoundLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	opts := &serveOptions{addr: "127.0.0.1:0", autoInterval: 100 * time.Millisecond}
	go func() { done <- runServe(ctx, &globalOptions{config: env.dir}, opts) }()

	waitForRoundSync(t, "the round sync summary", 15*time.Second, func() bool {
		return strings.Contains(logs.String(), "sync: records=")
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runServe: %v", err)
	}

	aux, err := lifecycle.OpenRegistry(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	defer aux.Close()

	favorite, found, err := aux.GetUserState(context.Background(), 900001)
	if err != nil || !found {
		t.Fatalf("user_state(900001): found=%v err=%v", found, err)
	}
	if favorite.Favorited == nil || !*favorite.Favorited {
		t.Errorf("user_state(900001) favorited = %v, want true", favorite.Favorited)
	}
	watched, found, err := aux.GetUserState(context.Background(), 3101)
	if err != nil || !found {
		t.Fatalf("user_state(3101): found=%v err=%v", found, err)
	}
	if watched.WatchedTo == nil || *watched.WatchedTo != 1 {
		t.Errorf("user_state(3101) watched_to = %v, want 1", watched.WatchedTo)
	}
	if got := roundSyncState(t, env.dir, 3101); got != registry.StateWatching {
		t.Errorf("示例剧集2 state = %s, want Watching (Available→Watching from the synced progress)", got)
	}

	text := logs.String()
	if !strings.Contains(text, "sync: records=2 favorited=1 watching=1") {
		t.Errorf("round log has no records/favorited/watching summary:\n%s", text)
	}
	if !strings.Contains(text, "now Watching: 示例剧集2") {
		t.Errorf("round log does not name the show that became Watching:\n%s", text)
	}
	logSyncLines(t, text)
}

// Acceptance #3: a broken 飞牛 must not stop the round. Discovery and matching
// still run (the CMS stub's two titles plus the seeded one all reach Matched),
// the round closes, and the log carries a warning — no panic, no early return.
func TestRoundContinuesWhenFeiniuFails(t *testing.T) {
	env := newRoundSyncEnv(t, "")
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-048")
	env.feiniu.setFail(true)
	seedRoundSyncTitle(t, env.dir, -9103, registry.StateDiscovered, "同步失败测试")
	logs := captureRoundLog(t)

	stack := env.newStack(t)
	defer closeAutoStack(stack)

	runAutoRound(context.Background(), stack, pipeline.Options{Discover: true, MatchLimit: 20, AdvanceLimit: 50})

	text := logs.String()
	if !strings.Contains(text, "sync failed") {
		t.Errorf("a failing 飞牛 produced no warning:\n%s", text)
	}
	if strings.Contains(text, "panic") {
		t.Errorf("round log mentions a panic:\n%s", text)
	}
	if runs := automationRuns(t, env.dir); runs < 1 {
		t.Errorf("automation.run events = %d, want >= 1 (the round never closed)", runs)
	}
	// Discovery landed the stub's two candidates and matching resolved all three
	// titles through corrections: the pipeline really ran despite the sync error.
	if matched := roundSyncTitlesInState(t, env.dir, registry.StateMatched); matched != 3 {
		t.Errorf("Matched titles = %d, want 3 (2 discovered + 1 seeded, all via corrections)", matched)
	}
	if discovered := roundSyncTitlesInState(t, env.dir, registry.StateDiscovered); discovered != 0 {
		t.Errorf("Discovered titles = %d, want 0 (matching must run in the same round)", discovered)
	}
	logSyncLines(t, text)
}

// TestFailingSyncLeavesExistingUserStateAlone is the favorites-sync half of the
// isolation requirement: a 飞牛 outage must not corrupt or erase what the last
// successful sync recorded, because the maintain pass schedules from user_state.
// The failover copy of the row is what the next successful sync will COALESCE
// into, so a transient 500 must not mean "no favorites this round".
func TestFailingSyncLeavesExistingUserStateAlone(t *testing.T) {
	env := newRoundSyncEnv(t, "")
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-048")
	env.feiniu.setFail(true)
	seedRoundSyncTitle(t, env.dir, -9104, registry.StateAvailable, "收藏记录测试")

	aux, err := lifecycle.OpenRegistry(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	favorited := true
	if err := aux.PutUserState(context.Background(), &registry.UserState{
		TMDBID: -9104, Favorited: &favorited,
	}); err != nil {
		_ = aux.Close()
		t.Fatalf("PutUserState: %v", err)
	}
	_ = aux.Close()

	logs := captureRoundLog(t)
	stack := env.newStack(t)
	defer closeAutoStack(stack)
	runAutoRound(context.Background(), stack, pipeline.Options{AdvanceLimit: 50})

	aux, err = lifecycle.OpenRegistry(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("reopen registry: %v", err)
	}
	defer aux.Close()
	user, found, err := aux.GetUserState(context.Background(), -9104)
	if err != nil || !found {
		t.Fatalf("GetUserState = (%+v, %v, %v), want the pre-existing row", user, found, err)
	}
	if user.Favorited == nil || !*user.Favorited {
		t.Errorf("failing sync changed the favorite flag: %+v", user)
	}
	if runs := automationRuns(t, env.dir); runs < 1 {
		t.Errorf("automation.run events = %d, want >= 1 (the round must still close)", runs)
	}
	if !strings.Contains(logs.String(), "sync failed") {
		t.Errorf("failing sync produced no warning:\n%s", logs.String())
	}
}

// Acceptance #4: no token → the round skips the sync, says why, and runs the
// pipeline exactly as before. It also must not touch 飞牛 at all.
func TestRoundSkipsSyncWithoutToken(t *testing.T) {
	env := newRoundSyncEnv(t, "")
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FLYNIU_TOKEN", "")
	seedRoundSyncTitle(t, env.dir, -9103, registry.StateDiscovered, "同步失败测试")
	logs := captureRoundLog(t)

	stack := env.newStack(t)
	defer closeAutoStack(stack)

	runAutoRound(context.Background(), stack, pipeline.Options{MatchLimit: 20, AdvanceLimit: 50})

	text := logs.String()
	if !strings.Contains(text, "sync skipped") || !strings.Contains(text, "FNTV_TOKEN") {
		t.Errorf("no-token round did not say why the sync was skipped:\n%s", text)
	}
	if hits := env.feiniu.count(); hits != 0 {
		t.Errorf("飞牛 requests without a token = %d, want 0", hits)
	}
	if runs := automationRuns(t, env.dir); runs < 1 {
		t.Errorf("automation.run events = %d, want >= 1", runs)
	}
	if got := roundSyncState(t, env.dir, 70103); got != registry.StateMatched {
		t.Errorf("seeded title state = %s, want Matched (the round must keep working)", got)
	}
	logSyncLines(t, text)
}

// Acceptance #5: switching the sync off means the timer never touches 飞牛 — 0
// requests — and no per-round sync line appears; the round itself is unchanged.
func TestRoundSyncSwitchOffNeverCallsFeiniu(t *testing.T) {
	env := newRoundSyncEnv(t, "sync_user_state: false")
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-048")
	seedRoundSyncTitle(t, env.dir, -9103, registry.StateDiscovered, "同步失败测试")
	logs := captureRoundLog(t)

	stack := env.newStack(t)
	defer closeAutoStack(stack)

	ctx, cancel := context.WithCancel(context.Background())
	done := startAutoLoop(ctx, stack, 20*time.Millisecond, pipeline.Options{MatchLimit: 20, AdvanceLimit: 50})
	waitForRoundSync(t, "one round to close", 15*time.Second, func() bool {
		return automationRuns(t, env.dir) >= 1
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the timer did not stop after the context was cancelled")
	}

	if hits := env.feiniu.count(); hits != 0 {
		t.Errorf("飞牛 requests with fntv.sync_user_state:false = %d, want 0", hits)
	}
	if text := logs.String(); strings.Contains(text, "sync") {
		t.Errorf("switch off still printed a per-round sync line:\n%s", text)
	}
	logSyncLines(t, logs.String())
}

// Acceptance #6: `rk auto` is one explicit round and keeps its meaning — with a
// token and an address configured it still never syncs 飞牛.
func TestAutoCommandNeverSyncsFeiniu(t *testing.T) {
	env := newRoundSyncEnv(t, "")
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-048")
	seedRoundSyncTitle(t, env.dir, -9103, registry.StateDiscovered, "同步失败测试")

	stdout, stderr, err := runRoot(t, "auto", "--config", env.dir, "--json")
	if err != nil {
		t.Fatalf("rk auto: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	if hits := env.feiniu.count(); hits != 0 {
		t.Errorf("rk auto called 飞牛 %d times, want 0 (a single round must not sync)", hits)
	}
	if strings.Contains(stdout+stderr, "sync") {
		t.Errorf("rk auto printed a round-sync line:\nstdout=%s\nstderr=%s", stdout, stderr)
	}
	if got := roundSyncState(t, env.dir, 70103); got != registry.StateMatched {
		t.Errorf("rk auto did not advance the seeded title: state = %s, want Matched", got)
	}
}
