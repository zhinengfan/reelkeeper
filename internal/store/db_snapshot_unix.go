//go:build linux || darwin

package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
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
	rklog.WarnPermissions("snapshots", info.Mode())
	id := strings.TrimPrefix(info.Name(), ".pending-")
	return unix.Fsetxattr(int(file.Fd()), ownerKey, []byte(identity(info, id)), unix.XATTR_CREATE)
}

func digest(ctx context.Context, file *os.File) (string, error) {
	h := sha256.New()
	_, err := libraryfile.CopyContext(ctx, h, file)
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

func (r *SnapshotReport) publish(ctx context.Context, file *os.File, size int64, old *Snapshot, dirFD int) error {
	sum, err := digest(ctx, file)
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
			return ErrSnapshotProtected
		}
		if err = unix.Fsetxattr(int(file.Fd()), rotationKey, []byte(filepath.Base(old.Path)), unix.XATTR_CREATE); err != nil {
			return err
		}
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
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

func snapshotVersion(path string) string {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil {
		return ""
	}
	key := fmt.Sprintf("%s/%d/%d/%d/%d/%d", filepath.Base(path), st.Dev, st.Ino, st.Size, st.Mtim.Nano(), st.Ctim.Nano())
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func sealedSnapshot(ctx context.Context, path, id, seal string, info os.FileInfo, verified bool) (Snapshot, bool) {
	tail, ok := strings.CutPrefix(seal, identity(info, id)+"-")
	if !ok {
		return Snapshot{}, false
	}
	stamp, sum, _ := strings.Cut(tail, "-")
	ns, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || ns <= 0 || strconv.FormatInt(ns, 10) != stamp {
		return Snapshot{}, false
	}
	if !verified {
		f, err := os.Open(path)
		if err != nil {
			return Snapshot{}, false
		}
		defer f.Close()
		hash, err := digest(ctx, f)
		if err != nil || hash+".db" != sum {
			return Snapshot{}, false
		}
	}
	return Snapshot{Path: filepath.Join(filepath.Dir(path), id+"-"+tail), CreatedAt: time.Unix(0, ns).UTC(), Bytes: info.Size()}, true
}

func (r *SnapshotReport) scan(ctx context.Context, request snapshotRequest, dirFD int) error {
	entries, err := os.ReadDir(r.Directory)
	if err != nil {
		return err
	}
	var staged Snapshot
	var stagedPath string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		path := filepath.Join(r.Directory, name)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		unknown := fmt.Errorf("cannot verify snapshot ownership or contents, inspect %s", path)
		if !info.Mode().IsRegular() {
			return unknown
		}
		rklog.WarnPermissions("snapshots", info.Mode())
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
			version := snapshotVersion(path)
			verified := request.list && !pending && path != stagedPath && version != "" && slices.Contains(request.verified, version)
			snapshot, ok := sealedSnapshot(ctx, path, id, seal, info, verified)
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
				if version != "" {
					r.VerifiedFiles = append(r.VerifiedFiles, version)
				}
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
		if !request.list {
			if err = os.Remove(path); err != nil {
				return err
			}
		} else if !linked {
			r.UsedBytes += info.Size()
		}
	}
	if stagedPath != "" {
		if err = r.recoverRotation(staged, stagedPath, request.list, dirFD); err != nil {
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

func (req snapshotRequest) lock(ctx context.Context, fd int) error {
	mode := unix.LOCK_EX
	if req.list {
		mode = unix.LOCK_SH
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := unix.Flock(fd, mode|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if req.cutoff.IsZero() || !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline) {
			return fmt.Errorf("%w: %w", ErrSnapshotLock, err)
		}
		// A shared lock can coexist with a status read, never with a backup.
		if err := unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB); err != nil {
			return fmt.Errorf("%w: %w", ErrSnapshotLock, err)
		}
		if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
			return fmt.Errorf("%w: %w", ErrSnapshotLock, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (r *SnapshotReport) run(ctx context.Context, dir string, request snapshotRequest) error {
	var source string
	if !request.list {
		var err error
		source, err = registryFile(filepath.Join(dir, "registry.db"))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSnapshotRegistry, err)
		}
		// Reject a known empty registry before trusting an old snapshot.
		// Other read failures must still allow recovery of interrupted rotations.
		if ready, err := RegistryInitialized(ctx, source); errors.Is(err, ErrRegistryLost) || err == nil && !ready {
			return errors.Join(ErrSnapshotRegistry, err)
		}
		if err := os.Mkdir(r.Directory, 0700); err != nil && !os.IsExist(err) {
			return err
		}
	}
	fd, err := unix.Open(r.Directory, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if request.list && os.IsNotExist(err) {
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
	if int(stat.Uid) != os.Geteuid() {
		return ErrSnapshotDirectory
	}
	rklog.WarnPermissions("snapshots", os.ModeDir|os.FileMode(stat.Mode&0777))
	if err = request.lock(ctx, fd); err != nil {
		return err
	}
	if err = r.scan(ctx, request, fd); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", ErrSnapshotVerification, err)
	}
	if err = r.space(r.Directory); err != nil || request.list {
		return err
	}
	if !request.cutoff.IsZero() && r.LatestTime().After(request.cutoff) {
		return nil
	}
	if err = r.create(ctx, source, fd); err != nil {
		return err
	}
	if err = unix.Fsync(fd); err != nil {
		return err
	}
	if version := snapshotVersion(r.Created.Path); version != "" {
		r.VerifiedFiles = append(r.VerifiedFiles, version)
	}
	return r.space(r.Directory)
}
