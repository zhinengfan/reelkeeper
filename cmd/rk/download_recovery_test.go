package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDBPreflightLegacyKeys(t *testing.T) {
	e := newWiringEnv(t)
	dbPath := filepath.Join(e.dir, "registry.db")
	createEmptyRegistry(t, e.dir)
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WIRING_QB_USER", "")
	raw := "bt:" + legacySite(e, "'  '", e.qb.URL) + legacySite(e, "one", e.qb.URL) + legacySite(e, "' one '", e.qb.URL)
	path := e.sourcesYAML(t, raw)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--json", "--json=false"} {
		out, err := runCLI(t, "--config", e.dir, flag, "db", "preflight")
		if err != nil || !strings.Contains(out, "missing key") || !strings.Contains(out, "duplicate key") ||
			!strings.Contains(out, "bt[0]") || !strings.Contains(out, "bt[2]") {
			t.Fatal("preflight omitted the missing or duplicate BT key", err)
		}
		if containsSecret(out) || strings.Contains(out, e.dir) || strings.Contains(out, e.qb.URL) {
			t.Fatal("preflight exposed a private setting")
		}
		if flag == "--json" {
			var report struct {
				Version int      `json:"schema"`
				Issues  []string `json:"legacy_bt_issues"`
			}
			if err := json.Unmarshal([]byte(out), &report); err != nil || report.Version != 4 || len(report.Issues) != 2 {
				t.Fatal("incomplete preflight report", err)
			}
		}
	}
	for file, want := range map[string][]byte{dbPath: before, path: original} {
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
			t.Fatal("preflight changed the registry or configuration")
		}
	}
	if entries, err := os.ReadDir(e.dir); err != nil || len(entries) != 2 {
		t.Fatal("preflight created files")
	}
}
