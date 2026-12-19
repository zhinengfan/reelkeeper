//go:build integration

// Opt-in proof against the real services:
//
//	go test -tags integration -run TestIntegration -v ./internal/source/pan/
//
// Set PANSOU_BASE to a service you are allowed to query.
package pan

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestIntegrationPanSouSearch(t *testing.T) {
	base := os.Getenv("PANSOU_BASE")
	if base == "" {
		t.Skip("PANSOU_BASE is not set")
	}

	// Retry intermittent upstream failures in this opt-in test only.
	var results []Result
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		client := New(Config{Base: base, Timeout: 45 * time.Second})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		results, lastErr = client.Search(ctx, "黑暗荣耀", 0)
		cancel()
		if lastErr == nil && len(results) > 0 {
			break
		}
		t.Logf("attempt %d: results=%d", attempt, len(results))
		if attempt < 3 {
			time.Sleep(2 * time.Second)
		}
	}
	if lastErr != nil {
		t.Fatal("PanSou search failed")
	}
	if len(results) < 5 {
		t.Fatalf("results = %d, want >= 5", len(results))
	}

	t.Logf("results=%d", len(results))
}

func TestIntegrationDetectMounts(t *testing.T) {
	mounts, err := DetectMounts()
	if errors.Is(err, ErrMountsUnsupported) {
		t.Skipf("mount detection unsupported on this platform: %v", err)
	}
	if err != nil {
		t.Fatalf("DetectMounts: %v", err)
	}
	t.Logf("found %d fuse.rclone mount(s)", len(mounts))
}
