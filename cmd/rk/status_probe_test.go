package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// probeStatusEnv builds a data directory whose only source is a CMS stub.
func probeStatusEnv(t *testing.T, statusCode int) string {
	t.Helper()
	dir := t.TempDir()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if statusCode != http.StatusOK {
			http.Error(w, "site is down", statusCode)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"code":1,"list":[]}`)
	}))
	t.Cleanup(stub.Close)

	sources := fmt.Sprintf(`cms:
  - key: demoalpha
    name: 示例甲
    api: %s/api.php/provide/vod/
    referer: %s/
    alive: true
`, stub.URL, stub.URL)
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte(sources), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return dir
}

// statusProbeFor runs `rk status --json` and returns the probe of one CMS site.
func statusProbeFor(t *testing.T, dir, key string) statusCMSHealth {
	t.Helper()
	stdout, stderr, err := runRoot(t, "status", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("rk status: %v\nstderr=%s", err, stderr)
	}
	var report statusReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode status JSON: %v\n%s", err, stdout)
	}
	for _, site := range report.Sources.CMS {
		if site.Key == key {
			return site
		}
	}
	t.Fatalf("CMS site %q not in status output: %+v", key, report.Sources.CMS)
	return statusCMSHealth{}
}

func TestStatusShowsThePersistedSourceProbe(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		dir := probeStatusEnv(t, http.StatusOK)
		if _, stderr, err := runRoot(t, "source", "check", "--site", "demoalpha", "--sources",
			filepath.Join(dir, "sources.yaml"), "--config", dir, "--json"); err != nil {
			t.Fatalf("rk source check: %v\nstderr=%s", err, stderr)
		}

		site := statusProbeFor(t, dir, "demoalpha")
		if site.LastProbe != "ok" {
			t.Errorf("last_probe = %q, want ok", site.LastProbe)
		}
		if site.LastProbeAt == nil || *site.LastProbeAt == 0 {
			t.Errorf("last_probe_at = %v, want a timestamp", site.LastProbeAt)
		}
		if site.LastProbeDetail == "" {
			t.Errorf("last_probe_detail is empty, want the probe detail")
		}
	})

	t.Run("failure persists too", func(t *testing.T) {
		dir := probeStatusEnv(t, http.StatusInternalServerError)
		// The command exits non-zero because the check failed; the result must
		// still be recorded.
		if _, _, err := runRoot(t, "source", "check", "--site", "demoalpha", "--sources",
			filepath.Join(dir, "sources.yaml"), "--config", dir, "--json"); err == nil {
			t.Fatal("rk source check returned nil for a failing site")
		}

		site := statusProbeFor(t, dir, "demoalpha")
		if site.LastProbe != "failed" {
			t.Errorf("last_probe = %q, want failed", site.LastProbe)
		}
		if site.LastProbeAt == nil || *site.LastProbeAt == 0 {
			t.Errorf("last_probe_at = %v, want a timestamp", site.LastProbeAt)
		}
	})
}

func TestStatusSaysUnknownWithoutAProbe(t *testing.T) {
	dir := writeCLIConfigDir(t)
	// Create the registry (status refuses to guess a missing database).
	if _, stderr, err := runRoot(t, "match", "run", "--config", dir); err != nil {
		t.Fatalf("rk match run: %v\nstderr=%s", err, stderr)
	}
	stdout, stderr, err := runRoot(t, "status", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("rk status: %v\nstderr=%s", err, stderr)
	}
	var report statusReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode status JSON: %v", err)
	}
	if len(report.Sources.CMS) == 0 {
		t.Fatalf("no CMS sources in status output")
	}
	for _, site := range report.Sources.CMS {
		if site.LastProbe != "unprobed" {
			t.Errorf("site %s last_probe = %q, want unprobed", site.Key, site.LastProbe)
		}
	}
}

func TestStatusShowsSeparateBTServices(t *testing.T) {
	clearFNTvEnv(t)
	t.Setenv("TEST_INDEX_KEY", "test-key")
	t.Setenv("TEST_DOWNLOAD_USER", "")
	t.Setenv("TEST_DOWNLOAD_PASS", "")
	env := newSourceTestEnv(t, http.StatusOK)
	dir := t.TempDir()
	sources := fmt.Sprintf(`indexers:
  - {id: search, driver: prowlarr, url: %s, apikey_env: TEST_INDEX_KEY}
  - {id: off, driver: torznab, url: %s/private-feed, disabled: true}
downloaders:
  - {id: home, driver: qbittorrent, url: %s, username_env: TEST_DOWNLOAD_USER, password_env: TEST_DOWNLOAD_PASS, category: tv, save_path: /downloads}
  - {id: spare, driver: transmission, url: %s/rpc, category: alt, save_path: /other}
default_downloader_id: home
`, env.prowlarr.URL, env.prowlarr.URL, env.qb.URL, env.qb.URL)
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte(sources), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRoot(t, "source", "check", "--site", "search", "--config", dir, "--json"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRoot(t, "source", "check", "--site", "home", "--config", dir, "--json"); err == nil {
		t.Fatal("expected unavailable downloader credentials")
	}
	env.prowlarr.Close()
	env.qb.Close()
	out, _, err := runRoot(t, "status", "--config", dir, "--json")
	var report statusReport
	if err != nil || json.Unmarshal([]byte(out), &report) != nil {
		t.Fatal("could not read local status", err)
	}
	bt := report.Sources.BT
	if len(bt) != 4 {
		t.Fatalf("got %d services, want two indexers and two downloaders", len(bt))
	}
	for i, want := range []struct{ key, role, kind, state string }{
		{"search", "indexer", "prowlarr", "ok"},
		{"off", "indexer", "torznab", "disabled"},
		{"home", "downloader", "qbittorrent", "failed"},
		{"spare", "downloader", "transmission", "unprobed"},
	} {
		got := bt[i]
		probed := want.state == "ok" || want.state == "failed"
		if got.Key != want.key || got.Role != want.role || got.Kind != want.kind || got.LastProbe != want.state ||
			(got.LastProbeAt != nil) != probed || (got.LastProbeDetail != "") != probed {
			t.Errorf("service %d: key=%q role=%q kind=%q state=%q", i, got.Key, got.Role, got.Kind, got.LastProbe)
		}
	}
	if bt[1].URL != env.prowlarr.URL || bt[3].URL != env.qb.URL {
		t.Error("service URLs must show origins only")
	}
}
