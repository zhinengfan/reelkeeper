package main

import (
	"context"
	"strings"
	"testing"
)

func TestQueueScanTriggerIsWired(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	_, err := queueScanTrigger(context.Background(), &globalOptions{config: t.TempDir()}, "")
	if err == nil || !strings.Contains(err.Error(), "FNTV_TOKEN missing") {
		t.Fatalf("expected a missing FNTV token, got %v", err)
	}
}
