package main

// Acceptance tests for `rk artifact verify`.
//
// Everything runs in t.TempDir() with httptest servers: no real CMS, no NAS, no
// Docker, and no production registry. The "playable" artifact points at
// http://rk.test:7570 (a non-loopback host), and the test installs a dialer that
// routes those requests to the local httptest server — the loopback failure
// class stays a real verdict instead of a test-only bypass.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// artifactVerifyFixture is one throwaway data directory plus a probe server.
type artifactVerifyFixture struct {
	dir       string
	mediaRoot string
	dbPath    string
	server    *httptest.Server
	// st is one long-lived handle so seeding 20 artifacts does not open (and
	// migrate) the registry 20 times; SQLite in WAL mode handles the CLI's
	// second connection fine.
	st *store.Store
}

func newArtifactVerifyFixture(t *testing.T) *artifactVerifyFixture {
	t.Helper()
	fixture := &artifactVerifyFixture{dir: t.TempDir()}
	fixture.mediaRoot = filepath.Join(fixture.dir, "media")
	if err := os.MkdirAll(fixture.mediaRoot, 0o755); err != nil {
		t.Fatalf("mkdir media root: %v", err)
	}
	files := map[string]string{
		"sources.yaml": fmt.Sprintf(`cms:
  - key: test
    name: 测试站
    api: https://cms.invalid/api.php/provide/vod/
    referer: https://cms.invalid/
    alive: true
  - key: retired
    name: 已下线
    api: https://retired.invalid/api.php/provide/vod/
    alive: false
fntv:
  base: http://127.0.0.1:1
  token: ""
  media_root: %s
`, fixture.mediaRoot),
		"rules.yaml": `match:
  auto_accept_score: 0.85
routing: []
`,
		"corrections.yaml": "corrections: []\n",
		"hooks.yaml":       "hooks: {}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(fixture.dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	fixture.dbPath = filepath.Join(fixture.dir, "registry.db")
	registryStore, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { registryStore.Close() })
	fixture.st = registryStore
	return fixture
}

// startProbeServer starts the fake /hls server and routes every probe to it.
func (f *artifactVerifyFixture) startProbeServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	f.server = httptest.NewServer(handler)
	t.Cleanup(f.server.Close)
	installProbeRedirect(t, f.server.Listener.Addr().String())
}

// installProbeRedirect makes every probe dial the local httptest server, no
// matter which host the strm names. Production never installs this.
func installProbeRedirect(t *testing.T, addr string) {
	t.Helper()
	original := newArtifactProbeClient
	newArtifactProbeClient = func(timeout time.Duration) *http.Client {
		return &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var dialer net.Dialer
					return dialer.DialContext(ctx, network, addr)
				},
			},
		}
	}
	t.Cleanup(func() { newArtifactProbeClient = original })
}

// writeArtifact writes the strm file and its artifact row.
func (f *artifactVerifyFixture) writeArtifact(t *testing.T, tmdbID int64, name, kind, content string, writtenAt *int64) string {
	t.Helper()
	path := filepath.Join(f.mediaRoot, "tv", fmt.Sprintf("%s (2026)", name), name+" S01E01."+kind)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write strm: %v", err)
	}
	f.writeArtifactRow(t, tmdbID, name, kind, path, writtenAt, nil)
	return path
}

// writeArtifactRow writes only the registry row (the file may not exist).
func (f *artifactVerifyFixture) writeArtifactRow(t *testing.T, tmdbID int64, name, kind, path string, writtenAt, verifiedAt *int64) string {
	t.Helper()
	registryStore := f.st
	if writtenAt == nil {
		now := time.Now().Unix()
		writtenAt = &now
	}
	kindCopy := kind
	var season, episode *int
	if kind == "strm" {
		season, episode = registryIntPtr(1), registryIntPtr(1)
	}
	if err := registryStore.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID:     &tmdbID,
		Season:     season,
		Episode:    episode,
		Path:       &path,
		Kind:       &kindCopy,
		WrittenAt:  writtenAt,
		VerifiedAt: verifiedAt,
	}); err != nil {
		t.Fatalf("WriteArtifact(%s): %v", name, err)
	}
	return path
}

// artifacts reads every artifact row back.
func (f *artifactVerifyFixture) artifacts(t *testing.T) []registry.Artifact {
	t.Helper()
	registryStore := f.st
	artifacts, err := registryStore.ListArtifacts(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	return artifacts
}

// eventPayloads returns the payloads of one topic, decoded.
func (f *artifactVerifyFixture) eventPayloads(t *testing.T, topic string) []map[string]any {
	t.Helper()
	registryStore := f.st
	events, err := registryStore.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	var payloads []map[string]any
	for _, event := range events {
		if event.Topic == nil || *event.Topic != topic {
			continue
		}
		if event.Payload == nil {
			t.Fatalf("%s event has no payload", topic)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(*event.Payload), &payload); err != nil {
			t.Fatalf("decode %s payload %q: %v", topic, *event.Payload, err)
		}
		payloads = append(payloads, payload)
	}
	return payloads
}

// playlistServer is the fake /hls: it distinguishes the cases the tests need by
// query parameter and records every request it saw.
type playlistServer struct {
	mu       sync.Mutex
	requests []string
	delay    time.Duration
	inFlight int32
	peak     int32
}

// handler serves one playlist per shape. vod=404 → 404, vod=500 → 500,
// vod=9 → HTML with 200 (a valid legacy address answering the wrong body),
// anything else → a valid playlist.
func (p *playlistServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.requests = append(p.requests, r.URL.RawQuery)
		p.mu.Unlock()

		current := atomic.AddInt32(&p.inFlight, 1)
		defer atomic.AddInt32(&p.inFlight, -1)
		for {
			peak := atomic.LoadInt32(&p.peak)
			if current <= peak || atomic.CompareAndSwapInt32(&p.peak, peak, current) {
				break
			}
		}

		if p.delay > 0 {
			select {
			case <-time.After(p.delay):
			case <-r.Context().Done():
				return
			}
		}

		switch r.URL.Query().Get("probe") {
		case "9":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><body>not a playlist</body></html>")
			return
		case "404":
			http.Error(w, "gone", http.StatusNotFound)
			return
		case "500":
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		case "html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><body>not a playlist</body></html>")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n")
	}
}

func (p *playlistServer) sawVOD(vod string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, query := range p.requests {
		if strings.Contains(query, "probe="+vod) {
			return true
		}
	}
	return false
}

func decodeArtifactVerifyReport(t *testing.T, output string) artifactVerifyReport {
	t.Helper()
	var report artifactVerifyReport
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatalf("decode artifact verify JSON: %v\noutput:\n%s", err, output)
	}
	return report
}

// TestArtifactVerifyClassifiesTheFourFailures: four
// artifacts (playable / loopback / unknown site / 404), and only the playable
// one ends with a verified_at; each failure lands in its own class, and every
// failure leaves an artifact.verify_failed event that names the path and class.
func TestArtifactVerifyClassifiesTheFourFailures(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &playlistServer{}
	fixture.startProbeServer(t, probe.handler())

	playable := fixture.writeArtifact(t, 100, "能播", "strm",
		fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=1\n", 100), nil)

	loopback := fixture.writeArtifact(t, 101, "回环", "strm",
		fmt.Sprintf("http://127.0.0.1:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=2\n", 101), nil)
	unknownSite := fixture.writeArtifact(t, 102, "服务故障", "strm",
		fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=500\n", 102), nil)
	gone := fixture.writeArtifact(t, 103, "没了", "strm",
		fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=404\n", 103), nil)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--apply")
	if err != nil {
		t.Fatalf("rk artifact verify --apply: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)

	if report.DryRun {
		t.Error("dry_run = true, want false for --apply")
	}
	if report.Total != 4 || report.Verified != 1 || report.Failed != 3 || report.Skipped != 0 {
		t.Fatalf("counts total/verified/failed/skipped = %d/%d/%d/%d, want 4/1/3/0",
			report.Total, report.Verified, report.Failed, report.Skipped)
	}
	if report.VerifiedPct != 25 {
		t.Errorf("verified_pct = %v, want 25", report.VerifiedPct)
	}
	if report.Failures.Loopback != 1 || report.Failures.HTTP4xx != 1 || report.Failures.HTTP5xx != 1 || report.Failures.BadManifest != 0 {
		t.Errorf("failures = %+v, want loopback=1 http_4xx=1 and the rest 0", report.Failures)
	}

	byPath := map[string]artifactVerifyItem{}
	for _, item := range report.Items {
		byPath[item.Path] = item
	}
	for path, want := range map[string]string{
		playable:    "",
		loopback:    artifactVerifyLoopback,
		unknownSite: artifactVerifyHTTP5xx,
		gone:        artifactVerifyHTTP4xx,
	} {
		item, ok := byPath[path]
		if !ok {
			t.Fatalf("artifact %s missing from the report", path)
		}
		if item.Failure != want {
			t.Errorf("%s failure = %q, want %q (%s)", path, item.Failure, want, item.Detail)
		}
	}

	// Only the playable artifact may carry verified_at, and it must be fresh.
	now := time.Now().Unix()
	for _, artifact := range fixture.artifacts(t) {
		path := ""
		if artifact.Path != nil {
			path = *artifact.Path
		}
		switch path {
		case playable:
			if artifact.VerifiedAt == nil {
				t.Fatalf("playable %s has verified_at NULL, want a fresh timestamp", path)
			}
			if *artifact.VerifiedAt < now-60 || *artifact.VerifiedAt > now+60 {
				t.Errorf("playable verified_at = %d, want ~now (%d)", *artifact.VerifiedAt, now)
			}
		default:
			if artifact.VerifiedAt != nil {
				t.Errorf("%s verified_at = %d, want it left untouched (NULL)", path, *artifact.VerifiedAt)
			}
		}
	}

	// Acceptance item 5: one event per failure, naming the path and the class.
	payloads := fixture.eventPayloads(t, "artifact.verify_failed")
	if len(payloads) != 3 {
		t.Fatalf("artifact.verify_failed events = %d, want 3", len(payloads))
	}
	seen := map[string]string{}
	for _, payload := range payloads {
		path, _ := payload["path"].(string)
		class, _ := payload["failure"].(string)
		if path == "" || class == "" {
			t.Fatalf("payload %v does not name both path and failure class", payload)
		}
		seen[path] = class
	}
	for path, want := range map[string]string{
		loopback:    artifactVerifyLoopback,
		unknownSite: artifactVerifyHTTP5xx,
		gone:        artifactVerifyHTTP4xx,
	} {
		if seen[path] != want {
			t.Errorf("event class for %s = %q, want %q", path, seen[path], want)
		}
	}

	// The loopback and unknown-site rows are decided locally: they must never
	// reach the network at all.
	if probe.sawVOD("2") {
		t.Error("the loopback artifact was probed over the network; it must be classified locally")
	}
	if probe.sawVOD("3") {
		t.Error("the unknown-site artifact was probed over the network; it must be classified locally")
	}
}

// TestArtifactVerifyDryRunChangesNothing: the default mode
// writes no verified_at and no event, and --apply afterwards writes only the
// artifact that actually passed.
func TestArtifactVerifyDryRunChangesNothing(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &playlistServer{}
	fixture.startProbeServer(t, probe.handler())

	old := time.Now().Unix() - 30*24*60*60
	playable := fixture.writeArtifact(t, 200, "能播", "strm",
		fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=1\n", 200), nil)

	// A row whose file is gone: the pass cannot read a URL, so it is unreadable
	// and its 30-day-old verified_at must survive the run untouched.
	missing := fixture.writeArtifactRow(t, 201, "旧验证", "strm",
		filepath.Join(fixture.mediaRoot, "tv", "旧验证 (2026)", "旧验证 S01E01.strm"), nil, &old)
	loopback := fixture.writeArtifact(t, 202, "回环", "strm",
		fmt.Sprintf("http://localhost:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=2\n", 202), nil)

	before := map[string]*int64{}
	for _, artifact := range fixture.artifacts(t) {
		before[*artifact.Path] = artifact.VerifiedAt
	}

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify")
	if err != nil {
		t.Fatalf("rk artifact verify (dry-run): %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if !report.DryRun {
		t.Error("dry_run = false, want true without --apply")
	}
	if report.Verified != 1 || report.Failed != 2 || report.Skipped != 0 {
		t.Fatalf("dry-run verified/failed/skipped = %d/%d/%d, want 1/2/0 (loopback + unreadable fail; nothing is skipped)",
			report.Verified, report.Failed, report.Skipped)
	}

	for _, artifact := range fixture.artifacts(t) {
		after := artifact.VerifiedAt
		want := before[*artifact.Path]
		switch {
		case want == nil && after != nil:
			t.Fatalf("dry-run wrote verified_at=%d for %s", *after, *artifact.Path)
		case want != nil && after == nil:
			t.Fatalf("dry-run cleared verified_at for %s", *artifact.Path)
		case want != nil && *want != *after:
			t.Fatalf("dry-run changed verified_at for %s: %d -> %d", *artifact.Path, *want, *after)
		}
	}
	if events := fixture.eventPayloads(t, "artifact.verify_failed"); len(events) != 0 {
		t.Fatalf("dry-run wrote %d artifact.verify_failed events, want 0", len(events))
	}

	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--apply")
	if err != nil {
		t.Fatalf("rk artifact verify --apply: %v\n%s", err, out)
	}
	report = decodeArtifactVerifyReport(t, out)
	if report.DryRun || report.Verified != 1 || report.Failed != 2 {
		t.Fatalf("apply report = dry_run=%t verified=%d failed=%d, want false/1/2",
			report.DryRun, report.Verified, report.Failed)
	}
	for _, artifact := range fixture.artifacts(t) {
		switch *artifact.Path {
		case playable:
			if artifact.VerifiedAt == nil {
				t.Errorf("apply did not write verified_at for %s", playable)
			}
		case missing:
			if artifact.VerifiedAt == nil || *artifact.VerifiedAt != old {
				t.Errorf("the unreadable row's verified_at changed: %v, want %d", artifact.VerifiedAt, old)
			}
		case loopback:
			if artifact.VerifiedAt != nil {
				t.Errorf("the loopback row got verified_at=%d, want NULL", *artifact.VerifiedAt)
			}
		}
	}
	events := fixture.eventPayloads(t, "artifact.verify_failed")
	if len(events) != 2 {
		t.Fatalf("apply wrote %d artifact.verify_failed events, want 2 (loopback + unreadable)", len(events))
	}
	// The unreadable row was verified 30 days ago: the event must record that it
	// used to play, which is a regression rather than a source that never worked.
	sawPrevious := false
	for _, payload := range events {
		if payload["path"] != missing {
			continue
		}
		if got, ok := payload["previous_verified_at"].(float64); ok && int64(got) == old {
			sawPrevious = true
		}
	}
	if !sawPrevious {
		t.Errorf("the previously verified row's event does not carry previous_verified_at=%d: %v", old, events)
	}

	// The strm file and the path column are never touched.
	content, readErr := os.ReadFile(playable)
	if readErr != nil {
		t.Fatalf("read strm after apply: %v", readErr)
	}
	if string(content) != "http://rk.test:7570/hls?tmdb=200&type=tv&season=1&ep=1&probe=1\n" {
		t.Errorf("strm content changed: %q", string(content))
	}
}

// TestArtifactVerifyJSONCarriesEveryCount: --json must let
// a consumer compute the verified percentage without knowing anything else.
func TestArtifactVerifyJSONCarriesEveryCount(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &playlistServer{}
	fixture.startProbeServer(t, probe.handler())

	fixture.writeArtifact(t, 300, "能播", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=1", 300), nil)

	fixture.writeArtifact(t, 301, "回环", "strm", fmt.Sprintf("http://[::1]:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=2", 301), nil)
	fixture.writeArtifact(t, 302, "掉站", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=404", 302), nil)
	fixture.writeArtifact(t, 303, "5xx", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=500", 303), nil)
	// A valid legacy address whose endpoint answers 200 with HTML: the manifest is
	// bad, which is a verdict about the artifact (not an unknown URL shape).
	fixture.writeArtifact(t, 304, "html", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=9", 304), nil)
	fixture.writeArtifact(t, 305, "落盘", "mp4", "binary", nil)
	stale := time.Now().Unix() - 10*24*60*60
	fixture.writeArtifactRow(t, 306, "缺文件", "strm",
		filepath.Join(fixture.mediaRoot, "tv", "缺文件 (2026)", "缺文件 S01E01.strm"), &stale, nil)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify")
	if err != nil {
		t.Fatalf("rk artifact verify --json: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)

	if report.Total != 7 || report.Verified != 1 || report.Failed != 5 || report.Skipped != 1 {
		t.Fatalf("total/verified/failed/skipped = %d/%d/%d/%d, want 7/1/5/1",
			report.Total, report.Verified, report.Failed, report.Skipped)
	}
	if report.Failures.Loopback != 1 || report.Failures.HTTP4xx != 1 || report.Failures.HTTP5xx != 1 ||
		report.Failures.BadManifest != 1 || report.Failures.Unreadable != 1 {
		t.Errorf("failures = %+v, want loopback=1 http_5xx=1 bad_manifest=1 unreadable=1", report.Failures)
	}
	if got, want := report.VerifiedPct, 100.0/6.0; got != want {
		t.Errorf("verified_pct = %v, want %v (1 of 6 L1-eligible rows)", got, want)
	}
	// written_at for the six fresh rows keeps them out of the TTL window; the
	// file-less row was written 10 days ago, so it is the only stale one.
	if report.Stale != 1 {
		t.Errorf("stale = %d, want 1", report.Stale)
	}
	if report.NeverVerified != 7 {
		t.Errorf("never_verified = %d, want 7", report.NeverVerified)
	}
	// The dry-run projection: only the playable row would become verified, so
	// the stale count does not move.
	if report.StaleAfter != 1 {
		t.Errorf("stale_after = %d, want 1 (only one row would be verified)", report.StaleAfter)
	}
	if report.TTLDays != 7 {
		t.Errorf("ttl_days = %d, want the default 7", report.TTLDays)
	}
	if report.Concurrency != 4 {
		t.Errorf("concurrency = %d, want the default 4", report.Concurrency)
	}
	if report.TimeoutMS != defaultArtifactVerifyTimeout.Milliseconds() {
		t.Errorf("timeout_ms = %d, want %d", report.TimeoutMS, defaultArtifactVerifyTimeout.Milliseconds())
	}

	// The four required classes must be fixed keys, zero or not, so a consumer
	// can read them without guessing.
	for _, key := range []string{`"loopback":`, `"http_4xx":`, `"http_5xx":`, `"bad_manifest":`} {
		if !strings.Contains(out, key) {
			t.Errorf("--json output is missing the %s key", key)
		}
	}
	for _, key := range []string{`"total":`, `"verified":`, `"failed":`, `"stale":`, `"never_verified":`, `"stale_after":`, `"verified_pct":`} {
		if !strings.Contains(out, key) {
			t.Errorf("--json output is missing the %s key", key)
		}
	}
}

// TestArtifactVerifyBoundsConcurrencyAndTimeout: 20 slow
// answers cannot take 20 × delay, and a per-probe timeout keeps one dead
// address from holding the pass.
func TestArtifactVerifyBoundsConcurrencyAndTimeout(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &playlistServer{delay: 120 * time.Millisecond}
	fixture.startProbeServer(t, probe.handler())

	for i := 1; i <= 20; i++ {
		fixture.writeArtifact(t, int64(400+i), fmt.Sprintf("慢剧%d", i), "strm",
			fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=%d", 400+i, 1000+i), nil)
	}

	started := time.Now()
	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--concurrency", "4", "--apply")
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("rk artifact verify (slow): %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if report.Verified != 20 {
		t.Fatalf("verified = %d, want 20 (%+v)", report.Verified, report.Failures)
	}
	// Serial would be 20 × 120ms = 2.4s; four at a time is ~600ms. 2s is a
	// generous ceiling that still fails if the cap is ignored.
	if elapsed > 2*time.Second {
		t.Errorf("20 probes with concurrency=4 took %s, want well under 2s", elapsed)
	}
	if peak := atomic.LoadInt32(&probe.peak); peak > 4 {
		t.Errorf("peak in-flight probes = %d, want <= 4", peak)
	}
	if peak := atomic.LoadInt32(&probe.peak); peak < 2 {
		t.Errorf("peak in-flight probes = %d; the pass does not appear to run probes in parallel", peak)
	}

	// A per-probe timeout turns a hung CMS into a classified failure instead of
	// a pass that never ends.
	timeoutFixture := newArtifactVerifyFixture(t)
	slow := &playlistServer{delay: 30 * time.Second}
	timeoutFixture.startProbeServer(t, slow.handler())
	for i := 1; i <= 4; i++ {
		timeoutFixture.writeArtifact(t, int64(500+i), fmt.Sprintf("卡住%d", i), "strm",
			probeStrm(int64(500+i), 2000+i), nil)
	}
	started = time.Now()
	out, err = runCLI(t, "--config", timeoutFixture.dir, "--json", "artifact", "verify",
		"--concurrency", "4", "--timeout", "150ms")
	elapsed = time.Since(started)
	if err != nil {
		t.Fatalf("rk artifact verify (timeout): %v\n%s", err, out)
	}
	report = decodeArtifactVerifyReport(t, out)
	if elapsed > 3*time.Second {
		t.Errorf("--timeout 150ms over 4 artifacts took %s, want under 3s", elapsed)
	}
	if report.Verified != 0 || report.Failures.Timeout != 4 {
		t.Fatalf("verified=%d timeout=%d, want 0/4 (%+v)", report.Verified, report.Failures.Timeout, report.Failures)
	}
}

// TestArtifactVerifyFiltersAndKind covers --kind/--title/--limit and the mp4
// skip: a filter must not turn an mp4 into a failure, and --limit must cap the
// selected rows.
func TestArtifactVerifyFiltersAndKind(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &playlistServer{}
	fixture.startProbeServer(t, probe.handler())

	fixture.writeArtifact(t, 600, "甲", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=1", 600), nil)

	fixture.writeArtifact(t, 600, "乙", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=2", 600), nil)

	fixture.writeArtifact(t, 700, "丙", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=3", 700), nil)

	fixture.writeArtifact(t, 700, "电影", "mp4", "binary", nil)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--title", "600")
	if err != nil {
		t.Fatalf("rk artifact verify --title: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if report.Total != 2 || report.Verified != 2 {
		t.Errorf("--title 600: total/verified = %d/%d, want 2/2", report.Total, report.Verified)
	}

	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--limit", "3")
	if err != nil {
		t.Fatalf("rk artifact verify --limit: %v\n%s", err, out)
	}
	report = decodeArtifactVerifyReport(t, out)
	if report.Total != 3 {
		t.Errorf("--limit 3: total = %d, want 3", report.Total)
	}

	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--kind", "mp4")
	if err != nil {
		t.Fatalf("rk artifact verify --kind mp4: %v\n%s", err, out)
	}
	report = decodeArtifactVerifyReport(t, out)
	if report.Total != 1 || report.Skipped != 1 || report.Failed != 0 || report.Verified != 0 {
		t.Errorf("--kind mp4: total/skipped/failed/verified = %d/%d/%d/%d, want 1/1/0/0",
			report.Total, report.Skipped, report.Failed, report.Verified)
	}
	if report.VerifiedPct != 0 {
		t.Errorf("--kind mp4: verified_pct = %v, want 0 (no L1-eligible row)", report.VerifiedPct)
	}
}

// TestArtifactVerifyRejectsContradictoryFlags pins the flag contract shared with
// `rk doctor`: dry-run is the default and --apply is the only writer.
func TestArtifactVerifyRejectsContradictoryFlags(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	fixture.writeArtifact(t, 800, "能播", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=1", 800), nil)

	if _, err := runCLI(t, "--config", fixture.dir, "artifact", "verify", "--apply", "--dry-run"); err == nil {
		t.Fatal("--apply --dry-run was accepted, want an error")
	}
	if _, err := runCLI(t, "--config", fixture.dir, "artifact", "verify", "--dry-run=false"); err == nil {
		t.Fatal("--dry-run=false without --apply was accepted, want an error")
	}
	if _, err := runCLI(t, "--config", fixture.dir, "artifact", "verify", "--timeout", "0"); err == nil {
		t.Fatal("--timeout 0 was accepted, want an error")
	}
}

// TestDoctorPointsAtTheReverifyCommand: `rk doctor` reports the never_verified
// count, and the whole point is that the operator has a next step. The
// pointer must reach the human report.
func TestDoctorPointsAtTheReverifyCommand(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	fixture.writeArtifact(t, 950, "能播", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=1", 950), nil)

	out, err := runCLI(t, "--config", fixture.dir, "doctor")
	if err != nil {
		t.Fatalf("rk doctor: %v\n%s", err, out)
	}
	if !strings.Contains(out, "never_verified=1") {
		t.Fatalf("doctor did not report the never-verified count:\n%s", out)
	}
	if !strings.Contains(out, "rk artifact verify") {
		t.Errorf("doctor does not point at the re-verify command:\n%s", out)
	}
}

// TestArtifactVerifyHandlesProductionShapeLocally builds the production row
// count (764 strm artifacts, the number production measured) so the cost model
// rests on a real run instead of a guess: the rows whose verdict needs no network
// are classified at file-read speed, and only the loopback/unknown-site survivors
// would pay the ~1.7s CMS round trip.
func TestArtifactVerifyHandlesProductionShapeLocally(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	for i := 1; i <= 764; i++ {
		fixture.writeArtifact(t, int64(10_000+i), fmt.Sprintf("量产%03d", i), "strm",
			fmt.Sprintf("http://127.0.0.1:7570/hls?tmdb=%d&type=tv&season=1&ep=1", 10_000+i), nil)
	}

	started := time.Now()
	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify")
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("rk artifact verify (764 rows): %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if report.Total != 764 || report.Failures.Loopback != 764 || report.Verified != 0 {
		t.Fatalf("total/loopback/verified = %d/%d/%d, want 764/764/0",
			report.Total, report.Failures.Loopback, report.Verified)
	}
	t.Logf("764-row dry-run over loopback artifacts (no network): %s", elapsed.Round(time.Millisecond))
	// A generous ceiling: the point is "linear and cheap", not a benchmark.
	if elapsed > 20*time.Second {
		t.Errorf("764 local verdicts took %s, want well under 20s", elapsed)
	}
}

// TestArtifactVerifyHumanOutputHasSummary: the greppable last line, so a shell
// script can read the verified percentage without a JSON decoder.
func TestArtifactVerifyHumanOutputHasSummary(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &playlistServer{}
	fixture.startProbeServer(t, probe.handler())
	fixture.writeArtifact(t, 900, "能播", "strm", fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=1", 900), nil)

	fixture.writeArtifact(t, 901, "回环", "strm", fmt.Sprintf("http://127.0.0.1:7570/hls?tmdb=%d&type=tv&season=1&ep=1&probe=2", 901), nil)

	out, err := runCLI(t, "--config", fixture.dir, "artifact", "verify")
	if err != nil {
		t.Fatalf("rk artifact verify: %v\n%s", err, out)
	}
	t.Logf("rk artifact verify (dry-run):\n%s", out)
	if !strings.HasPrefix(out, "depth=manifest (playlist only, probe only, no full playback check)") || !strings.Contains(out, "dry-run: nothing written") || strings.Contains(out, "tmdb=900") || strings.Count(out, "artifact=") != 1 {
		t.Errorf("unexpected dry-run report:\n%s", out)
	}
	if !strings.Contains(out, "checked=2 verified=1 failed=1 skipped=0 verified_pct=50.0") {
		t.Errorf("summary line missing from:\n%s", out)
	}
	if !strings.Contains(out, "class=loopback") {
		t.Errorf("the loopback item does not name its class:\n%s", out)
	}
	for _, flag := range []string{"-v", "--verbose"} {
		verbose, err := runCLI(t, "--config", fixture.dir, "artifact", "verify", flag)
		if err != nil || !strings.Contains(verbose, stableStrmFor(900, 1, 1)) || strings.Count(verbose, "artifact=") != 2 || strings.Contains(verbose, "probe=") {
			t.Fatalf("%s: %v\n%s", flag, err, verbose)
		}
	}
}

func TestArtifactVerifyReportsActualWrites(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &strmServer{}
	fixture.startProbeServer(t, probe.handler())
	fixture.writeArtifact(t, 300, "有片", "strm", probeStrm(300, 21)+"&segment=ok", nil)
	fixture.writeArtifact(t, 301, "假片", "strm", probeStrm(301, 22)+"&segment=jpeg", nil)
	fixture.writeArtifact(t, 302, "下载", "mp4", "", nil)
	args := []string{"--config", fixture.dir, "artifact", "verify", "--depth", "first-segment", "--apply"}
	out, err := runCLI(t, args...)
	if err != nil || !strings.Contains(out, "verified_at writes=1, artifact.verify_failed events=1") {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	db, err := sql.Open("sqlite", fixture.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
        CREATE TRIGGER block_update BEFORE UPDATE OF verified_at ON artifact BEGIN SELECT RAISE(ABORT, 'blocked'); END;
        CREATE TRIGGER block_event BEFORE INSERT ON event BEGIN SELECT RAISE(ABORT, 'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, args...)
	var reported reportedError
	if !errors.As(err, &reported) || usageFailure(err) {
		t.Fatalf("blocked writes must report a runtime failure: %v", err)
	}
	for _, want := range []string{"verified=1 failed=1 skipped=1", "first segment sample, probe only, no full playback check", "verified_at writes=0", "artifact.verify_failed events=0", "class=not_media", "skip=kind", "writing verified_at failed", "cannot record failure event"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

// seedCoordinatesAt rewrites one artifact row's season/episode (fixture setup only;
// the store has no coordinate-update API, so the row is deleted and re-written,
// which gives it a new id — tests that assert cursor ids seed per row in order).
func (f *artifactVerifyFixture) seedCoordinatesAt(t *testing.T, path string, season, episode int) error {
	t.Helper()
	rows, err := f.st.ListArtifactsByPath(context.Background(), path)
	if err != nil || len(rows) == 0 {
		return fmt.Errorf("artifact row for %s not found: %v", path, err)
	}
	current := rows[0]
	if _, err := f.st.DeleteArtifactChecked(context.Background(), current); err != nil {
		return fmt.Errorf("delete artifact %d: %v", current.ID, err)
	}
	seasonCopy, episodeCopy := season, episode
	return f.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID:    current.TMDBID,
		Path:      current.Path,
		Kind:      current.Kind,
		WrittenAt: current.WrittenAt,
		Season:    &seasonCopy,
		Episode:   &episodeCopy,
	})
}

func TestArtifactVerifyTitleFirstSegment(t *testing.T) {
	f := newArtifactVerifyFixture(t)
	server := &p2Server{}
	f.startProbeServer(t, server.handler())
	env := checkEnv{st: f.st}
	env.addTitle(t, 101, "指定作品")
	env.addTitle(t, 102, "其他作品")
	selected := f.writeArtifact(t, 101, "甲", "strm", stableStrm(101, 1, 1), nil)
	other := f.writeArtifact(t, 102, "乙", "strm", stableStrm(102, 1, 1), nil)
	args := []string{"--config", f.dir, "--json", "artifact", "verify", "--depth", "first-segment", "--title"}
	out, err := runCLI(t, append(args, "指定作品", "--apply")...)
	if err != nil {
		t.Fatalf("%s %v", out, err)
	}
	r := decodeArtifactVerifyReport(t, out)
	if r.TitleID != 101 || r.Total != 1 || r.Verified != 1 || f.artifactVerifiedAt(t, selected) == nil || f.artifactVerifiedAt(t, other) != nil {
		t.Fatalf("%s", out)
	}
	out, err = runCLI(t, append(args, "0")...)
	if err != nil || decodeArtifactVerifyReport(t, out).Total != 2 {
		t.Fatalf("%s %v", out, err)
	}
}

func TestArtifactVerifySafeCoordinates(t *testing.T) {
	f := newArtifactVerifyFixture(t)
	for i, tc := range []struct{ raw, want string }{
		{"http://USER:PASS@127.0.0.1/hls?tmdb=1&type=tv&season=1&ep=2&sig=SECRET&ep=HIDDEN#FRAGMENT", "http://127.0.0.1/hls?tmdb=1&type=tv&season=1&ep=2"},
		{"https://USER:PASS@localhost/hls?tmdb=2&type=movie&extra=SECRET#FRAGMENT", "https://localhost/hls?tmdb=2&type=movie"},
		{"https://USER:PASS@cdn.invalid/stream.m3u8?tmdb=3&key=X SECRET#FRAGMENT", "https://cdn.invalid/stream.m3u8?…#…"},
		{"https://USER:PASS@cdn.invalid/hls?tmdb=4&type=SECRET&season=1&ep=1", "https://cdn.invalid/hls?…"},
		{"https://USER:PASS@bad:port/%zz?sig=SECRET", ""},
		{"invalid USER:PASS?unknown=SECRET", ""},
	} {
		id := int64(i + 1)
		path := f.writeArtifact(t, id, fmt.Sprint(id), "strm", tc.raw, nil)
		out, err := runCLI(t, "--config", f.dir, "--json", "artifact", "verify", "--title", fmt.Sprint(id))
		if err != nil {
			t.Fatal(err)
		}
		item := decodeArtifactVerifyReport(t, out).Items[0]
		if item.URL != tc.want || item.Path != path {
			t.Fatalf("case %d: %+v", i, item)
		}
		for _, secret := range []string{"USER", "PASS", "SECRET", "HIDDEN", "FRAGMENT"} {
			if strings.Contains(out, secret) {
				t.Fatalf("case %d leaked %s", i, secret)
			}
		}
	}
}

func TestArtifactVerifyEpisodeScope(t *testing.T) {
	f := newArtifactVerifyFixture(t)
	for i, k := range [][2]int{{1, 1}, {2, 2}, {1, 2}, {1, 4}, {1, 9}, {1, 13}} {
		path := f.writeArtifact(t, 101, fmt.Sprint(i), "strm", "broken", nil)
		if err := f.seedCoordinatesAt(t, path, k[0], k[1]); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--config", f.dir, "--json", "artifact", "verify"}
	run := func(extra ...string) artifactVerifyReport {
		out, err := runCLI(t, append(args, append([]string{"--title", "101"}, extra...)...)...)
		if err != nil {
			t.Fatal(err)
		}
		return decodeArtifactVerifyReport(t, out)
	}
	var odd []string
	for n := 1; n <= 1999; n += 2 {
		odd = append(odd, fmt.Sprint(n))
	}
	long := run("--episodes", strings.Join(odd, ","), "--order", "id", "--limit", "1")
	if long.Total != 1 || long.Coverage.Candidates != 3 || long.Coverage.Next == "" || !strings.Contains(long.Items[0].Path, "0 (2026)") {
		t.Fatalf("%+v", long)
	}
	page := run("--episodes", "2,4,8-12,9", "--order", "id", "--limit", "2")
	if page.Total != 2 || page.Coverage.Candidates != 3 || page.Coverage.Next == "" || !strings.Contains(page.Items[0].Path, "2 (2026)") {
		t.Fatalf("%+v", page)
	}
	next := run("--episodes", "2,4,8-12", "--order", "id", "--after", page.Coverage.Next)
	if next.Total != 1 || !strings.Contains(next.Items[0].Path, "4 (2026)") {
		t.Fatalf("%+v", next)
	}
	s2 := run("--season", "2", "--episodes", "2")
	if s2.Total != 1 || !strings.Contains(s2.Items[0].Path, "1 (2026)") {
		t.Fatalf("%+v", s2)
	}
	if r := run("--episodes", "33-37"); r.Total != 0 || len(r.Warnings) == 0 {
		t.Fatalf("%+v", r)
	}
	for _, spec := range []string{"", "-", "-2", "0", "4-2", "2-", "2,,4", "all", "no"} {
		if _, err := runCLI(t, append(args, "--title", "101", "--episodes", spec, "--apply")...); !usageFailure(err) {
			t.Errorf("%q: %v", spec, err)
		}
	}
}

func TestArtifactVerifyRetryFinalResult(t *testing.T) {
	for _, tc := range []struct {
		name             string
		segment          bool
		status, attempts int
		recover          bool
	}{
		{"manifest recovery", false, 503, 2, true}, {"persistent", false, 500, 2, false}, {"gone", false, 404, 1, false},
		{"segment recovery", true, 502, 2, true}, {"segment forbidden", true, 403, 1, false}, {"segment persistent", true, 503, 2, false},
		{"timeout", false, 0, 2, true}, {"segment timeout", true, 0, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newArtifactVerifyFixture(t)
			path := f.writeArtifact(t, 301, "retry", "strm", stableStrm(301, 1, 1), nil)
			var hits atomic.Int32
			ok := (&p2Server{}).handler()
			f.startProbeServer(t, func(w http.ResponseWriter, r *http.Request) {
				if (r.URL.Path == "/seg.ts") == tc.segment && (hits.Add(1) == 1 || !tc.recover) {
					if tc.status == 0 {
						<-r.Context().Done()
						return
					}
					http.Error(w, "SECRET", tc.status)
					return
				}
				ok(w, r)
			})
			out, err := runCLI(t, "--config", f.dir, "--json", "artifact", "verify", "--apply", "--depth", "first-segment", "--timeout", "300ms")
			if err != nil || strings.Contains(out, "SECRET") {
				t.Fatalf("%v %s", err, out)
			}
			r := decodeArtifactVerifyReport(t, out)
			events := f.eventPayloads(t, "artifact.verify_failed")
			if int(hits.Load()) != tc.attempts || r.Total != 1 || r.Verified+r.Failed != 1 || (r.Verified == 1) != tc.recover || len(events) != r.Failed || (f.artifactVerifiedAt(t, path) != nil) != tc.recover {
				t.Fatalf("hits=%d events=%v %s", hits.Load(), events, out)
			}
		})
	}
}

func TestArtifactVerifyBackoffStops(t *testing.T) {
	for _, mode := range []string{"budget", "changed", "bad manifest"} {
		t.Run(mode, func(t *testing.T) {
			f := newArtifactVerifyFixture(t)
			path := f.writeArtifact(t, 301, "stop", "strm", stableStrm(301, 1, 1), nil)
			var hits atomic.Int32
			f.startProbeServer(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch mode {
				case "changed":
					if err := os.WriteFile(path, []byte(stableStrm(301, 1, 2)), 0644); err != nil {
						t.Error(err)
					}
				case "bad manifest":
					io.WriteString(w, "<html>HTTP 503</html>")
					return
				}
				w.WriteHeader(503)
			})
			args := []string{"--config", f.dir, "artifact", "verify", "--apply"}
			if mode == "budget" {
				args = append(args, "--budget", "80ms")
			}
			out, err := runCLI(t, args...)
			if err != nil || hits.Load() != 1 || f.artifactVerifiedAt(t, path) != nil {
				t.Fatalf("%v hits=%d %s", err, hits.Load(), out)
			}
			if mode == "budget" {
				if !strings.Contains(out, "skip=budget") || len(f.eventPayloads(t, "artifact.verify_failed")) != 0 {
					t.Fatal(out)
				}
			} else if !strings.Contains(out, "S01E01") || !strings.Contains(out, "rk artifact verify --title 301 --season 1 --episodes 1") || strings.Contains(out, path) {
				t.Fatal(out)
			}
		})
	}
}
