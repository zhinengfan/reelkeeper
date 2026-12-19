//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestIntegrationStatus(t *testing.T) {
	dataDir := os.Getenv("RK_DATA_DIR")
	if os.Getenv("RK_SEED_STATUS_FIXTURE") == "1" {
		dataDir = t.TempDir()
		t.Setenv("FNTV_BASE", "")
		t.Setenv("FLYNIU_BASE", "")
		t.Setenv("RK_SOURCES", "")
		t.Setenv("FNTV_TOKEN", "")
		t.Setenv("FLYNIU_TOKEN", "")
		seedIntegrationStatusRegistry(t, filepath.Join(dataDir, "registry.db"))
	} else if !filepath.IsAbs(dataDir) {
		t.Skip("set RK_DATA_DIR to an absolute directory or RK_SEED_STATUS_FIXTURE=1 for a temporary registry")
	}
	dbPath := filepath.Join(dataDir, "registry.db")
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("check registry: %v", err)
	}

	sourcesPath := os.Getenv("RK_SOURCES")
	if sourcesPath == "" {
		sourcesPath = filepath.Join(dataDir, "sources.yaml")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	report, err := collectStatus(ctx, statusOptions{
		dbPath:      dbPath,
		sourcesPath: sourcesPath,
		timeout:     3 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectStatus on real registry %s: %v", dbPath, err)
	}

	var human, jsonOut bytes.Buffer
	if err := renderStatus(&human, report, false, true); err != nil {
		t.Fatalf("render human: %v", err)
	}
	if err := renderStatus(&jsonOut, report, true, false); err != nil {
		t.Fatalf("render JSON: %v", err)
	}
	t.Logf("rk status (real registry %s, %d titles, %d pending decisions):\n%s",
		dbPath, report.Titles.Total, report.Queue.Total, human.String())
	t.Logf("JSON document: %d bytes; fntv base=%q reachable=%t token_configured=%t",
		jsonOut.Len(), report.FNTV.Base, report.FNTV.Reachable, report.FNTV.TokenConfigured)

	if os.Getenv("RK_SEED_STATUS_FIXTURE") == "1" && (report.Titles.Total != 4 || report.FNTV.HealthChecked) {
		t.Fatalf("expected four fixture titles without an external health probe")
	}
	if report.Titles.Total == 0 {
		t.Log("registry is empty; schema and queries still executed successfully")
	}
	if !report.Sources.Loaded {
		t.Logf("sources.yaml not loaded at %s (source health block is empty)", sourcesPath)
	}
	if report.FNTV.HealthChecked && !report.FNTV.Reachable {
		t.Logf("real 飞牛 /health is unreachable: %s", report.FNTV.Error)
	}
}

// seedIntegrationStatusRegistry writes a small but real dataset through the
// same store methods rk uses at runtime.
func seedIntegrationStatusRegistry(t *testing.T, dbPath string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open %s: %v", dbPath, err)
	}
	defer st.Close()

	seed := []struct {
		tmdbID int64
		state  registry.State
	}{
		{1001, registry.StateDiscovered},
		{1002, registry.StateMatched},
		{1003, registry.StateAvailable},
		{1004, registry.StateWatching},
	}
	for _, row := range seed {
		title := &registry.Title{TMDBID: row.tmdbID, MediaType: "tv", State: row.state}
		if err := st.CreateTitle(ctx, title); err != nil {
			t.Fatalf("CreateTitle(%d): %v", row.tmdbID, err)
		}
	}
	if _, err := st.PushDecision(ctx, "no_source", map[string]any{"title": "integration"}); err != nil {
		t.Fatalf("PushDecision: %v", err)
	}
	if err := st.AppendEvent(ctx, "title.available", map[string]any{"tmdb_id": 1003}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
}

// TestIntegrationFNTVSignatureAccepted proves appendix A against the real
// server without a login token: 飞牛 validates the signature first, then
// rejects the dummy token with {"code":-2,"msg":"Auth Failed"}. A wrong
// signature would return {"code":5000,"msg":"invalid sign"} instead. The dummy
// token is deliberately invalid, so the POST scanall cannot trigger a scan.
//
// Run with:
//
//	go test -tags integration -run TestIntegrationFNTVSignatureAccepted -v ./cmd/rk/
func TestIntegrationFNTVSignatureAccepted(t *testing.T) {
	base := os.Getenv("FNTV_BASE")
	if base == "" {
		// Only an explicitly supplied sources.yaml is consulted; the shipped
		// example has placeholders, so it can never point at a real 飞牛.
		if sourcesPath := os.Getenv("RK_SOURCES"); sourcesPath != "" {
			if sources, err := config.LoadSources(sourcesPath); err == nil {
				base = sources.FNTv.Base
			}
		}
	}
	if base == "" {
		t.Skip("no fntv base (set FNTV_BASE or RK_SOURCES; the shipped example has placeholders)")
	}
	if err := fntv.SigningFromEnv().Err(); err != nil {
		t.Skip(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := fntv.New(fntv.Config{
		BaseURL: base,
		Token:   "rk-invalid-token-signature-check", // Deliberately invalid.
		Timeout: 3 * time.Second,
	})
	health, err := client.Health(ctx)
	if err != nil || health == nil || !health.OK {
		t.Skipf("real 飞牛 at %s is unreachable: %v", base, err)
	}

	if _, err := client.LibraryCount(ctx); !errors.Is(err, fntv.ErrAuthFailed) {
		t.Fatalf("GET /mdb/list signature rejected (want Auth Failed, got %v)", err)
	}
	t.Log("GET /v/api/v1/mdb/list: signature accepted, dummy token rejected with Auth Failed")

	if err := client.ScanAll(ctx); !errors.Is(err, fntv.ErrAuthFailed) {
		t.Fatalf("POST /mdb/scanall signature rejected (want Auth Failed, got %v)", err)
	}
	t.Log("POST /v/api/v1/mdb/scanall (empty body): signature accepted, dummy token rejected with Auth Failed")
}
