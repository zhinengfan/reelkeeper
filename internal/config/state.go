package config

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

// WriteState publishes a complete record. Only a replacement inherits the
// existing permissions. Exclusive creation must never overwrite a receipt.
func WriteState(path string, body []byte, exclusive bool) error {
	var old os.FileInfo
	if !exclusive {
		info, err := os.Lstat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if info != nil && !info.Mode().IsRegular() {
			return errors.New("expected a regular state file")
		}
		old = info
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(body); err == nil {
		err = preserveStateMode(f, old)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if exclusive {
		err = os.Link(f.Name(), path)
	} else {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	return libraryfile.SyncDir(dir)
}

func preserveStateMode(f *os.File, old os.FileInfo) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if old != nil && old.Mode().Perm() != info.Mode().Perm() {
		rklog.WarnPermissions("runtime_state", old.Mode())
		return f.Chmod(old.Mode().Perm())
	}
	rklog.WarnPermissions("runtime_state", info.Mode())
	return nil
}
