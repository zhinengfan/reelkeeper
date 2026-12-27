package main

import (
	"bytes"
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

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// statusTestFixture is a real on-disk registry plus stub servers. The stubs
// count requests so a test can prove `rk status` never calls CMS or BT.
type statusTestFixture struct {
	dbPath      string
	sourcesPath string
	cmsHits     *atomic.Int64
	btHits      *atomic.Int64
	fntvHits    *atomic.Int64
	fntvServer  *httptest.Server
}

func newStatusTestFixture(t *testing.T) *statusTestFixture {
	t.Helper()
	fixture := &statusTestFixture{
		cmsHits:  &atomic.Int64{},
		btHits:   &atomic.Int64{},
		fntvHits: &atomic.Int64{},
	}

	cmsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.cmsHits.Add(1)
		_, _ = fmt.Fprint(w, `{"code":1,"list":[]}`)
	}))
	t.Cleanup(cmsServer.Close)

	btServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.btHits.Add(1)
		_, _ = fmt.Fprint(w, `{}`)
	}))
	t.Cleanup(btServer.Close)

	fixture.fntvServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("fntv probe path = %q, want /health", r.URL.Path)
		}
		fixture.fntvHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, "<!doctype html><title>飞牛</title>")
	}))
	t.Cleanup(fixture.fntvServer.Close)

	fixture.dbPath = filepath.Join(t.TempDir(), "registry.db")
	seedStatusRegistry(t, fixture.dbPath)

	fixture.sourcesPath = filepath.Join(t.TempDir(), "sources.yaml")
	content := fmt.Sprintf(`cms:
  - key: demoalpha
    name: 示例甲
    api: %s/api.php/provide/vod/
    referer: %s/
    alive: true
  - key: deadsite
    name: 已停用站
    api: %s/dead/api.php/provide/vod/
    referer: %s/
    alive: false
bt:
  - key: prowlarr
    url: %s
    apikey_env: TEST_PROWLARR_KEY
    downloader:
      kind: qbittorrent
      url: %s
      username_env: TEST_QB_USERNAME
      password_env: TEST_QB_PASSWORD
      save_path: /data/download
fntv:
  base: %s
  media_root: /srv/reelkeeper/media
`, cmsServer.URL, cmsServer.URL, cmsServer.URL, cmsServer.URL, btServer.URL, btServer.URL, fixture.fntvServer.URL)
	if err := os.WriteFile(fixture.sourcesPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return fixture
}

// seedStatusRegistry creates a real registry.db through the production store
// API (not raw SQL), so the overview is tested against the same schema that
// rk writes at runtime.
func seedStatusRegistry(t *testing.T, dbPath string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	states := []registry.State{
		registry.StateDiscovered,
		registry.StateDiscovered,
		registry.StateMatched,
		registry.StateSourced,
		registry.StateMaterialized,
		registry.StateAvailable,
		registry.StateWatching,
		registry.StateFinished,
		registry.StateDropped,
		registry.StateStale,
		registry.StatePruned,
		registry.StateFailed,
	}
	for i, state := range states {
		title := &registry.Title{
			TMDBID:    int64(i + 1),
			MediaType: "tv",
			State:     state,
		}
		if err := st.CreateTitle(ctx, title); err != nil {
			t.Fatalf("CreateTitle(%s): %v", state, err)
		}
	}

	if _, err := st.PushDecision(ctx, "no_source", map[string]any{"title": "A"}); err != nil {
		t.Fatalf("PushDecision no_source: %v", err)
	}
	if _, err := st.PushDecision(ctx, "no_source", map[string]any{"title": "B"}); err != nil {
		t.Fatalf("PushDecision no_source: %v", err)
	}
	if _, err := st.PushDecision(ctx, "match_ambiguous", map[string]any{"title": "C"}); err != nil {
		t.Fatalf("PushDecision match_ambiguous: %v", err)
	}
	if _, err := st.PushDecision(ctx, "scan_failed", map[string]any{"title": "D"}); err != nil {
		t.Fatalf("PushDecision scan_failed: %v", err)
	}
	resolvedID, err := st.PushDecision(ctx, "no_source", map[string]any{"title": "resolved"})
	if err != nil {
		t.Fatalf("PushDecision resolved: %v", err)
	}
	if err := st.ResolveDecision(ctx, resolvedID, "ignore"); err != nil {
		t.Fatalf("ResolveDecision: %v", err)
	}

	for _, topic := range []string{
		"title.discovered",
		"title.matched",
		"title.sourced",
		"title.materialized",
		"title.available",
		"title.failed",
	} {
		if err := st.AppendEvent(ctx, topic, map[string]any{"tmdb_id": 1}); err != nil {
			t.Fatalf("AppendEvent(%s): %v", topic, err)
		}
	}
	// The only durable "last probe" trace is a source.probe event. Put it last
	// so it is also the newest event in the overview.
	if err := st.AppendEvent(ctx, "source.probe", map[string]any{"site": "demoalpha", "kind": "cms", "ok": false}); err != nil {
		t.Fatalf("AppendEvent source.probe: %v", err)
	}
}

func TestStatusCountsSourcesQueueAndEvents(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "http://rk.test:7570")
	fixture := newStatusTestFixture(t)
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")

	report, err := collectStatus(context.Background(), statusOptions{
		dbPath:      fixture.dbPath,
		sourcesPath: fixture.sourcesPath,
		timeout:     time.Second,
	})
	if err != nil {
		t.Fatalf("collectStatus: %v", err)
	}

	if !report.MediaRoot.Valid || report.MediaRoot.Source != "fntv.media_root" || !report.ServeURL.Valid || report.ServeURL.Value != "http://rk.test:7570" || report.ServeURL.Source != "RK_SERVE_URL" {
		t.Fatalf("write settings: %+v %+v", report.MediaRoot, report.ServeURL)
	}
	if report.Titles.Total != 12 {
		t.Fatalf("titles total = %d, want 12", report.Titles.Total)
	}
	wantCounts := map[string]int{
		"Discovered": 2, "Matched": 1, "Sourced": 1, "Materialized": 1,
		"Available": 1, "Watching": 1, "Finished": 1, "Dropped": 1,
		"Stale": 1, "Pruned": 1, "Failed": 1,
	}
	for state, want := range wantCounts {
		if got := report.Titles.ByState[state]; got != want {
			t.Errorf("state %s = %d, want %d", state, got, want)
		}
	}
	for _, state := range statusStateOrder {
		if _, ok := report.Titles.ByState[string(state)]; !ok {
			t.Errorf("state %s missing from by_state (zero counts must be present)", state)
		}
	}

	if report.Queue.Total != 4 {
		t.Fatalf("queue total = %d, want 4 (the resolved row must not count)", report.Queue.Total)
	}
	if got := report.Queue.ByKind["no_source"]; got != 2 {
		t.Errorf("queue no_source = %d, want 2", got)
	}
	if got := report.Queue.ByKind["match_ambiguous"]; got != 1 {
		t.Errorf("queue match_ambiguous = %d, want 1", got)
	}
	if got := report.Queue.ByKind["scan_failed"]; got != 1 {
		t.Errorf("queue scan_failed = %d, want 1", got)
	}
	if got := report.Queue.ByKind["download_stuck"]; got != 0 {
		t.Errorf("queue download_stuck = %d, want 0", got)
	}

	if len(report.RecentEvents) != statusRecentEventLimit {
		t.Fatalf("recent events = %d, want %d", len(report.RecentEvents), statusRecentEventLimit)
	}
	if report.RecentEvents[0].ID != 7 || report.RecentEvents[0].Topic != "source.probe" {
		t.Errorf("newest event = %+v, want id 7 source.probe", report.RecentEvents[0])
	}
	if report.RecentEvents[1].ID != 6 || report.RecentEvents[1].Topic != "title.failed" {
		t.Errorf("second newest event = %+v, want id 6 title.failed", report.RecentEvents[1])
	}

	if !report.Sources.Loaded {
		t.Fatalf("sources not loaded: %+v", report.Sources)
	}
	if len(report.Sources.CMS) != 2 {
		t.Fatalf("cms entries = %d, want 2", len(report.Sources.CMS))
	}
	firstCMS := report.Sources.CMS[0]
	if firstCMS.Key != "demoalpha" || !firstCMS.Alive {
		t.Errorf("cms[0] = %+v, want alive demoalpha", firstCMS)
	}
	if firstCMS.LastProbe != "failed" || firstCMS.LastProbeAt == nil {
		t.Errorf("cms[0] last probe = %+v, want failed with a timestamp", firstCMS)
	}
	if got := report.Sources.CMS[1]; got.Key != "deadsite" || got.Alive {
		t.Errorf("cms[1] = %+v, want key deadsite with alive=false", got)
	}
	if got := report.Sources.CMS[1].LastProbe; got != "unprobed" {
		t.Errorf("cms[1] last probe = %q, want unprobed", got)
	}

	if len(report.Sources.BT) != 2 {
		t.Fatalf("bt entries = %d, want indexer + downloader", len(report.Sources.BT))
	}
	if report.Sources.BT[0].Role != "indexer" || report.Sources.BT[1].Role != "downloader" {
		t.Errorf("bt roles = %q/%q, want indexer/downloader", report.Sources.BT[0].Role, report.Sources.BT[1].Role)
	}
	for _, bt := range report.Sources.BT {
		if bt.LastProbe != "unprobed" {
			t.Errorf("bt %s last probe = %q, want unprobed", bt.Role, bt.LastProbe)
		}
	}

	if report.FNTV.TokenConfigured {
		t.Error("token_configured = true without FNTV_TOKEN")
	}
	if !report.FNTV.HealthChecked || !report.FNTV.Reachable {
		t.Fatalf("fntv = %+v, want a successful token-free health probe", report.FNTV)
	}
	if report.FNTV.StatusCode != http.StatusOK {
		t.Errorf("fntv status = %d, want 200", report.FNTV.StatusCode)
	}

	// Acceptance #4: status must not call CMS / TMDB / Prowlarr. Only the
	// token-free /health probe is allowed to touch the network.
	if got := fixture.cmsHits.Load(); got != 0 {
		t.Errorf("CMS requests = %d, want 0", got)
	}
	if got := fixture.btHits.Load(); got != 0 {
		t.Errorf("BT/Prowlarr requests = %d, want 0", got)
	}
	if got := fixture.fntvHits.Load(); got != 1 {
		t.Errorf("fntv /health requests = %d, want 1", got)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", report.Warnings)
	}
}

func TestStatusRendersHumanAndJSON(t *testing.T) {
	fixture := newStatusTestFixture(t)
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")

	report, err := collectStatus(context.Background(), statusOptions{
		dbPath:      fixture.dbPath,
		sourcesPath: fixture.sourcesPath,
		timeout:     time.Second,
	})
	if err != nil {
		t.Fatalf("collectStatus: %v", err)
	}

	var human bytes.Buffer
	if err := renderStatus(&human, report, false, true); err != nil {
		t.Fatalf("renderStatus human: %v", err)
	}
	for _, want := range []string{
		"Titles: 12",
		"Discovered",
		"Queue: 4",
		"Source health",
		"demoalpha",
		"unprobed",
		"Recent events: 5",
		"FNTV",
		"token: unset",
	} {
		if !strings.Contains(human.String(), want) {
			t.Errorf("human output missing %q:\n%s", want, human.String())
		}
	}

	var jsonOut bytes.Buffer
	if err := renderStatus(&jsonOut, report, true, false); err != nil {
		t.Fatalf("renderStatus json: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, jsonOut.String())
	}
	titles := decoded["titles"].(map[string]any)
	byState := titles["by_state"].(map[string]any)
	if got := byState["Discovered"].(float64); got != 2 {
		t.Errorf("json titles.by_state.Discovered = %v, want 2", got)
	}
	fntvJSON := decoded["fntv"].(map[string]any)
	if got := fntvJSON["token_configured"].(bool); got {
		t.Error("json fntv.token_configured = true without a token")
	}
	if got := len(decoded["recent_events"].([]any)); got != statusRecentEventLimit {
		t.Errorf("json recent_events = %d, want %d", got, statusRecentEventLimit)
	}
}

func TestStatusWorksWithoutSourcesOrToken(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "")
	fixture := newStatusTestFixture(t)
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")

	report, err := collectStatus(context.Background(), statusOptions{
		dbPath:      fixture.dbPath,
		sourcesPath: filepath.Join(t.TempDir(), "missing-sources.yaml"),
		timeout:     time.Second,
	})
	if err != nil {
		t.Fatalf("collectStatus without sources: %v", err)
	}
	if report.Sources.Loaded {
		t.Error("sources.loaded = true for a missing file")
	}
	if len(report.Warnings) == 0 || !strings.Contains(report.Warnings[0], "sources.yaml") {
		t.Errorf("warnings = %v, want a sources.yaml warning", report.Warnings)
	}
	if report.FNTV.HealthChecked {
		t.Error("fntv health was probed without a configured base")
	}
	if report.FNTV.TokenConfigured {
		t.Error("token_configured = true without FNTV_TOKEN")
	}
	if report.MediaRoot.Valid || report.MediaRoot.Source != "unset" || report.ServeURL.Valid || report.ServeURL.Source != "unset" {
		t.Fatalf("write settings: %+v %+v", report.MediaRoot, report.ServeURL)
	}
	if report.Titles.Total != 12 {
		t.Errorf("titles total = %d, want 12 even without sources", report.Titles.Total)
	}
	if got := fixture.fntvHits.Load(); got != 0 {
		t.Errorf("fntv requests = %d, want 0 without a base", got)
	}
}

func TestStatusFNTVTimeoutDoesNotHang(t *testing.T) {
	fixture := newStatusTestFixture(t)
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")

	// A server that never answers: the client timeout must cut it off, and the
	// handler returns as soon as the request context is cancelled.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer slow.Close()

	sourcesPath := filepath.Join(t.TempDir(), "sources.yaml")
	if err := os.WriteFile(sourcesPath, []byte("fntv:\n  base: "+slow.URL+"\n"), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}

	started := time.Now()
	report, err := collectStatus(context.Background(), statusOptions{
		dbPath:      fixture.dbPath,
		sourcesPath: sourcesPath,
		timeout:     100 * time.Millisecond,
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("collectStatus: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("status took %v with a 100ms fntv timeout", elapsed)
	}
	if report.FNTV.Reachable {
		t.Error("fntv reported reachable although /health never answered")
	}
	if report.FNTV.Error == "" {
		t.Error("fntv error is empty for a timed-out probe")
	}
}

func TestStatusCommandReadsConfigFlag(t *testing.T) {
	fixture := newStatusTestFixture(t)
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")
	dir := filepath.Dir(fixture.dbPath)

	root := &cobra.Command{Use: "rk"}
	root.PersistentFlags().String("config", "", "")
	root.PersistentFlags().String("server", "", "")
	root.PersistentFlags().Bool("json", false, "")
	status := newStatusCmd()
	root.AddCommand(status)
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"status", "--config", dir, "--json"})

	if err := root.Execute(); err != nil {
		t.Fatalf("rk status --json: %v (stderr: %s)", err, errOut.String())
	}
	var decoded struct {
		Titles struct {
			Total int `json:"total"`
		} `json:"titles"`
	}
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode command JSON: %v\n%s", err, out.String())
	}
	if decoded.Titles.Total != 12 {
		t.Fatalf("titles.total = %d, want 12", decoded.Titles.Total)
	}
}

func TestStatusMissingRegistryFailsWithGuidance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	_, err := collectStatus(context.Background(), statusOptions{dbPath: path})
	if err == nil {
		t.Fatal("collectStatus succeeded without a registry.db")
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Fatalf("error = %v, want a clear missing-registry message", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("status created %s; it must be read-only", path)
	}
}

// TestStatusShowsRecordedEndpointObservations is the status half of the
// diagnostics surface: the CMS endpoint/stage/error-kind (and the time it was
// seen) come from persisted source.endpoint events, not from a live probe, so
// `rk status` stays a local read.
func TestStatusShowsRecordedEndpointObservations(t *testing.T) {
	fixture := newStatusTestFixture(t)
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")

	sources, err := config.LoadSources(fixture.sourcesPath)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	endpoint := sources.CMS[0].EndpointList()[0]
	token := cms.EndpointToken(cms.Endpoint{API: endpoint.API, Referer: endpoint.Referer, SharedID: endpoint.SharedID})
	now := time.Now().Unix()

	st, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := events.RecordEndpointObservation(context.Background(), st, events.EndpointObservation{
		Site: "demoalpha", Endpoint: token, SharedID: true,
		OK: false, Cooling: true, CoolingUntil: now + 30, Failures: 1,
		Stage: "search", Kind: "access_denied", Error: "cms demoalpha: search \"x\": HTTP 403",
		At: now,
	}); err != nil {
		t.Fatalf("RecordEndpointObservation: %v", err)
	}
	_ = st.Close()

	report, err := collectStatus(context.Background(), statusOptions{
		dbPath:      fixture.dbPath,
		sourcesPath: fixture.sourcesPath,
		timeout:     time.Second,
	})
	if err != nil {
		t.Fatalf("collectStatus: %v", err)
	}
	if len(report.Sources.CMS) != 2 {
		t.Fatalf("cms entries = %d, want 2", len(report.Sources.CMS))
	}
	live := report.Sources.CMS[0]
	if len(live.Endpoints) != 1 {
		t.Fatalf("demoalpha endpoints = %+v, want the configured one", live.Endpoints)
	}
	observed := live.Endpoints[0]
	if observed.Endpoint != token || !observed.Observed || observed.OK || !observed.Cooling {
		t.Errorf("endpoint = %+v, want observed/cooling failure for %s", observed, token)
	}
	if observed.Stage != "search" || observed.Kind != "access_denied" {
		t.Errorf("stage/kind = %q/%q, want search/access_denied", observed.Stage, observed.Kind)
	}
	if observed.ObservedAt == nil || *observed.ObservedAt != now {
		t.Errorf("observed_at = %v, want %d", observed.ObservedAt, now)
	}
	if observed.CoolingUntil == nil || *observed.CoolingUntil != now+30 {
		t.Errorf("cooling_until = %v, want %d", observed.CoolingUntil, now+30)
	}
	if dead := report.Sources.CMS[1].Endpoints; len(dead) != 1 || dead[0].Observed {
		t.Errorf("deadsite endpoints = %+v, want one unobserved endpoint", dead)
	}

	var human bytes.Buffer
	if err := renderStatus(&human, report, false, true); err != nil {
		t.Fatalf("renderStatus: %v", err)
	}
	for _, want := range []string{"endpoint", token, "kind=access_denied", "cooling until"} {
		if !strings.Contains(human.String(), want) {
			t.Errorf("human output missing %q:\n%s", want, human.String())
		}
	}
	var jsonOut bytes.Buffer
	if err := renderStatus(&jsonOut, report, true, false); err != nil {
		t.Fatalf("renderStatus json: %v", err)
	}
	if !strings.Contains(jsonOut.String(), `"error_kind": "access_denied"`) {
		t.Errorf("json output has no endpoint error_kind:\n%s", jsonOut.String())
	}
	if got := fixture.cmsHits.Load(); got != 0 {
		t.Errorf("CMS requests = %d, want 0 (status reads the stream, never probes)", got)
	}
}

func TestStatusPlaybackViewIncludesConfiguredEntryEgress(t *testing.T) {
	now := time.Now().Unix()
	entryPlaybackDue := now + 30
	entryBackgroundDue := now + 31
	playback := events.EndpointObservation{
		Site: "stub", Endpoint: "configured-endpoint", Purpose: string(cms.PurposePlayback),
		Egress: "redirect-target", EntryEgress: "configured-entry", OK: true, At: now,
	}
	entryGate := events.EndpointObservation{
		Site: "stub", Endpoint: "configured-endpoint", Purpose: string(cms.PurposeBackground),
		Egress: "configured-entry", EntryEgress: "configured-entry", Cooling: true,
		EgressProbeAt: now + 30, BackgroundEgressProbeAt: now + 31,
		EntryEgressProbeAt: &entryPlaybackDue, EntryBackgroundEgressProbeAt: &entryBackgroundDue, At: now,
		ObservationOrder: 2,
	}
	view := statusEndpointViewOf(playback,
		events.EndpointObservation{}, entryGate, false, now)
	if !view.Cooling || view.CoolingUntil == nil || *view.CoolingUntil != now+30 ||
		view.NextProbeAt == nil || *view.NextProbeAt != now+30 {
		t.Fatalf("playback status view = %+v, want reflect configured-entry egress gate", view)
	}
}

func TestStatusDoesNotCopyRedirectTargetDeadlineToEntryGate(t *testing.T) {
	fixture := newStatusTestFixture(t)
	st, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := time.Now().Unix()
	if err := events.RecordEndpointObservation(context.Background(), st, events.EndpointObservation{
		Site: "demoalpha", Endpoint: "endpoint", Purpose: string(cms.PurposePlayback),
		Egress: "redirect-target", EntryEgress: "healthy-entry", EgressProbeAt: now + 30,
		At: now, ObservationOrder: 1,
	}); err != nil {
		t.Fatalf("RecordEndpointObservation: %v", err)
	}
	_ = st.Close()
	db, err := openStatusDB(context.Background(), fixture.dbPath)
	if err != nil {
		t.Fatalf("openStatusDB: %v", err)
	}
	defer db.Close()
	observations, err := readStatusEndpointObservations(context.Background(), db, 100)
	if err != nil {
		t.Fatalf("readStatusEndpointObservations: %v", err)
	}
	if got := observations.egress["healthy-entry"].EgressProbeAt; got != 0 {
		t.Fatalf("healthy entry egress snapshot deadline = %d, want open; target deadline must stay on target key", got)
	}
	if got := observations.egress["redirect-target"].EgressProbeAt; got != now+30 {
		t.Fatalf("redirect target egress snapshot deadline = %d, want %d", got, now+30)
	}
}

func TestStatusExplicitEntryZeroClearsPriorGate(t *testing.T) {
	fixture := newStatusTestFixture(t)
	now := time.Now().Unix()
	deadline, explicitOpen := now+30, int64(0)
	st, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	for _, obs := range []events.EndpointObservation{
		{Site: "demoalpha", Endpoint: "endpoint", Purpose: string(cms.PurposePlayback),
			Egress: "entry", EntryEgress: "entry", EgressProbeAt: deadline,
			At: now, ObservationOrder: 1},
		{Site: "demoalpha", Endpoint: "endpoint", Purpose: string(cms.PurposeBackground),
			Egress: "redirect-target", EntryEgress: "entry", EgressProbeAt: deadline,
			EntryEgressProbeAt: &explicitOpen, EntryBackgroundEgressProbeAt: &explicitOpen,
			At: now + 1, ObservationOrder: 2},
	} {
		if err := events.RecordEndpointObservation(context.Background(), st, obs); err != nil {
			t.Fatalf("RecordEndpointObservation: %v", err)
		}
	}
	_ = st.Close()
	db, err := openStatusDB(context.Background(), fixture.dbPath)
	if err != nil {
		t.Fatalf("openStatusDB: %v", err)
	}
	defer db.Close()
	observations, err := readStatusEndpointObservations(context.Background(), db, 100)
	if err != nil {
		t.Fatalf("readStatusEndpointObservations: %v", err)
	}
	if got := observations.egress["entry"].EgressProbeAt; got != explicitOpen {
		t.Fatalf("explicit open entry snapshot = %d, want zero to clear prior deadline %d", got, deadline)
	}
}

// TestStatusDoesNotShowExpiredCoolingAsCurrent pins the time distinction: a
// persisted cooling_until in the past is not "cooling now", but the last
// diagnostic (stage/kind/time) must still be visible.
func TestStatusDoesNotShowExpiredCoolingAsCurrent(t *testing.T) {
	fixture := newStatusTestFixture(t)
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")

	sources, err := config.LoadSources(fixture.sourcesPath)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	endpoint := sources.CMS[0].EndpointList()[0]
	token := cms.EndpointToken(cms.Endpoint{API: endpoint.API, Referer: endpoint.Referer, SharedID: endpoint.SharedID})
	past := time.Now().Add(-2 * time.Minute).Unix()

	st, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := events.RecordEndpointObservation(context.Background(), st, events.EndpointObservation{
		Site: "demoalpha", Endpoint: token, SharedID: true,
		OK: false, Cooling: true, CoolingUntil: past, Failures: 2,
		Stage: "search", Kind: "access_denied", Error: "cms demoalpha: search \"x\": HTTP 403",
		At: past,
	}); err != nil {
		t.Fatalf("RecordEndpointObservation: %v", err)
	}
	_ = st.Close()

	report, err := collectStatus(context.Background(), statusOptions{
		dbPath:      fixture.dbPath,
		sourcesPath: fixture.sourcesPath,
		timeout:     time.Second,
	})
	if err != nil {
		t.Fatalf("collectStatus: %v", err)
	}
	observed := report.Sources.CMS[0].Endpoints[0]
	if observed.Cooling {
		t.Errorf("cooling = true for an expired cooling_until: %+v", observed)
	}
	if !observed.CoolingExpired {
		t.Errorf("cooling_expired = false for a historical cooldown: %+v", observed)
	}
	if observed.ObservedAt == nil || *observed.ObservedAt != past {
		t.Errorf("observed_at = %v, want the last observation time %d", observed.ObservedAt, past)
	}
	if observed.CoolingUntil == nil || *observed.CoolingUntil != past {
		t.Errorf("cooling_until = %v, want the historical deadline %d", observed.CoolingUntil, past)
	}
	if observed.Stage != "search" || observed.Kind != "access_denied" {
		t.Errorf("last diagnostic = %q/%q, want search/access_denied", observed.Stage, observed.Kind)
	}

	var human bytes.Buffer
	if err := renderStatus(&human, report, false, true); err != nil {
		t.Fatalf("renderStatus: %v", err)
	}
	text := human.String()
	if strings.Contains(text, "cooling until") {
		t.Errorf("human output claims an expired cooldown is current:\n%s", text)
	}
	for _, want := range []string{"kind=access_denied", "cooldown expired at " + time.Unix(past, 0).Format("2006-01-02 15:04:05")} {
		if !strings.Contains(text, want) {
			t.Errorf("human output missing %q:\n%s", want, text)
		}
	}

	var jsonOut bytes.Buffer
	if err := renderStatus(&jsonOut, report, true, false); err != nil {
		t.Fatalf("renderStatus json: %v", err)
	}
	// The recent-event block still carries the original payload (cooling was true
	// when observed), so only the endpoint block distinguishes status-time state.
	if !strings.Contains(jsonOut.String(), `"cooling_expired": true`) {
		t.Errorf("json has no cooling_expired marker:\n%s", jsonOut.String())
	}
}

func TestStatusCompactKeepsFailures(t *testing.T) {
	f := newArtifactVerifyFixture(t)
	for _, flag := range []string{"", "-v", "--verbose", "--json"} {
		args := []string{"--config", f.dir, "status"}
		if flag != "" {
			args = append(args, flag)
		}
		out, err := runCLI(t, args...)
		if err != nil || !strings.Contains(out, "retired") {
			t.Fatalf("%s: %v\n%s", flag, err, out)
		}
		if flag == "--json" {
			if !strings.Contains(out, "\"recent_events\"") || !strings.Contains(out, "cms.invalid") {
				t.Fatal(out)
			}
		} else if strings.Contains(out, "Recent events") != (flag != "") || strings.Contains(out, "Source health") != (flag != "") {
			t.Fatal(out)
		}
	}
}

func TestStatusPairsProbesByRoleAfterBTSplit(t *testing.T) {
	probes := map[string][]statusProbe{
		"pair":        {{At: 13, Role: "bt-indexer", OK: true}, {At: 12, Role: "bt-downloader"}, {At: 11, Role: "bt-indexer"}},
		"qbittorrent": {{At: 15, Role: "bt-downloader", OK: true}},
	}
	services := &config.Sources{Services: config.Services{
		Indexers:    []config.Indexer{{ID: "pair", Driver: "prowlarr"}},
		Downloaders: []config.Downloader{{ID: "pair", Driver: "qbittorrent"}, {ID: "other", Driver: "qbittorrent"}},
	}}
	rows := buildStatusBTSources(services, probes)
	if len(rows) != 3 || rows[0].LastProbe != "ok" || rows[1].LastProbe != "failed" || rows[2].LastProbe != "unprobed" {
		t.Fatal("merged probes for different BT roles or instances")
	}
	legacy := &config.Sources{BT: []config.BTSource{{Key: "home"}}}
	if rows := buildStatusBTSources(legacy, probes); len(rows) != 2 || rows[1].LastProbe != "ok" {
		t.Fatal("lost the single legacy downloader probe")
	}
	legacy.BT = append(legacy.BT, config.BTSource{Key: "work"})
	if rows := buildStatusBTSources(legacy, probes); len(rows) != 4 || rows[1].LastProbe != "unprobed" || rows[3].LastProbe != "unprobed" {
		t.Fatal("attributed a legacy product-level probe to multiple devices")
	}
}
