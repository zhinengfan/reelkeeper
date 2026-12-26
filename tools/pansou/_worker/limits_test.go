//go:build linux || darwin

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// Set hard limits only in a disposable process. The test runner still needs
// to write its own output and clean up the temporary directory.
func TestChildLimits(t *testing.T) {
	if os.Getenv("RK_TEST_LIMITS") == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestChildLimits$")
		cmd.Env = []string{"RK_TEST_LIMITS=1", "HOME=.", "TMPDIR=."}
		cmd.Dir = t.TempDir()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("resource checks failed: %v %s", err, out)
		}
		return
	}
	signal.Ignore(unix.SIGXFSZ)
	if err := limits(); err != nil {
		t.Fatal(err)
	}
	for resource, max := range map[int]uint64{unix.RLIMIT_CORE: 0, unix.RLIMIT_FSIZE: 0, unix.RLIMIT_NOFILE: 96, unix.RLIMIT_CPU: 10, unix.RLIMIT_DATA: 192 << 20} {
		if resource == unix.RLIMIT_DATA && runtime.GOOS != "linux" {
			continue
		}
		var got unix.Rlimit
		if err := unix.Getrlimit(resource, &got); err != nil || got.Cur > max || got.Max > max {
			t.Fatalf("bad resource limit %d", resource)
		}
	}
	if err := os.WriteFile("cache", []byte("example"), 0600); err == nil {
		t.Error("a plugin could grow a cache file")
	}
}
