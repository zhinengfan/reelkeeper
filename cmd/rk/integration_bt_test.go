//go:build integration

// Acceptance item 12: "rk source check --site bt" against the real Prowlarr
// and qBittorrent must report ok.
//
// Run with:
//
//	RK_SOURCES=/path/to/sources.yaml PROWLARR_API_KEY=... \
//	  go test -tags integration -run TestIntegrationSourceCheckBT -v ./cmd/rk/
package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestIntegrationSourceCheckBT(t *testing.T) {
	sourcesPath := integrationSourcesPath(t)
	if os.Getenv("PROWLARR_API_KEY") == "" {
		t.Skip("PROWLARR_API_KEY is not set; skipping the real source check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	result, err := collectSourceChecks(ctx, sourceCheckTestCommand(t), &sourceCheckOptions{
		site:    "prowlarr",
		sources: sourcesPath,
		timeout: 90 * time.Second,
	})
	if err != nil {
		t.Fatalf("collectSourceChecks: %v", err)
	}
	for _, check := range result.Checks {
		t.Logf("%s %s ok=%v %dms %s%s", check.Kind, check.Site, check.OK, check.LatencyMS, check.Detail, check.Error)
	}
	if !result.OK {
		t.Fatalf("real source check failed: %+v", result)
	}
	if len(result.Checks) != 2 {
		t.Fatalf("checks = %d, want indexer + downloader", len(result.Checks))
	}
	for _, check := range result.Checks {
		if !check.OK {
			t.Fatalf("%s check failed: %s", check.Kind, check.Error)
		}
	}
}
