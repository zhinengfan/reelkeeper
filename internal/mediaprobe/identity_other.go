//go:build !unix

package mediaprobe

import "os"

// deviceInode is unavailable off Unix. The evidence then carries no
// device/inode, and change detection falls back to size and mtime.
func deviceInode(os.FileInfo) (device, inode uint64, ok bool) {
	return 0, 0, false
}
