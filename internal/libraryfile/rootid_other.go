//go:build !unix

package libraryfile

import "os"

// rootDeviceInode is unavailable off Unix. A plan then carries no root identity,
// and the apply/rollback steps fall back to comparing the configured paths and to
// the live RootGuard checks (which still run inside each process).
func rootDeviceInode(os.FileInfo) (device, inode uint64, ok bool) {
	return 0, 0, false
}
func singleLink(os.FileInfo) bool { return false }
