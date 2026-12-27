//go:build unix

package store

import (
	"os"
	"syscall"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

// PrivatePayloadFile rejects links to files shared with another directory.
func PrivatePayloadFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || !info.Mode().IsRegular() {
		return false
	}
	rklog.WarnPermissions("downloads", info.Mode())
	return true
}
