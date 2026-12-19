// Platforms whose Go `syscall` package actually has Flock. Go also defines the
// `unix` tag on aix and solaris, but those ports do not implement Flock — using
// `unix` compiled fine on Linux and failed to build there, which is worse than
// the explicit "unsupported" fallback.
//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd || illumos

package rules

// Kernel advisory lock for the rule-document critical section.
//
// flock(2) is used because it gives exactly the property the write path needs:
// the lock belongs to the open file description, is released by close(2) or by
// process death, and cannot be released by anyone else. No timestamps, no PIDs,
// no unlink — those were the previous implementation's bugs.
//
// The lock file itself is opened O_CREATE|O_RDWR and left in place forever. Two
// waiters create it exactly once (O_CREATE is atomic); after that it is a stable
// rendezvous point, so unlinking races are structurally impossible.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// acquireFileLock opens path and takes an exclusive flock on it, retrying
// non-blocking attempts until wait elapses.
//
// Non-blocking + retry (instead of a blocking flock) is deliberate: LockWait is
// a real timeout the caller can report, and it keeps a wedged filesystem from
// parking the command forever inside the kernel.
func acquireFileLock(ctx context.Context, path string, wait time.Duration) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("rules: lock: open %q: %w", path, err)
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			file.Close()
			if errors.Is(err, syscall.ENOLCK) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
				return nil, fmt.Errorf("%w (flock %q failed: %v. The filesystem may lack advisory locking)",
					ErrLockUnsupported, path, err)
			}
			return nil, fmt.Errorf("rules: lock %q: %w", path, err)
		}
		if time.Now().After(deadline) {
			file.Close()
			if errors.Is(err, syscall.EINTR) {
				return nil, fmt.Errorf("rules: lock %q: %w", path, err)
			}
			return nil, fmt.Errorf("%w (%s, waited %s. Lock still held or flock unsupported)",
				ErrLocked, path, wait)
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// releaseFileLock drops the flock and closes the descriptor. Closing alone would
// be enough; LOCK_UN keeps the intent explicit and works on older kernels where
// close() and lock release were not guaranteed to be ordered for NFS clients.
func releaseFileLock(file *os.File) error {
	if file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()
	if unlockErr != nil && !errors.Is(unlockErr, syscall.EBADF) {
		return fmt.Errorf("rules: unlock: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("rules: close lock file: %w", closeErr)
	}
	return nil
}
