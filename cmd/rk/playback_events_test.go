package main

// Playback event wiring: serve must deliver play.failed through hooks.yaml (the
// same subscribers the lifecycle uses), record source.endpoint observations, and
// keep legacy playback working when hooks.yaml or SQLite is unavailable.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// freeLoopbackAddr reserves a loopback port for a short-lived test server.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve addr: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release addr: %v", err)
	}
	return addr
}

// waitForHealth blocks until /health answers 200 or the deadline passes.
func waitForHealth(t *testing.T, addr string, deadline time.Duration) {
	t.Helper()
	client := &http.Client{Timeout: 200 * time.Millisecond}
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		resp, err := client.Get("http://" + addr + "/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("serve did not become healthy at %s within %s", addr, deadline)
}

// serveTestConfig writes sources.yaml/hooks.yaml (optional) and returns the dir.
func serveTestConfig(t *testing.T, cmsAPI, hooks string) string {
	t.Helper()
	dir := t.TempDir()
	sources := fmt.Sprintf(`cms:
  - key: stub
    name: 测试站
    api: %s
    referer: %s/
    alive: true
`, cmsAPI, strings.TrimSuffix(cmsAPI, "/api.php/provide/vod/"))
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte(sources), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	if hooks != "" {
		if err := os.WriteFile(filepath.Join(dir, "hooks.yaml"), []byte(hooks), 0o644); err != nil {
			t.Fatalf("write hooks.yaml: %v", err)
		}
	}
	return dir
}

// createEmptyRegistry makes the registry.db that serve's lazy sink opens.
func createEmptyRegistry(t *testing.T, dir string) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

func runServeForTest(t *testing.T, dir string) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	addr := freeLoopbackAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, &globalOptions{config: dir}, &serveOptions{addr: addr, autoInterval: 0})
	}()
	waitForHealth(t, addr, 10*time.Second)
	return addr, cancel, done
}

func stopServe(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runServe: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("rk serve did not shut down")
	}
}

// TestServeDeliversPlayFailedToWebhook is the end-to-end path: a
// /hls?tmdb= failure is persisted and POSTed to the hooks.yaml subscriber,
// while the player still receives its 502.
func TestServeDeliversPlayFailedToWebhook(t *testing.T) {
	cmsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html>Just a moment...</html>"))
	}))
	t.Cleanup(cmsSrv.Close)

	received := make(chan map[string]any, 4)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("webhook decode: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- body
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(webhook.Close)

	hooks := fmt.Sprintf("hooks:\n  on_any:\n    - url: %s\n      events: [\"play.failed\"]\n", webhook.URL)
	dir := serveTestConfig(t, cmsSrv.URL+"/api.php/provide/vod/", hooks)
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	seedManualTitle(t, st, 1, "谷雨", "Rain", 2026)
	st.Close()
	addr, cancel, done := runServeForTest(t, dir)
	defer stopServe(t, cancel, done)

	resp, err := http.Get("http://" + addr + "/hls?tmdb=1&type=tv&season=1&ep=1")
	if err != nil {
		t.Fatalf("GET /hls: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("playback status = %d, want 502", resp.StatusCode)
	}

	select {
	case body := <-received:
		if got := body["topic"]; got != events.TopicPlayFailed {
			t.Errorf("webhook topic = %v, want %s", got, events.TopicPlayFailed)
		}
		payload, ok := body["payload"].(map[string]any)
		if !ok {
			t.Fatalf("webhook payload = %T", body["payload"])
		}
		if payload["entry"] != "stable" || payload["tmdb_id"] != float64(1) {
			t.Errorf("webhook payload = %v, want entry=stable tmdb_id=1", payload)
		}
		if payload["class"] != "search_error" {
			t.Errorf("payload class = %v, want search_error", payload["class"])
		}
	case <-time.After(10 * time.Second):
		t.Fatal("webhook did not receive play.failed within 10s")
	}
}

// TestEndpointObservationRecorderPersistsSourceEndpoint covers the CMS health
// hook: a cooldown transition becomes one source.endpoint row (credential-free
// endpoint id, stage, kind, time), without touching playback.
func TestEndpointObservationRecorderPersistsSourceEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(upstream.Close)
	api := upstream.URL + "/api.php/provide/vod/?apikey=SECRET"
	dir := serveTestConfig(t, api, "")
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FLYNIU_TOKEN", "")
	registry := newPlaybackRegistry(filepath.Join(dir, "registry.db"))
	createEmptyRegistry(t, dir)
	sink := newPlaybackEvents(registry, filepath.Join(dir, "hooks.yaml"), log.New(io.Discard, "", 0))
	defer sink.Close()
	stopObserver := sink.StartHealthObserver()
	defer stopObserver()

	client := cms.New(cms.Config{Key: "stub", API: api, Purpose: cms.PurposeBackground,
		Referer: "https://example.test/", Timeout: 2 * time.Second})
	if _, err := client.Search(context.Background(), "谷雨"); err == nil {
		t.Fatal("Search succeeded on a 403")
	}
	cfg := client.Config()
	cfg.Purpose = cms.PurposePlayback
	if _, err := cms.New(cfg).DetailByID(context.Background(), 171577); !errors.Is(err, cms.ErrEndpointsCoolingDown) {
		t.Fatalf("playback detail after background 403 = %v, want shared cooldown", err)
	}

	// The observer queue and SQLite open are asynchronous: poll with a generous
	// bound (a race-enabled/loaded suite can be slow; the assertion is arrival).
	observations := make(map[string]events.EndpointObservation)
	deadline := time.Now().Add(10 * time.Second)
	st, err := store.OpenReadOnly(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.OpenReadOnly: %v", err)
	}
	defer st.Close()
	for time.Now().Before(deadline) && len(observations) < 2 {
		rows, err := st.EventsSince(context.Background(), 0, 20)
		if err != nil {
			t.Fatalf("EventsSince: %v", err)
		}
		for _, row := range rows {
			if row.Topic == nil || *row.Topic != events.TopicSourceEndpoint || row.Payload == nil {
				continue
			}
			var parsed events.EndpointObservation
			if err := json.Unmarshal([]byte(*row.Payload), &parsed); err != nil {
				t.Fatalf("decode payload: %v", err)
			}
			observations[parsed.Action] = parsed
		}
		if len(observations) < 2 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	observed, ok := observations[string(cms.ActionRequest)]
	if !ok {
		t.Fatal("no source.endpoint request event recorded within 10s")
	}
	if observed.Site != "stub" || observed.Endpoint == "" || strings.Contains(observed.Endpoint, "http") {
		t.Errorf("observation = %+v, want site stub with a credential-free endpoint", observed)
	}
	if observed.Kind != string(cms.KindAccessDenied) || observed.Stage != string(cms.StageSearch) || observed.OK {
		t.Errorf("observation = %+v, want failed/search/access_denied", observed)
	}
	if observed.EntryEgress == "" || observed.EntryEgressProbeAt == nil ||
		*observed.EntryEgressProbeAt != observed.EgressProbeAt {
		t.Errorf("entry egress snapshot = %+v, want explicit per-key deadline", observed)
	}
	if strings.Contains(observed.Error, "SECRET") || strings.Contains(observed.Error, "apikey") {
		t.Errorf("observation error leaks the API key: %s", observed.Error)
	}
	if observed.At <= 0 {
		t.Errorf("observation at = %d, want a timestamp", observed.At)
	}
	skipped := observations[string(cms.ActionCooldown)]
	if observed.Purpose != string(cms.PurposeBackground) || skipped.Purpose != string(cms.PurposePlayback) ||
		skipped.Stage != string(cms.StageDetail) || skipped.NextProbeAt <= skipped.At ||
		skipped.NextProbeAt >= observed.NextProbeAt || skipped.CooldownScope != "egress" {
		t.Fatalf("source.endpoint rows = %+v, want background request and playback cooldown skip with first probe eligibility", observations)
	}
	stdout, stderr, err := runRoot(t, "status", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("rk status: %v\n%s", err, stderr)
	}
	var report statusReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode status JSON: %v\n%s", err, stdout)
	}
	endpoint := report.Sources.CMS[0].Endpoints[0]
	playback := endpoint.Purposes[string(cms.PurposePlayback)]
	background := endpoint.Purposes[string(cms.PurposeBackground)]
	if playback.Action != string(cms.ActionCooldown) || playback.NextProbeAt == nil || *playback.NextProbeAt != skipped.NextProbeAt ||
		background.Action != string(cms.ActionRequest) || background.NextProbeAt == nil || *background.NextProbeAt != observed.NextProbeAt {
		t.Fatalf("status endpoint = %+v, want both purposes with their actions and probe times", endpoint)
	}
}

func TestCMSStatusOrdersDelayedEndpointObserverSnapshots(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wd") == "query-failure" {
			w.WriteHeader(520)
		} else {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	t.Cleanup(upstream.Close)
	api := upstream.URL + "/api.php/provide/vod/"
	dir := serveTestConfig(t, api, "")
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FLYNIU_TOKEN", "")
	registry := newPlaybackRegistry(filepath.Join(dir, "registry.db"))
	createEmptyRegistry(t, dir)
	sink := newPlaybackEvents(registry, filepath.Join(dir, "hooks.yaml"), log.New(io.Discard, "", 0))
	defer sink.Close()

	older := make(chan struct{})
	releaseOlder := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseOlder) })
	previous := cms.SetHealthObserver(func(obs cms.EndpointObservation) {
		if obs.Kind == cms.KindUpstreamFailed {
			close(older)
			<-releaseOlder
		}
		sink.observe(obs)
	})
	defer cms.SetHealthObserver(previous)
	cfg := cms.Config{Key: "stub", API: api, Purpose: cms.PurposePlayback, Timeout: time.Second}
	client := cms.New(cfg)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = client.Search(context.Background(), "query-failure")
	}()
	select {
	case <-older:
	case <-time.After(5 * time.Second):
		t.Fatal("older observer was never reached")
	}
	if _, err := client.Search(context.Background(), "rate-limit"); err == nil {
		t.Fatal("429 succeeded")
	}
	release.Do(func() { close(releaseOlder) })
	<-done
	sink.Close()

	stdout, stderr, err := runRoot(t, "status", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("rk status: %v\n%s", err, stderr)
	}
	var report statusReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatal(err)
	}
	endpoint := report.Sources.CMS[0].Endpoints[0]
	for _, view := range []statusEndpointView{endpoint.statusEndpointView, endpoint.Purposes[string(cms.PurposePlayback)]} {
		if !view.Cooling || view.Kind != string(cms.KindRateLimited) || view.NextProbeAt == nil ||
			*view.NextProbeAt <= time.Now().Unix() {
			t.Fatalf("status view = %+v, want newer 429 and its future probe deadline", view)
		}
	}
}

func TestCMSStatusShowsConfiguredEntryCooldownAfterRedirect(t *testing.T) {
	var rejectAlias bool
	var rejectMu sync.RWMutex
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":1,"msg":"ok","list":[{"vod_id":1,"vod_name":"x","vod_play_url":"E$https://media.example/e.m3u8"}]}`)
	}))
	t.Cleanup(target.Close)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rejectMu.RLock()
		reject := rejectAlias
		rejectMu.RUnlock()
		if reject {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		http.Redirect(w, r, target.URL+"?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(alias.Close)
	api := alias.URL + "/api"
	dir := serveTestConfig(t, api, "")
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FLYNIU_TOKEN", "")
	registry := newPlaybackRegistry(filepath.Join(dir, "registry.db"))
	createEmptyRegistry(t, dir)
	sink := newPlaybackEvents(registry, filepath.Join(dir, "hooks.yaml"), log.New(io.Discard, "", 0))
	defer sink.Close()
	previous := cms.SetHealthObserver(sink.observe)
	defer cms.SetHealthObserver(previous)
	playback := cms.New(cms.Config{Key: "stub", API: api, Purpose: cms.PurposePlayback, Timeout: time.Second})
	background := cms.New(cms.Config{Key: "stub", API: api, Purpose: cms.PurposeBackground, Timeout: time.Second})
	if _, err := playback.Search(context.Background(), "redirected playback"); err != nil {
		t.Fatalf("initial redirected playback = %v", err)
	}
	rejectMu.Lock()
	rejectAlias = true
	rejectMu.Unlock()
	if _, err := background.Search(context.Background(), "entry 429"); err == nil {
		t.Fatal("background entry 429 succeeded")
	}
	sink.Close()
	stdout, stderr, err := runRoot(t, "status", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("rk status: %v\n%s", err, stderr)
	}
	var report statusReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	endpoint := report.Sources.CMS[0].Endpoints[0]
	view := endpoint.Purposes[string(cms.PurposeBackground)]
	if !endpoint.Cooling || !view.Cooling || view.NextProbeAt == nil || *view.NextProbeAt <= time.Now().Unix() {
		t.Fatalf("status endpoint = %+v, want show entry gate's active 429", endpoint)
	}
}

// blockingPersister is the "store is locked" simulation: AppendEvent blocks
// until release, so any synchronous caller would be delayed.
type blockingPersister struct {
	release chan struct{}
	mu      sync.Mutex
	topics  []string
	closed  bool
}

func (p *blockingPersister) AppendEvent(_ context.Context, topic string, _ any) error {
	<-p.release
	p.mu.Lock()
	defer p.mu.Unlock()
	p.topics = append(p.topics, topic)
	return nil
}

func (p *blockingPersister) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
}

func (p *blockingPersister) delivered() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.topics...)
}

// TestPlaybackEventsAppendDoesNotWaitForTheStore pins the serve sink's async
// boundary: enqueueing returns immediately while the persister is blocked, and
// the events are delivered once it is released.
func TestPlaybackEventsAppendDoesNotWaitForTheStore(t *testing.T) {
	fake := &blockingPersister{release: make(chan struct{})}
	sink := newPlaybackEventsWithPersister(fake, log.New(io.Discard, "", 0))
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(fake.release) }) }
	t.Cleanup(func() {
		release()
		sink.Close()
	})

	started := time.Now()
	if err := sink.AppendEvent(context.Background(), events.TopicPlayFailed, map[string]int{"n": 1}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	sink.observe(cms.EndpointObservation{Site: "stub", Token: "abc12345", Stage: cms.StageSearch,
		Kind: cms.KindAccessDenied, Cooling: true, CoolingUntil: time.Now().Add(time.Minute)})
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Errorf("enqueue took %s with a blocked store, want an immediate enqueue", elapsed)
	}
	if got := fake.delivered(); len(got) != 0 {
		t.Fatalf("delivered %v while the store was blocked", got)
	}

	release()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(fake.delivered()) < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	got := fake.delivered()
	if len(got) != 2 {
		t.Fatalf("delivered %v, want play.failed + source.endpoint", got)
	}
	if got[0] != events.TopicPlayFailed || got[1] != events.TopicSourceEndpoint {
		t.Errorf("delivered topics = %v, want play.failed then source.endpoint", got)
	}
}

// TestObserveLogsEnqueueFailure covers the swallow site: when the enqueue
// boundary itself refuses the observation (no emitter wired), observe must log
// the loss instead of dropping it silently.
func TestObserveLogsEnqueueFailure(t *testing.T) {
	var buf strings.Builder
	logger := log.New(&buf, "", 0)
	p := &playbackEvents{
		AsyncSink: events.NewAsyncSink(nil, events.AsyncConfig{Logger: logger}),
		logger:    logger,
	}
	t.Cleanup(p.Close)

	p.observe(cms.EndpointObservation{Site: "stub", Token: "tok-1", Stage: cms.StageSearch, Kind: cms.KindAccessDenied})

	line := buf.String()
	if !strings.HasPrefix(line, "warn: rk serve: cannot queue endpoint observation") || !strings.Contains(line, "site=stub") || !strings.Contains(line, "endpoint=tok-1") {
		t.Errorf("log = %q, want the enqueue failure logged with site/endpoint", line)
	}
}
