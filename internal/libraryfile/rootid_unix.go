//go:build unix

package libraryfile

import (
	"os"
	"syscall"
)

// rootDeviceInode reads the device and inode from the captured file info. They are the
// portable-enough way to tell "the same configured media root" from "the same
// spelling now pointing at another directory" across two processes (a plan
// written by one run and applied by another): os.SameFile needs a live FileInfo,
// which cannot be carried in a file.
func rootDeviceInode(info os.FileInfo) (device, inode uint64, ok bool) {
	if info == nil {
		return 0, 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(stat.Dev), uint64(stat.Ino), true
}

func singleLink(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
