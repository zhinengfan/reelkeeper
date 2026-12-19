//go:build !(linux || darwin || dragonfly || freebsd || netbsd || openbsd || illumos)

package rules

// No advisory-lock primitive on this platform: every platform without a usable
// Flock in Go's `syscall` package — windows, plan9, js/wasm, wasip1, and the
// unix ports that never implemented it (aix, solaris). Refusing is the honest
// behaviour: guessing ownership from mtime/PID let two writers into the critical
// section, and a silent "no locking" fallback would be the same bug with less
// code. Hand edits are unaffected (they never take the lock); only the CLI
// writers (`rk rules apply`, `rk rules rollback`, `rk rules add`, `rk match
// confirm`) return ErrLockUnsupported here.

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"
)

// acquireFileLock reports that this platform has no supported kernel lock.
func acquireFileLock(ctx context.Context, path string, _ time.Duration) (*os.File, error) {
	return nil, fmt.Errorf("%w (%s/%s). Edit rules manually or use a system with flock",
		ErrLockUnsupported, runtime.GOOS, runtime.GOARCH)
}

// releaseFileLock is a no-op because acquireFileLock never returns a file.
func releaseFileLock(_ *os.File) error { return nil }
