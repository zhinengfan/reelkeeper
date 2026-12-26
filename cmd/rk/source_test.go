package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// sourceCheckTestCommand builds a minimal root so globalOptionsFromCommand can
// read the inherited --config / --json flags, exactly as the real CLI does.
func sourceCheckTestCommand(t *testing.T) *cobra.Command {
	t.Helper()
	root := &cobra.Command{Use: "rk"}
	root.PersistentFlags().String("config", "", "")
	root.PersistentFlags().Bool("json", false, "")
	check := newSourceCheckCmd()
	root.AddCommand(check)
	return check
}

type sourceTestEnv struct {
	prowlarr *httptest.Server
	qb       *httptest.Server
	cms      *httptest.Server
	sources  string
}

func newSourceTestEnv(t *testing.T, prowlarrStatus int) *sourceTestEnv {
	t.Helper()
	env := &sourceTestEnv{}

	env.prowlarr = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/indexer" {
			_, _ = io.WriteString(w, `[{"id":5,"enable":true}]`)
			return
		}
		if r.URL.Path == "/api/v1/indexerstatus" {
			_, _ = io.WriteString(w, "[]")
			return
		}
		if r.URL.Path != "/api/v1/search" || r.URL.Query().Get("indexerIds") != "5" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Api-Key") != "test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if prowlarrStatus != http.StatusOK {
			w.WriteHeader(prowlarrStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"title":"Show.S01E01.1080p","size":100,"seeders":1,"indexer":"x","protocol":"torrent"}]`)
	}))
	t.Cleanup(env.prowlarr.Close)

	env.qb = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid", Path: "/"})
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/app/version":
			if cookie, err := r.Cookie("SID"); err != nil || cookie.Value != "sid" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, "v5.0.3.10")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(env.qb.Close)

	env.cms = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ac") != "list" {
			t.Errorf("cms probe ac = %q, want list", r.URL.Query().Get("ac"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":1,"list":[]}`)
	}))
	t.Cleanup(env.cms.Close)

	path := filepath.Join(t.TempDir(), "sources.yaml")
	content := fmt.Sprintf(`cms:
  - key: cms1
    name: CMS One
    api: %s/api.php/provide/vod/
    referer: %s/
    alive: true
bt:
  - key: bt
    url: %s
    apikey_env: TEST_PROWLARR_KEY
    downloader:
      kind: qbittorrent
      url: %s
      username_env: TEST_QB_USERNAME
      password_env: TEST_QB_PASSWORD
      save_path: /data/download
fntv:
  media_root: /srv/reelkeeper/media
`, env.cms.URL, env.cms.URL, env.prowlarr.URL, env.qb.URL)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	env.sources = path
	return env
}

func TestSourceCheckBT(t *testing.T) {
	env := newSourceTestEnv(t, http.StatusOK)
	t.Setenv("TEST_PROWLARR_KEY", "test-key")
	t.Setenv("TEST_QB_USERNAME", "tester")
	t.Setenv("TEST_QB_PASSWORD", "secret")

	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "bt",
		sources: env.sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if !result.OK {
		t.Fatalf("result = %+v, want ok", result)
	}
	if len(result.Checks) != 2 {
		t.Fatalf("checks = %d, want 2 (indexer + downloader)", len(result.Checks))
	}
	indexer, downloader := result.Checks[0], result.Checks[1]
	if indexer.Kind != "bt-indexer" || !indexer.OK || !strings.Contains(indexer.Detail, "results=1") {
		t.Errorf("indexer check = %+v", indexer)
	}
	if downloader.Kind != "bt-downloader" || !downloader.OK || !strings.Contains(downloader.Detail, "v5.0.3.10") {
		t.Errorf("downloader check = %+v", downloader)
	}
}

func TestSourceCheckBTBadKeyReportsButDoesNotLeak(t *testing.T) {
	env := newSourceTestEnv(t, http.StatusUnauthorized)
	const secret = "wrong-but-secret"
	t.Setenv("TEST_PROWLARR_KEY", secret)
	t.Setenv("TEST_QB_USERNAME", "tester")
	t.Setenv("TEST_QB_PASSWORD", "secret")

	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "bt",
		sources: env.sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if result.OK {
		t.Fatal("result.OK = true with a 401 indexer")
	}
	if result.Checks[0].OK {
		t.Fatal("indexer check succeeded with a 401")
	}
	if !strings.Contains(result.Checks[0].Error, "PROWLARR_API_KEY") {
		t.Errorf("indexer error = %q, want it to name the env var", result.Checks[0].Error)
	}
	if strings.Contains(result.Checks[0].Error, secret) {
		t.Fatalf("indexer error leaks the key: %q", result.Checks[0].Error)
	}
	if err := renderSourceCheck(result, false); err == nil {
		t.Fatal("renderSourceCheck returned nil despite a failed check")
	}
}

func TestSourceCheckBTMissingKey(t *testing.T) {
	env := newSourceTestEnv(t, http.StatusOK)
	t.Setenv("TEST_PROWLARR_KEY", "")
	t.Setenv("TEST_QB_USERNAME", "tester")
	t.Setenv("TEST_QB_PASSWORD", "secret")

	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "bt",
		sources: env.sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if result.Checks[0].OK || !strings.Contains(result.Checks[0].Error, "TEST_PROWLARR_KEY") {
		t.Fatalf("indexer check = %+v, want a missing-env error", result.Checks[0])
	}
}

func TestSourceCheckCMS(t *testing.T) {
	env := newSourceTestEnv(t, http.StatusOK)
	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "cms1",
		sources: env.sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if !result.OK || len(result.Checks) != 1 || result.Checks[0].Kind != "cms" {
		t.Fatalf("result = %+v", result)
	}
}

func TestSourceCheckAll(t *testing.T) {
	env := newSourceTestEnv(t, http.StatusOK)
	t.Setenv("TEST_PROWLARR_KEY", "test-key")
	t.Setenv("TEST_QB_USERNAME", "tester")
	t.Setenv("TEST_QB_PASSWORD", "secret")

	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		all:     true,
		sources: env.sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if len(result.Checks) != 3 {
		t.Fatalf("checks = %d, want 3 (one CMS + two BT probes)", len(result.Checks))
	}
	if !result.OK {
		t.Fatalf("result = %+v, want all ok", result)
	}
}

func TestSourceCheckUnknownSite(t *testing.T) {
	env := newSourceTestEnv(t, http.StatusOK)
	_, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "nope",
		sources: env.sources,
	})
	if err == nil || !strings.Contains(err.Error(), "cms:cms1") || !strings.Contains(err.Error(), "bt:bt") {
		t.Fatalf("error = %v, want available keys listed", err)
	}
}
