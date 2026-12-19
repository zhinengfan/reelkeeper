//go:build unix

package mediaprobe

import (
	"os"
	"syscall"
)

// deviceInode reads the device and inode from captured file info. They detect
// a candidate replaced between probing and hashing on platforms that expose
// them; os.SameFile needs a live FileInfo, which the evidence document cannot
// carry.
func deviceInode(info os.FileInfo) (device, inode uint64, ok bool) {
	if info == nil {
		return 0, 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(stat.Dev), uint64(stat.Ino), true
}
