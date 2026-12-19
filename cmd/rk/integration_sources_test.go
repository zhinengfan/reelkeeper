//go:build integration

package main

import (
	"os"
	"testing"
)

// integrationSourcesPath returns the operator-supplied sources.yaml or skips.
// It never falls back to the shipped example: that file is for reading, not for
// dialing.
func integrationSourcesPath(t *testing.T) string {
	t.Helper()
	path := os.Getenv("RK_SOURCES")
	if path == "" {
		t.Skip("RK_SOURCES is not set; integration tests need an explicit sources.yaml " +
			"(configs/sources.example.yaml carries placeholders, not a reachable host list)")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("RK_SOURCES=%s is not readable: %v", path, err)
	}
	return path
}
