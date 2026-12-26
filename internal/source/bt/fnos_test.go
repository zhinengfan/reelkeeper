package bt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeFNOSCLI(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fnos-cli"), []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestFNOSReadOnlyProbe(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		ok          bool
	}{
		{"empty", `{"tasks":[],"stats":{}}`, true},
		{"body", `{"result":"succ","data":{"body":{"tasks":[{"id":42}]}}}`, true},
		{"rsp", `{"result":"succ","data":{"rsp":{"code":200,"body":{"tasks":[]}}}}`, true},
		{"block", `{"result":"succ","data":{"block":{"total_size":12,"offset":0,"data":"{\"tasks\":[]}"}}}`, true},
		{"partial block", `{"result":"succ","data":{"block":{"total_size":120,"offset":0,"data":"{\"tasks\":[]}"}}}`, false},
		{"middle block", `{"result":"succ","data":{"block":{"total_size":12,"offset":8,"data":"{\"tasks\":[]}"}}}`, false},
		{"hidden error", `{"data":{"rsp":{"body":{"data":{"body":{"result":"fail","tasks":[]}}}}}}`, false},
		{"rejected", `{"result":"fail","data":{"body":{"tasks":[]}},"errmsg":"private-response"}`, false},
		{"business error", `{"code":403,"body":{"tasks":[]}}`, false},
		{"engine errors", `{"tasks":[],"errors":[{"msg":"private-response"}]}`, false},
		{"wrong endpoint", `{"ids":[10],"errs":[]}`, false},
		{"missing list", `{"result":"succ","data":{}}`, false},
		{"null", `{"tasks":null}`, false},
		{"invalid", `{"tasks":[]} private-response`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RK_UNIT_PRIVATE", "sensitive")
			fakeFNOSCLI(t, fmt.Sprintf(`
[ "$*" = "--profile device --host unit.example --port 5667 --scheme https download ls" ]
[ -z "${RK_UNIT_PRIVATE:-}" ]
printf '%%s' '%s'`, tc.reply))
			c, err := NewFNOS(FNOSConfig{Profile: "device", URL: "https://unit.example:5667"})
			if err != nil {
				t.Fatal(err)
			}
			err = c.Probe(context.Background())
			if (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), "private-response") {
				t.Fatalf("probe error %v", err)
			}
		})
	}
}

func TestFNOSProfileAndProcessFailures(t *testing.T) {
	for _, cfg := range []FNOSConfig{
		{}, {Profile: "--other"}, {Profile: "bad/name"},
		{Profile: "test", URL: "https://user@unit.example/"},
		{Profile: "test", URL: "https://unit.example/path"},
		{Profile: "test", URL: "http://unit.example/?key=private"},
	} {
		if _, err := NewFNOS(cfg); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("unsafe profile or target accepted")
		}
	}
	c, err := NewFNOS(FNOSConfig{Profile: "test", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("no binary", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if err := c.Probe(context.Background()); !errors.Is(err, ErrFNOSCLIUnavailable) {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("rejected", func(t *testing.T) {
		fakeFNOSCLI(t, `echo '{"tasks":[]}'
echo "private-response" >&2
exit 1`)
		if err := c.Probe(context.Background()); err == nil || strings.Contains(err.Error(), "private-response") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		fakeFNOSCLI(t, "exec /bin/sleep 3")
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := c.Probe(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout: %v", err)
		}
	})
}
