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
