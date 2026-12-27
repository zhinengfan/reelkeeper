//go:build linux || darwin

package store

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

func ProbeSnapshotStorage(dir string) error {
	target := filepath.Join(dir, "db-snapshots")
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		target = dir
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("expected a snapshot directory")
	} else {
		rklog.WarnPermissions("snapshots", info.Mode())
	}
	tmp, err := os.MkdirTemp(target, ".rk-test-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	f, err := os.CreateTemp(tmp, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	other, err := os.Open(f.Name())
	if err != nil {
		return err
	}
	defer other.Close()
	if err = unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		return errors.New("snapshot locking unavailable")
	}
	if err = markSnapshot(f); err != nil {
		return err
	}
	if n, err := unix.Fgetxattr(int(f.Fd()), ownerKey, make([]byte, 512)); err != nil || n < 1 {
		return errors.New("snapshot attributes unavailable")
	}
	return f.Sync()
}
