//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/setup"
)

func TestPanelContainerGateway(t *testing.T) {
	const route = "eth0 00000000 01001EAC 0003 0 0 0 00000000 0 0 0\n"
	got, err := dockerGateway(strings.NewReader("Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n" + route))
	if err != nil || got.String() != "172.30.0.1" {
		t.Fatal(got, err)
	}
	for _, invalid := range []string{"", route + route, strings.Replace(route, "0003", "0001", 1), strings.Replace(route, "01001EAC", "0100007F", 1)} {
		if _, err := dockerGateway(strings.NewReader(invalid)); err == nil {
			t.Fatal("accepted an ambiguous or non-private route")
		}
	}
}

func TestServeFirstSetupAndReopen(t *testing.T) {
	for _, key := range []string{"RK_PANEL_ADDR", "RK_PANEL_ORIGIN", "RK_PANEL_CERT", "RK_PANEL_KEY", "RK_PANEL_TRUSTED_PROXY", "RK_PANEL_HOST_GATEWAY", "TMDB_API_KEY", "FNTV_TOKEN", "FNTV_BASE", "RK_SERVE_URL"} {
		t.Setenv(key, "")
	}
	parent, err := os.MkdirTemp("/tmp", "rk-panel-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(parent) })
	dir := filepath.Join(parent, "config")
	ctrl := panel.Control{DataDir: dir}
	agent := panel.AgentClient{DataDir: dir}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/segment.ts" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.WriteString(w, "fixture-segment")
	}))
	defer upstream.Close()
	addr := freeLoopbackAddr(t)
	start := func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- runServe(ctx, &globalOptions{config: dir}, &serveOptions{addr: addr, autoInterval: time.Hour, downloadInterval: time.Minute, downloadExplicit: true, panel: panelFlags{addr: "127.0.0.1:0"}})
		}()
		stop := sync.OnceFunc(func() { stopServe(t, cancel, done) })
		t.Cleanup(stop)
		waitForHealth(t, addr, 6*time.Second)
		return stop
	}
	stop := start()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	assertClosed := func() {
		t.Helper()
		status, err := ctrl.Status(ctx)
		if err != nil || status.Open || status.URL != "" {
			t.Fatal("panel opened automatically", err)
		}
	}
	assertClosed()
	jar, _ := cookiejar.New(nil)
	web := &http.Client{Jar: jar, Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	opening, err := ctrl.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var csrf string
	request := func(path string, body any, status int, out any) {
		t.Helper()
		method := http.MethodGet
		var buf bytes.Buffer
		if body != nil {
			method = http.MethodPost
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, opening.URL+"/api/"+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", opening.URL)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		res, err := web.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("panel %s returned %d, want %d", path, res.StatusCode, status)
		}
		if out != nil {
			if err := json.NewDecoder(res.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	pair := func() {
		var body struct {
			CSRF string `json:"csrf"`
		}
		request("pair", map[string]string{"code": opening.Code}, 200, &body)
		csrf = body.CSRF
		if csrf == "" {
			t.Fatal("no session")
		}
	}
	pair()
	var initial setupStatus
	request("status", nil, 200, &initial)
	if h := initial.BusinessHealth; h.State != "setup_required" || h.Snapshot.LastAttemptAt != 0 || len(h.Warnings) != 0 {
		t.Fatalf("initial setup reported a registry fault: %+v", h)
	}
	change := panel.Change[setup.Draft]{RequestID: "first-setup", BaseRevision: initial.Revision, Draft: &setup.Draft{
		CMS:      []setup.CMS{{ID: "local", URL: upstream.URL + "/api.php/provide/vod/"}},
		ServeURL: "http://player.invalid:7570", MediaRoot: filepath.Join(parent, "media"),
	}}
	var preview, applied setupReport
	request("preview", change, 200, &preview)
	if preview.Reason != "" || preview.Applied || len(preview.Changes) == 0 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if _, err := os.Stat(filepath.Join(dir, "sources.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview wrote config")
	}
	request("apply", change, 200, &applied)
	if !applied.Applied || applied.Revision == initial.Revision || applied.RestartRequired {
		t.Fatalf("setup: %+v", applied)
	}
	for {
		view, err := agent.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if view.RunningRevision == applied.Revision && view.Revision == applied.Revision && view.BusinessHealth != nil {
			snap := view.BusinessHealth.Snapshot
			if snap.State == "failed" {
				t.Fatalf("first backup failed: %+v", snap)
			}
			if snap.State == "ok" && snap.Count == 1 {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("service failed to activate the saved configuration and back up the new registry")
		case <-time.After(10 * time.Millisecond):
		}
	}
	request("close", struct{}{}, 200, nil)
	assertClosed()
	host, _ := url.Parse(opening.URL)
	if conn, err := net.DialTimeout("tcp", host.Host, 300*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("management socket remained open")
	}
	checkPlayback := func() {
		t.Helper()
		res, err := web.Get("http://" + addr + "/seg.ts?site=local&u=" + url.QueryEscape(upstream.URL+"/segment.ts"))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 || string(data) != "fixture-segment" {
			t.Fatalf("playback after setup: %d", res.StatusCode)
		}
		if _, err := agent.Status(ctx); err != nil {
			t.Fatal(err)
		}
	}
	checkPlayback()
	previous := opening.Code
	opening, err = ctrl.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	request("status", nil, http.StatusUnauthorized, nil)
	request("pair", map[string]string{"code": previous}, http.StatusUnauthorized, nil)
	pair()
	var reopened setupStatus
	request("status", nil, 200, &reopened)
	if len(reopened.Draft.CMS) != 1 || reopened.Draft.CMS[0].Name != "local" {
		t.Fatal("expected the CMS ID to be used as the default name")
	}
	if err := ctrl.Close(ctx); err != nil {
		t.Fatal(err)
	}
	stop()
	start()
	assertClosed()
	checkPlayback()
}

func TestServeDiscardsStaleStartupAndAllowsRepair(t *testing.T) {
	app := fixtureSetup(t)
	c := app.saves
	c.opts.autoInterval = 0
	db := newPlaybackRegistry(filepath.Join(app.dir, "registry.db"))
	defer db.Close()
	events := newPlaybackEvents(db, "", log.Default())
	defer events.Close()
	old := &serveGeneration{handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })}
	rt := &serveRuntime{saves: c, store: db, events: events, initial: old, initialRevision: app.startup.Revision()}
	rt.active.Store(old)
	c.runtime = rt
	if err := os.WriteFile(filepath.Join(app.dir, "sources.yaml"), []byte("cms:\n  - key: local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	done := c.start(ctx)
	defer func() { cancel(); <-done }()
	for !c.snapshot().ReloadFailed {
		select {
		case <-ctx.Done():
			t.Fatal("old configuration reused after startup")
		case <-time.After(time.Millisecond * 5):
		}
	}
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest("GET", "/seg.ts", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale playback still available: %d", rec.Code)
	}
	status, err := app.AgentStatus(ctx)
	if err != nil || status.Reason != "configuration_reload_failed" || status.RunningRevision != "" {
		t.Fatal(status, err)
	}
	next := applySetup(t, app, changeSetup(t, app, "repair-setup", setup.Draft{CMS: []setup.CMS{{ID: "local", Name: "Fixture", URL: "http://site.invalid/api.php/provide/vod/"}}}))
	for c.runningRevision() != next.Revision {
		select {
		case <-ctx.Done():
			t.Fatal("admin could not repair configuration")
		case <-time.After(time.Millisecond * 5):
		}
	}
	if status := adminStatus(t, app); status.Reason != "" || status.Stages.ReloadFailed {
		t.Fatal(status.Reason)
	}
}

func TestServeIgnoresOnlyEquivalentHooks(t *testing.T) {
	before := []byte("hooks: {on_watching: []}\n")
	if subscriptionsChanged(nil, before) || subscriptionsChanged(before, []byte("# configuration\nhooks: {}\n")) {
		t.Fatal("empty subscriptions require restart")
	}
	if !subscriptionsChanged(before, []byte("hooks: {on_watching: [{url: 'https://hook.invalid/'}]}\n")) || !subscriptionsChanged(before, []byte("hooks: [")) {
		t.Fatal("hook change missed")
	}
}
