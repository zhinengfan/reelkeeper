//go:build linux

package pan

import (
	"fmt"
	"syscall"
)

// defaultFreeSpace reports the bytes available to an unprivileged writer on
// the filesystem containing path. Bavail (not Bfree) is the right number:
// Bfree includes the root-reserved blocks a normal process cannot use.
func defaultFreeSpace(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("statfs %q: %w", path, err)
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}
