package main

import (
	"strings"
	"testing"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

// TestParseLogLevel pins the flag's vocabulary: it is exactly the logger's
// own wire names, case- and space-insensitive, and anything else is refused
// before a round can run with an unreadable level.
func TestParseLogLevel(t *testing.T) {
	cases := []struct {
		in   string
		want rklog.Level
	}{
		{"debug", rklog.LevelDebug},
		{"info", rklog.LevelInfo},
		{"warn", rklog.LevelWarn},
		{"error", rklog.LevelError},
		{"INFO", rklog.LevelInfo},
		{" Warn ", rklog.LevelWarn},
	}
	for _, tc := range cases {
		got, err := parseLogLevel(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseLogLevel(%q) = %v/%v, want %v", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "verbose", "trace", "3"} {
		if _, err := parseLogLevel(bad); err == nil {
			t.Errorf("parseLogLevel(%q) = nil error, want refusal", bad)
		}
	}
}

// TestLogLevelFlagIsPersistentAndDefaulted pins that --log-level is a global
// flag with the info default: every subcommand inherits it, and the default
// keeps the pre-flag behavior (info and above) for operators who never set it.
func TestLogLevelFlagIsPersistentAndDefaulted(t *testing.T) {
	root := newRootCmd()
	flag := root.PersistentFlags().Lookup("log-level")
	if flag == nil {
		t.Fatal("rk has no --log-level persistent flag")
	}
	if flag.DefValue != "info" {
		t.Errorf("--log-level default = %q, want info", flag.DefValue)
	}
	// An invalid level is refused before the command body runs: no round can
	// start with a level the logger cannot map.
	out, err := runCLI(t, "--log-level", "verbose", "status", "--config", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "--log-level") {
		t.Fatalf("err = %v, want the flag refused before the command runs (output: %s)", err, out)
	}
}
