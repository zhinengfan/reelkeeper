package libraryfile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrDestinationExists marks a publication whose destination is occupied.
var ErrDestinationExists = errors.New("libraryfile: destination already exists; refusing to overwrite")

// ErrSourceInvalid marks a source that is not a stable regular file.
var ErrSourceInvalid = errors.New("libraryfile: source is not a verified regular file")

// PreparedFile is durable destination evidence persisted before an adoption
// attempt. Every supplied field must match; unknown files are never adopted.
type PreparedFile struct {
	Path   string
	Dev    uint64
	Ino    uint64
	Size   int64
	SHA256 string
}

// PublishedFile is the final destination evidence a caller can persist.
type PublishedFile struct {
	PreparedFile
	Adopted bool
}

// PublishConflict describes an occupied destination and unwraps to
// ErrDestinationExists.
type PublishConflict struct {
	Path     string
	Reason   string
	Mode     os.FileMode
	Existing Inspection
}

func (c *PublishConflict) Error() string {
	if c == nil {
		return ErrDestinationExists.Error()
	}
	if c.Reason == "" {
		return fmt.Sprintf("%v: %s", ErrDestinationExists, c.Path)
	}
	return fmt.Sprintf("%v: %s (%s)", ErrDestinationExists, c.Path, c.Reason)
}

func (c *PublishConflict) Unwrap() error { return ErrDestinationExists }

func guardedDestination(guard *RootGuard, destination string) (string, error) {
	if destination == "" {
		return "", fmt.Errorf("libraryfile: destination path is empty")
	}
	if !filepath.IsAbs(destination) {
		return "", fmt.Errorf("libraryfile: destination path %q must be absolute", destination)
	}
	candidate := filepath.Clean(destination)
	if !WithinRoot(guard.Lexical(), candidate) && !WithinRoot(guard.Real(), candidate) {
		return "", fmt.Errorf("libraryfile: destination path %q is outside media root %q", candidate, guard.Lexical())
	}
	return candidate, nil
}

func sameFileSnapshot(expected, actual os.FileInfo) bool {
	return expected != nil && actual != nil && expected.Mode().IsRegular() &&
		os.SameFile(expected, actual) && expected.Size() == actual.Size() &&
		expected.ModTime().Equal(actual.ModTime())
}

func SyncDir(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func removeIfSame(path string, expected os.FileInfo) {
	if expected == nil {
		return
	}
	info, err := os.Lstat(path)
	if err != nil || !os.SameFile(expected, info) {
		return
	}
	_ = os.Remove(path)
}

func conflict(guard *RootGuard, dest, reason string, mode os.FileMode) error {
	return &PublishConflict{
		Path:     dest,
		Reason:   reason,
		Mode:     mode,
		Existing: Inspect(guard.Lexical(), dest),
	}
}

var (
	publishSyncFile = (*os.File).Sync
	publishSyncDir  = SyncDir
)

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(b)
}

func CopyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	return io.Copy(dst, contextReader{ctx, src})
}

func digest(ctx context.Context, src *os.File, dst io.Writer, size int64) (string, error) {
	h := sha256.New()
	if dst != nil {
		dst = io.MultiWriter(dst, h)
	} else {
		dst = h
	}
	n, err := CopyContext(ctx, dst, src)
	if err != nil {
		return "", err
	}
	if n != size {
		return "", fmt.Errorf("size mismatch: read %d, expected %d", n, size)
	}
	return hex.EncodeToString(h.Sum(nil)), ctx.Err()
}

func unchanged(path string, info os.FileInfo) bool {
	current, err := os.Lstat(path)
	return err == nil && sameFileSnapshot(info, current)
}

func openSource(path string, allowEmpty bool) (*os.File, os.FileInfo, error) {
	if !filepath.IsAbs(path) {
		return nil, nil, fmt.Errorf("%w: expected absolute path %q", ErrSourceInvalid, path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrSourceInvalid, err)
	}
	if !info.Mode().IsRegular() || (!allowEmpty && info.Size() == 0) {
		return nil, nil, fmt.Errorf("%w: %q", ErrSourceInvalid, path)
	}
	f, err := openReadOnlyNoFollow(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrSourceInvalid, err)
	}
	opened, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !sameFileSnapshot(info, opened) {
		f.Close()
		return nil, nil, ErrSourceInvalid
	}
	return f, info, nil
}

func HashLocalFile(ctx context.Context, path string) (string, int64, error) {
	f, info, err := openSource(path, true)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	hash, err := digest(ctx, f, nil, info.Size())
	if err == nil {
		current, statErr := os.Lstat(path)
		if statErr != nil {
			return "", 0, statErr
		}
		if !sameFileSnapshot(info, current) {
			return "", 0, ErrSourceInvalid
		}
	}
	return hash, info.Size(), err
}

func PublishHardlinkOnly(ctx context.Context, guard *RootGuard, src, dst string, prepared PreparedFile) (PublishedFile, error) {
	return publishCore(ctx, guard, src, dst, &prepared, false, false)
}

func PublishCopyIdempotent(ctx context.Context, guard *RootGuard, src, dst string, allowEmpty bool) (PublishedFile, error) {
	return publishCore(ctx, guard, src, dst, nil, allowEmpty, false)
}

func CanReuseContent(ctx context.Context, guard *RootGuard, src, dst string) (bool, error) {
	result, err := publishCore(ctx, guard, src, dst, nil, true, true)
	return result.Adopted, err
}

type publication struct {
	guard     *RootGuard
	dest, dir string
	parent    os.FileInfo
	source    *os.File
	info      os.FileInfo
	prepared  *PreparedFile
	probe     bool
}

func publishCore(ctx context.Context, guard *RootGuard, src, dst string, prepared *PreparedFile, allowEmpty, probe bool) (PublishedFile, error) {
	if err := ctx.Err(); err != nil {
		return PublishedFile{}, err
	}
	if err := guard.Check(); err != nil {
		return PublishedFile{}, err
	}
	dest, err := guardedDestination(guard, dst)
	if err != nil {
		return PublishedFile{}, err
	}
	p := publication{guard: guard, dest: dest, dir: filepath.Dir(dest), prepared: prepared, probe: probe}
	if probe {
		p.parent, err = os.Stat(p.dir)
		if os.IsNotExist(err) {
			return PublishedFile{}, nil
		}
	} else {
		_, p.parent, err = EnsureDirWithinRoot(guard, p.dir)
	}
	if err != nil {
		return PublishedFile{}, err
	}
	if err = guard.CheckDir(p.dir, p.parent); err != nil {
		return PublishedFile{}, err
	}
	existing, err := os.Lstat(dest)
	if err != nil && !os.IsNotExist(err) {
		return PublishedFile{}, err
	}
	if existing == nil && probe {
		return PublishedFile{}, nil
	}
	if existing != nil && prepared != nil {
		return p.finish(ctx, existing, true, prepared.SHA256)
	}
	p.source, p.info, err = openSource(src, allowEmpty)
	if err != nil {
		return PublishedFile{}, err
	}
	defer p.source.Close()
	if existing != nil {
		return p.finish(ctx, existing, true, "")
	}
	if prepared != nil {
		if !prepared.matches(dest, p.info) {
			return PublishedFile{}, ErrSourceInvalid
		}
		if err = publishSyncFile(p.source); err != nil {
			return PublishedFile{}, err
		}
		return p.link(ctx, src, p.info, prepared.SHA256)
	}
	tmp, err := os.CreateTemp(p.dir, ".rk-publish-*")
	if err != nil {
		return PublishedFile{}, err
	}
	reserved, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		return PublishedFile{}, err
	}
	defer removeIfSame(tmp.Name(), reserved)
	hash, info, err := writeCopy(ctx, p.source, tmp, p.info.Size())
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return PublishedFile{}, err
	}
	return p.link(ctx, tmp.Name(), info, hash)
}

func (f PreparedFile) matches(dest string, info os.FileInfo) bool {
	dev, ino, ok := rootDeviceInode(info)
	return ok && f.Path == dest && f.Dev == dev && f.Ino == ino && f.Size > 0 && f.Size == info.Size()
}

func (p publication) link(ctx context.Context, path string, info os.FileInfo, hash string) (PublishedFile, error) {
	if err := p.guard.CheckDir(p.dir, p.parent); err != nil {
		return PublishedFile{}, err
	}
	if !unchanged(path, info) || !unchanged(p.source.Name(), p.info) {
		return PublishedFile{}, ErrSourceInvalid
	}
	if err := ctx.Err(); err != nil {
		return PublishedFile{}, err
	}
	if err := linkFile(path, p.dest); err != nil {
		if !os.IsExist(err) {
			return PublishedFile{}, err
		}
		existing, err := os.Lstat(p.dest)
		if err != nil {
			return PublishedFile{}, err
		}
		return p.finish(ctx, existing, true, hash)
	}
	result, err := p.finish(ctx, info, false, hash)
	if err != nil {
		removeIfSame(p.dest, info)
		_ = publishSyncDir(p.dir)
	}
	return result, err
}

func (p publication) finish(ctx context.Context, info os.FileInfo, adopted bool, hash string) (PublishedFile, error) {
	if err := p.guard.CheckDir(p.dir, p.parent); err != nil {
		return PublishedFile{}, err
	}
	if p.source != nil && !unchanged(p.source.Name(), p.info) {
		return PublishedFile{}, ErrSourceInvalid
	}
	if !info.Mode().IsRegular() {
		return PublishedFile{}, conflict(p.guard, p.dest, "symlink or non-regular file", info.Mode())
	}
	if p.prepared != nil {
		if !p.prepared.matches(p.dest, info) {
			return PublishedFile{}, conflict(p.guard, p.dest, "prepared identity mismatch", info.Mode())
		}
	} else if info.Size() != p.info.Size() {
		return PublishedFile{}, conflict(p.guard, p.dest, "content_mismatch", info.Mode())
	}
	file, err := p.guard.OpenRegular(p.dest)
	if err != nil {
		return PublishedFile{}, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return PublishedFile{}, err
	}
	if !sameFileSnapshot(info, opened) {
		return PublishedFile{}, conflict(p.guard, p.dest, "destination changed", info.Mode())
	}
	if adopted && !p.probe {
		if err = publishSyncFile(file); err != nil {
			return PublishedFile{}, err
		}
	}
	if adopted || p.prepared != nil {
		if hash == "" && p.prepared == nil {
			hash, err = digest(ctx, p.source, nil, p.info.Size())
			if err != nil {
				return PublishedFile{}, err
			}
		}
		actual, err := digest(ctx, file, nil, info.Size())
		if err != nil {
			return PublishedFile{}, err
		}
		if !strings.EqualFold(actual, hash) {
			return PublishedFile{}, conflict(p.guard, p.dest, "content_mismatch", info.Mode())
		}
		hash = actual
	}
	if !p.probe {
		if err = publishSyncDir(p.dir); err != nil {
			return PublishedFile{}, err
		}
	}
	if err = p.guard.CheckDir(p.dir, p.parent); err != nil {
		return PublishedFile{}, err
	}
	if p.source != nil && !unchanged(p.source.Name(), p.info) {
		return PublishedFile{}, ErrSourceInvalid
	}
	current, err := os.Lstat(p.dest)
	if err != nil {
		return PublishedFile{}, err
	}
	if !sameFileSnapshot(info, current) {
		return PublishedFile{}, conflict(p.guard, p.dest, "destination changed", info.Mode())
	}
	if err = ctx.Err(); err != nil {
		return PublishedFile{}, err
	}
	dev, ino, _ := rootDeviceInode(info)
	return PublishedFile{PreparedFile: PreparedFile{Path: p.dest, Dev: dev, Ino: ino, Size: info.Size(), SHA256: hash}, Adopted: adopted}, nil
}

func writeCopy(ctx context.Context, source, tmp *os.File, size int64) (string, os.FileInfo, error) {
	hash, err := digest(ctx, source, tmp, size)
	if err != nil {
		return "", nil, err
	}
	if err = tmp.Chmod(0o644); err != nil {
		return "", nil, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return "", nil, err
	}
	return hash, info, publishSyncFile(tmp)
}
