//go:build linux

package lifecycle

import (
	"fmt"
	"syscall"
)

// filesystemUsage reports total/free/used bytes of the filesystem containing
// path. Free uses Bavail (blocks available to an unprivileged writer), not
// Bfree (which includes root-reserved blocks).
func filesystemUsage(path string) (total, free, used int64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, 0, fmt.Errorf("statfs %q: %w", path, err)
	}
	blockSize := int64(stat.Bsize)
	total = int64(stat.Blocks) * blockSize
	free = int64(stat.Bavail) * blockSize
	used = (int64(stat.Blocks) - int64(stat.Bfree)) * blockSize
	return total, free, used, nil
}
