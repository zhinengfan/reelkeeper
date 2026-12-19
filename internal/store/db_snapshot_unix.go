//go:build linux || darwin

package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const rotationKey = "user.reelkeeper.replaces"
const ownerKey = "user.reelkeeper.snapshot"

func identity(info os.FileInfo, id string) string {
	return fmt.Sprintf("rk1-%d-%s", info.Sys().(*syscall.Stat_t).Ino, id)
}

func markSnapshot(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	id := strings.TrimPrefix(info.Name(), ".pending-")
	return unix.Fsetxattr(int(file.Fd()), ownerKey, []byte(identity(info, id)), unix.XATTR_CREATE)
}

func digest(file *os.File) (string, error) {
	h := sha256.New()
	_, err := io.Copy(h, file)
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

func (r *SnapshotReport) publish(file *os.File, size int64, old *Snapshot, dirFD int) error {
	sum, err := digest(file)
	if err != nil {
		return err
	}
	id := strings.TrimPrefix(filepath.Base(file.Name()), ".pending-")
	info, err := file.Stat()
	if err != nil {
		return err
	}
	created := time.Now().UTC()
	suffix := fmt.Sprintf("%d-%s.db", created.UnixNano(), sum)
	seal := identity(info, id) + "-" + suffix
	if err = unix.Fsetxattr(int(file.Fd()), ownerKey, []byte(seal), unix.XATTR_REPLACE); err != nil {
		return err
	}
	if old != nil {
		if created.Sub(old.CreatedAt) < snapshotProtection {
			return errors.New("snapshot still protected from rotation")
		}
		if err = unix.Fsetxattr(int(file.Fd()), rotationKey, []byte(filepath.Base(old.Path)), unix.XATTR_CREATE); err != nil {
			return err
		}
	}
	if err = file.Sync(); err != nil {
		return err
	}
	name := filepath.Join(r.Directory, id+"-"+suffix)
	if old == nil {
		if err = os.Link(file.Name(), name); err != nil {
			return err
		}
	} else {
		staged := filepath.Join(r.Directory, ".rotating-"+filepath.Base(old.Path)+".tmp")
		if _, err = os.Lstat(staged); !os.IsNotExist(err) {
			return errors.New("temporary rotation path occupied, left files in place")
		}
		if err = os.Rename(old.Path, staged); err != nil {
			return err
		}
		if err = unix.Fsync(dirFD); err == nil {
			err = os.Link(file.Name(), name)
		}
		if err != nil {
			return errors.Join(err, os.Rename(staged, old.Path))
		}
		if err = unix.Fsync(dirFD); err != nil {
			return err
		}
		if err = os.Remove(staged); err != nil {
			return err
		}
		r.Snapshots = r.Snapshots[1:]
		r.UsedBytes -= old.Bytes
	}
	s := Snapshot{Path: name, CreatedAt: created, Bytes: size}
	r.Created = &s
	r.Snapshots = append(r.Snapshots, s)
	r.UsedBytes += size
	return nil
}

func sealedSnapshot(path, id, seal string, info os.FileInfo) (Snapshot, bool) {
	tail, ok := strings.CutPrefix(seal, identity(info, id)+"-")
	if !ok {
		return Snapshot{}, false
	}
	stamp, sum, _ := strings.Cut(tail, "-")
	ns, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || ns <= 0 || strconv.FormatInt(ns, 10) != stamp {
		return Snapshot{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return Snapshot{}, false
	}
	defer f.Close()
	hash, err := digest(f)
	if err != nil || hash+".db" != sum {
		return Snapshot{}, false
	}
	return Snapshot{Path: filepath.Join(filepath.Dir(path), id+"-"+tail), CreatedAt: time.Unix(0, ns).UTC(), Bytes: info.Size()}, true
}

func (r *SnapshotReport) scan(list bool, dirFD int) error {
	entries, err := os.ReadDir(r.Directory)
	if err != nil {
		return err
	}
	var staged Snapshot
	var stagedPath string
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(r.Directory, name)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		unknown := fmt.Errorf("cannot verify snapshot ownership or contents, inspect %s", path)
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return unknown
		}
		if original, ok := strings.CutPrefix(name, ".rotating-"); ok {
			if stagedPath != "" || !strings.HasSuffix(original, ".tmp") {
				return unknown
			}
			stagedPath = path
			name = strings.TrimSuffix(original, ".tmp")
		}
		pending := strings.HasPrefix(name, ".pending-") && path != stagedPath
		id, _, _ := strings.Cut(strings.TrimPrefix(name, ".pending-"), "-")
		var buf [192]byte
		n, err := unix.Lgetxattr(path, ownerKey, buf[:])
		if err != nil {
			return unknown
		}
		owner := identity(info, id)
		seal := string(buf[:n])
		if pending && name != ".pending-"+id {
			return unknown
		}
		linked := false
		if !pending || seal != owner {
			snapshot, ok := sealedSnapshot(path, id, seal, info)
			if !ok {
				return unknown
			}
			if !pending {
				if filepath.Join(r.Directory, name) != snapshot.Path {
					return unknown
				}
				if path == stagedPath {
					staged = snapshot
					continue
				}
				r.Snapshots = append(r.Snapshots, snapshot)
				r.UsedBytes += snapshot.Bytes
				continue
			}
			published, err := os.Lstat(snapshot.Path)
			if err == nil {
				if !os.SameFile(info, published) {
					return unknown
				}
				linked = true
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		if !list {
			if err = os.Remove(path); err != nil {
				return err
			}
		} else if !linked {
			r.UsedBytes += info.Size()
		}
	}
	if stagedPath != "" {
		if err = r.recoverRotation(staged, stagedPath, list, dirFD); err != nil {
			return err
		}
	}
	sort.Slice(r.Snapshots, func(i, j int) bool { return r.Snapshots[i].CreatedAt.Before(r.Snapshots[j].CreatedAt) })
	return nil
}

func (r *SnapshotReport) recoverRotation(old Snapshot, staged string, list bool, dirFD int) error {
	if _, err := os.Lstat(old.Path); !os.IsNotExist(err) {
		return errors.New("original rotation path occupied, left files in place")
	}
	switch len(r.Snapshots) {
	case snapshotLimit - 1:
		if list {
			old.Path = staged
		} else if err := os.Rename(staged, old.Path); err != nil {
			return err
		}
		r.Snapshots = append(r.Snapshots, old)
		r.UsedBytes += old.Bytes
		return nil
	case snapshotLimit:
		for _, s := range r.Snapshots {
			var buf [192]byte
			n, err := unix.Lgetxattr(s.Path, rotationKey, buf[:])
			if err == nil && string(buf[:n]) == filepath.Base(old.Path) && s.CreatedAt.Sub(old.CreatedAt) >= snapshotProtection {
				if list {
					r.UsedBytes += old.Bytes
					return nil
				}
				if err = unix.Fsync(dirFD); err != nil {
					return err
				}
				return os.Remove(staged)
			}
		}
	}
	return errors.New("cannot verify completed snapshot after interrupted rotation, left files in place")
}

func (r *SnapshotReport) space(path string) error {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return err
	}
	r.AvailableBytes = int64(stat.Bavail) * int64(stat.Bsize)
	return nil
}

func (r *SnapshotReport) run(ctx context.Context, dir string, list bool) error {
	var source string
	if !list {
		var err error
		source, err = registryFile(filepath.Join(dir, "registry.db"))
		if err != nil {
			return err
		}
		if err := os.Mkdir(r.Directory, 0700); err != nil && !os.IsExist(err) {
			return err
		}
	}
	fd, err := unix.Open(r.Directory, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if list && os.IsNotExist(err) {
		return r.space(dir)
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err = unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&0777 != 0700 || int(stat.Uid) != os.Geteuid() {
		return errors.New("snapshot directory must belong to the current user and have mode 0700")
	}
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("cannot lock snapshot directory, retry later: %w", err)
	}
	if err = r.scan(list, fd); err != nil {
		return err
	}
	if err = r.space(r.Directory); err != nil || list {
		return err
	}
	if err = r.create(ctx, source, fd); err != nil {
		return err
	}
	if err = unix.Fsync(fd); err != nil {
		return err
	}
	return r.space(r.Directory)
}
