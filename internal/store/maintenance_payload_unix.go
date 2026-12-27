//go:build unix

package store

import (
	"os"
	"syscall"
)

// PrivatePayloadFile rejects links to files shared with another directory.
func PrivatePayloadFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1 && info.Mode().IsRegular() && info.Mode().Perm() == 0600
}
