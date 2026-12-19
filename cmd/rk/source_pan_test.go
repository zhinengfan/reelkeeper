package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newPanCheckSources writes a sources.yaml with one pan entry pointing at the
// stub PanSou server. The mount point is intentionally the real NAS-style
// path: whether it exists is machine-dependent, and --site pan must not fail
// just because the dev box has no rclone mounts.
func newPanCheckSources(t *testing.T, pansouURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sources.yaml")
	content := fmt.Sprintf(`pan:
  - key: quark
    provider: quark
    base: %s
    mount_root: /mnt/example-drive
`, pansouURL)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return path
}

func newPanSearchStub(t *testing.T, status int, body string) (*httptest.Server, *panStubRequest) {
	t.Helper()
	got := &panStubRequest{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/search" {
			t.Errorf("request = %s %s, want POST /api/search", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, got); err != nil {
			t.Errorf("decode PanSou request %q: %v", raw, err)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, got
}

type panStubRequest struct {
	KW         string   `json:"kw"`
	Res        string   `json:"res"`
	CloudTypes []string `json:"cloud_types"`
}

func TestSourceCheckPan(t *testing.T) {
	body := `{"code":0,"data":{"total":2,"merged_by_type":{"quark":[
		{"url":"https://drive.example/s/aaa","note":"剧名 4K","source":"plugin:sample"},
		{"url":"https://drive.example/s/bbb","note":"剧名 1080p","source":"tg:sample"}
	]}}}`
	server, got := newPanSearchStub(t, http.StatusOK, body)
	sources := newPanCheckSources(t, server.URL)

	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "pan",
		sources: sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if !result.OK {
		t.Fatalf("result = %+v, want ok", result)
	}
	if len(result.Checks) != 2 {
		t.Fatalf("checks = %d, want pan-search + pan-mount: %+v", len(result.Checks), result.Checks)
	}
	search, mounts := result.Checks[0], result.Checks[1]
	if search.Kind != "pan-search" || search.Site != "quark" || !search.OK {
		t.Errorf("search check = %+v", search)
	}
	if search.URL != server.URL || !strings.Contains(search.Detail, "results=2") {
		t.Errorf("search detail = %+v", search)
	}
	if mounts.Kind != "pan-mount" || !mounts.OK {
		t.Errorf("mount check = %+v", mounts)
	}
	if got.KW != "test" || got.Res != "merge" {
		t.Errorf("PanSou request = %+v, want kw=test res=merge", got)
	}
	if len(got.CloudTypes) != 1 || got.CloudTypes[0] != "quark" {
		t.Errorf("cloud_types = %v, want [quark]", got.CloudTypes)
	}
}

func TestSourceCheckPanBySiteKey(t *testing.T) {
	server, _ := newPanSearchStub(t, http.StatusOK, `{"code":0,"data":{"total":0,"merged_by_type":{}}}`)
	sources := newPanCheckSources(t, server.URL)

	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "quark",
		sources: sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if len(result.Checks) != 2 || result.Checks[0].Kind != "pan-search" {
		t.Fatalf("checks = %+v", result.Checks)
	}
}

func TestSourceCheckPanReportsSearchFailure(t *testing.T) {
	server, _ := newPanSearchStub(t, http.StatusOK, `{"code":5,"message":"upstream exploded"}`)
	sources := newPanCheckSources(t, server.URL)

	result, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "pan",
		sources: sources,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	if result.OK {
		t.Fatal("result.OK = true despite a code=5 search")
	}
	if result.Checks[0].OK || !strings.Contains(result.Checks[0].Error, "code 5") {
		t.Fatalf("search check = %+v", result.Checks[0])
	}
	if err := renderSourceCheck(result, false); err == nil {
		t.Fatal("renderSourceCheck returned nil despite a failed pan search")
	}
}

func TestSourceCheckPanWithoutPanEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sources.yaml")
	if err := os.WriteFile(path, []byte("cms: []\n"), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	_, err := collectSourceChecks(context.Background(), sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "pan",
		sources: path,
	})
	if err == nil || !strings.Contains(err.Error(), "no pan entries") {
		t.Fatalf("error = %v, want a no-pan-entries error", err)
	}
}
