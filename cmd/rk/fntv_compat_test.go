package main

import (
	"strings"
	"testing"
)

// TestHelpUsesFNTVName: the ops commands must not advertise
// the old spelling anymore.
func TestHelpUsesFNTVName(t *testing.T) {
	for _, args := range [][]string{
		{"scan", "--help"},
		{"scan", "trigger", "--help"},
		{"library", "sync", "--help"},
	} {
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("rk %s: %v", strings.Join(args, " "), err)
		}
		if strings.Contains(out, "FLYNIU") {
			t.Errorf("rk %s still mentions FLYNIU:\n%s", strings.Join(args, " "), out)
		}
	}
	if out, err := runCLI(t, "scan", "trigger", "--help"); err != nil {
		t.Fatalf("rk scan trigger --help: %v", err)
	} else if !strings.Contains(out, "FNTV_TOKEN") || !strings.Contains(out, "fntv.base") {
		t.Errorf("rk scan trigger --help does not document the current names:\n%s", out)
	}
	if out, err := runCLI(t, "library", "sync", "--help"); err != nil {
		t.Fatalf("rk library sync --help: %v", err)
	} else if !strings.Contains(out, "FNTV_TOKEN") || !strings.Contains(out, "FNTV_BASE") {
		t.Errorf("rk library sync --help does not document the current names:\n%s", out)
	}
}
