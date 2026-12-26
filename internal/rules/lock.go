package rules

// Short cross-process critical section for rule-document writes: one config
// directory; every write path holds the lock for the whole read-modify-write.
// Mechanism: flock/LOCK_EX on `<dir>/.rules.lock`, released by closing the
// descriptor — including on exit or kill. The file is never removed and no
// timestamp/PID heuristic owns it: a stopped holder keeps the lock, waiters
// never unlink (an old "stale"-removal let two writers in at once).
// Unsupported platforms get ErrLockUnsupported, never silent non-exclusion.
// Not a guarantee against hand edits — an editor never takes the lock: the
// re-check detects and refuses, never silently overwrites. On non-flock
// filesystems (some SMB/CIFS, FUSE) writes are not serialised; fix the fs.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// LockName is the lock file kept next to the documents. It is never removed, so
// its presence means nothing by itself: only the kernel lock on it matters.
const LockName = ".rules.lock"

// LockWait is how long a writer waits for the lock before giving up. It is a
// variable so tests can shorten it; production keeps it generous enough to ride
// out a slow fsync on a loaded machine (a rules write is still milliseconds).
var LockWait = 10 * time.Second

// ErrLocked means another process holds the lock for this config directory.
var ErrLocked = errors.New("another process is writing to the rules directory")

// ErrLockUnsupported means this platform has no advisory-lock primitive this
// package is willing to rely on; rule writes refuse rather than race.
var ErrLockUnsupported = errors.New("cross-process locking of rule files is unsupported on this platform")

// Lock is one held critical section. Release with Unlock (safe to call twice).
type Lock struct {
	path string
	file *os.File
	held bool
}

// LockDir acquires the config directory's write lock, waiting up to LockWait.
func LockDir(dir string) (*Lock, error) {
	return LockDirContext(context.Background(), dir)
}

// LockDirContext stops waiting when the command is interrupted.
func LockDirContext(ctx context.Context, dir string) (*Lock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("rules: lock: config dir is empty")
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("rules: lock: create %q: %w", dir, err)
	}
	path := filepath.Join(dir, LockName)
	file, err := acquireFileLock(ctx, path, LockWait)
	if err != nil {
		return nil, err
	}
	return &Lock{path: path, file: file, held: true}, nil
}

// Unlock releases the critical section by closing the descriptor that holds the
// kernel lock. It never removes the lock file: another writer may already have
// acquired it, and unlinking would hand the path to a third writer.
func (l *Lock) Unlock() error {
	if l == nil || !l.held {
		return nil
	}
	l.held = false
	return releaseFileLock(l.file)
}

// withLock runs fn inside the critical section.
func withLock(dir string, fn func(lock *Lock) error) error {
	lock, err := LockDir(dir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	if _, err := config.Generation(dir); err != nil {
		return err
	}
	return fn(lock)
}
