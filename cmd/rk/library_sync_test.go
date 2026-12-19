package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
)

// writeLibrarySources writes the minimal sources.yaml that carries fntv.base.
func writeLibrarySources(t *testing.T, dir, base string) string {
	t.Helper()
	path := filepath.Join(dir, "sources.yaml")
	body := fmt.Sprintf("fntv:\n  base: %s\n  media_root: /tmp/reelkeeper-test-media\ntoken: \"\"\n", base)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return path
}

// clearFNTvEnv neutralises the two base variables (current and legacy alias) so each
// subtest sees only the layer it sets.
func clearFNTvEnv(t *testing.T) {
	t.Helper()
	t.Setenv("FNTV_BASE", "")
	t.Setenv("FLYNIU_BASE", "")
}

// Acceptance #7: --base > FNTV_BASE > sources.yaml's fntv.base > error out.
func TestResolveLibraryBasePrecedence(t *testing.T) {
	dir := t.TempDir()
	writeLibrarySources(t, dir, "http://legacy-host-16.example:8005")
	global := &globalOptions{config: dir}

	t.Run("flag wins over env and sources.yaml", func(t *testing.T) {
		clearFNTvEnv(t)
		t.Setenv("FNTV_BASE", "http://legacy-host-2.example:8005")
		base, warnings, err := resolveLibraryBase("http://legacy-host-3.example:8005", "tok", global)
		if err != nil {
			t.Fatalf("resolveLibraryBase: %v", err)
		}
		if base != "http://legacy-host-3.example:8005" {
			t.Fatalf("base = %q, want the --base flag", base)
		}
		if len(warnings) != 0 {
			t.Fatalf("warnings = %v, want none", warnings)
		}
	})

	t.Run("FNTV_BASE wins over sources.yaml", func(t *testing.T) {
		clearFNTvEnv(t)
		t.Setenv("FNTV_BASE", "http://legacy-host-2.example:8005")
		base, _, err := resolveLibraryBase("", "tok", global)
		if err != nil {
			t.Fatalf("resolveLibraryBase: %v", err)
		}
		if base != "http://legacy-host-2.example:8005" {
			t.Fatalf("base = %q, want FNTV_BASE", base)
		}
	})

	t.Run("sources.yaml fntv.base is used when flag and env are empty", func(t *testing.T) {
		clearFNTvEnv(t)
		base, _, err := resolveLibraryBase("", "tok", global)
		if err != nil {
			t.Fatalf("resolveLibraryBase: %v", err)
		}
		if base != "http://legacy-host-16.example:8005" {
			t.Fatalf("base = %q, want sources.yaml fntv.base", base)
		}
	})

	t.Run("no source at all is an error, never loopback", func(t *testing.T) {
		clearFNTvEnv(t)
		empty := t.TempDir()
		base, _, err := resolveLibraryBase("", "tok", &globalOptions{config: empty})
		if err == nil {
			t.Fatalf("resolveLibraryBase returned base=%q, want an error when no address is configured", base)
		}
		if !strings.Contains(err.Error(), "set --base, FNTV_BASE or fntv.base") {
			t.Fatalf("error = %v, want the missing-address explanation", err)
		}
		if strings.Contains(err.Error(), "127.0.0.1:8005") && !strings.Contains(err.Error(), "no default loopback") {
			t.Fatalf("error = %v, want no loopback default", err)
		}
	})

	// No token means no request: the address is irrelevant and the command must
	// keep degrading gracefully instead of failing on configuration.
	t.Run("no token needs no address", func(t *testing.T) {
		clearFNTvEnv(t)
		empty := t.TempDir()
		base, _, err := resolveLibraryBase("", "", &globalOptions{config: empty})
		if err != nil || base != "" {
			t.Fatalf("resolveLibraryBase(no token) = (%q, %v), want (\"\", nil)", base, err)
		}
	})
}

// Acceptance #7 through the CLI: with only FNTV_TOKEN set, a missing address is
// a clear error rather than a silent request to the container's own loopback.
func TestLibrarySyncWithoutAddressFails(t *testing.T) {
	clearFNTvEnv(t)
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-046")
	t.Setenv("FLYNIU_TOKEN", "")

	dir := t.TempDir()
	out, err := runCLI(t, "library", "sync", "--config", dir)
	if err == nil {
		t.Fatalf("rk library sync without any address succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "set --base, FNTV_BASE or fntv.base") {
		t.Fatalf("error = %v, want the missing-address explanation", err)
	}
}

// Acceptance #8 (plus §4.4): the unmatched records are visible in both the
// --json warnings array and the text output.
func TestLibrarySyncReportsWarningsInJSONAndText(t *testing.T) {
	clearFNTvEnv(t)
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-046")
	t.Setenv("FLYNIU_TOKEN", "")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = w.Write([]byte(`{"code":0,"data":{"favorite":0,"movie":0,"tv":5,"total":5}}`))
		case "/v/api/v1/favorite/list":
			_, _ = w.Write([]byte(`{"code":0,"data":{"total":0,"list":[]}}`))
		case "/v/api/v1/play/list":
			// Real play/list shape: data is a bare array, no tmdb id anywhere.
			_, _ = w.Write([]byte(`{"code":0,"data":[{"guid":"00000000000000000000000000000002",` +
				`"type":"Episode","tv_title":"示例剧集3","title":"风起时","parent_guid":"p1",` +
				`"parent_title":"","trim_id":null,"imdb_id":"","season_number":1,` +
				`"episode_number":1,"watched":0,"watched_ts":0}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// The address comes from sources.yaml (no --base, no FNTV_BASE): this is the
	// deployment path this test is about. rules.yaml is present so the only
	// warnings in the run are the sync's own.
	dir := t.TempDir()
	writeLibrarySources(t, dir, server.URL)
	for name, body := range map[string]string{
		"rules.yaml":       cliRules,
		"corrections.yaml": "corrections: []\n",
		"hooks.yaml":       cliHooks,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	jsonOut, err := runCLI(t, "library", "sync", "--config", dir, "--json")
	if err != nil {
		t.Fatalf("rk library sync --json: %v\n%s", err, jsonOut)
	}
	var result lifecycle.SyncResult
	if err := json.Unmarshal([]byte(jsonOut), &result); err != nil {
		t.Fatalf("decode JSON: %v\noutput:\n%s", err, jsonOut)
	}
	if result.Records != 1 {
		t.Fatalf("records = %d, want 1 (the play record was parsed)", result.Records)
	}
	if len(result.Warnings) == 0 {
		t.Fatalf("warnings = [], want the unmatched show and the missing count\n%s", jsonOut)
	}
	joined := strings.Join(result.Warnings, "\n")
	if !strings.Contains(joined, "示例剧集3") || !strings.Contains(joined, "00000000000000000000000000000002") {
		t.Fatalf("warnings = %v, want the tv_title and the guid", result.Warnings)
	}
	if !strings.Contains(joined, "without tmdb_id") {
		t.Fatalf("warnings = %v, want the missing-tmdb_id count", result.Warnings)
	}
	if !strings.Contains(jsonOut, `"warnings": [`) {
		t.Fatalf("JSON has no warnings array:\n%s", jsonOut)
	}

	textOut, err := runCLI(t, "library", "sync", "--config", dir)
	if err != nil {
		t.Fatalf("rk library sync (text): %v\n%s", err, textOut)
	}
	if !strings.Contains(textOut, "示例剧集3") {
		t.Fatalf("text output does not name the unmatched show:\n%s", textOut)
	}
	if !strings.Contains(textOut, "without tmdb_id") {
		t.Fatalf("text output does not carry the missing-tmdb_id warning:\n%s", textOut)
	}
	if !strings.Contains(textOut, "warnings=2") {
		t.Fatalf("text output does not summarise the warnings:\n%s", textOut)
	}
	if !strings.Contains(textOut, "records=1") {
		t.Fatalf("text output does not report the parsed record:\n%s", textOut)
	}
}
