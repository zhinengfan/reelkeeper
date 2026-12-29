package libraryfile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// StageDownload pins a completed download under a job-owned name. Cleanup
// always unlinks that name, never the downloader's path.
func StageDownload(ctx context.Context, root, source, dest string, size int64) (_ PreparedFile, err error) {
	if err := ctx.Err(); err != nil {
		return PreparedFile{}, err
	}
	guard, err := NewRootGuard(root)
	if err != nil {
		return PreparedFile{}, err
	}
	src, err := guard.OpenRegular(source)
	if err != nil {
		return PreparedFile{}, err
	}
	defer src.Close()
	original, err := src.Stat()
	if err != nil || size <= 0 || original.Size() != size {
		return PreparedFile{}, ErrSourceInvalid
	}

	staged, expected, err := stageFile(ctx, src, original, source, dest)
	if errors.Is(err, os.ErrExist) {
		staged, expected, err = retainedStage(ctx, src, original, dest)
	} else if err == nil {
		defer func() {
			if err != nil {
				removeIfSame(dest, staged)
			}
		}()
	}
	if err != nil {
		return PreparedFile{}, err
	}
	if !unchanged(dest, staged) || !unchanged(source, original) || guard.Check() != nil {
		return PreparedFile{}, ErrSourceInvalid
	}
	hash, n, err := HashLocalFile(ctx, dest)
	if err != nil {
		return PreparedFile{}, err
	}
	dev, ino, ok := rootDeviceInode(staged)
	if !ok || n != size || expected != "" && hash != expected || !unchanged(dest, staged) || !unchanged(source, original) {
		return PreparedFile{}, ErrSourceInvalid
	}
	if err := SyncDir(filepath.Dir(dest)); err != nil {
		return PreparedFile{}, err
	}
	return PreparedFile{Path: dest, Dev: dev, Ino: ino, Size: size, SHA256: hash}, nil
}

func stageFile(ctx context.Context, src *os.File, original os.FileInfo, source, dest string) (os.FileInfo, string, error) {
	// A link would inherit the download's mode. Never chmod a seeding file.
	if original.Mode().Perm()&0444 == 0444 {
		err := linkFile(source, dest)
		if err == nil {
			// The source name can be replaced between open and link.
			if !unchanged(dest, original) {
				current, _ := os.Lstat(source)
				removeIfSame(dest, current)
				return nil, "", ErrSourceInvalid
			}
			return original, "", nil
		}
		if !linkUnavailable(err) {
			return nil, "", err
		}
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, "", err
	}
	staged, err := out.Stat()
	if err != nil {
		out.Close()
		return nil, "", err
	}
	sum := sha256.New()
	n, err := CopyContext(ctx, io.MultiWriter(out, sum), src)
	if err == nil && n != original.Size() {
		err = ErrSourceInvalid
	}
	if err == nil {
		err = out.Chmod(0644)
	}
	if err == nil {
		err = out.Sync()
	}
	if err == nil {
		staged, err = out.Stat()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		removeIfSame(dest, staged)
		return nil, "", err
	}
	return staged, hex.EncodeToString(sum.Sum(nil)), nil
}

func linkUnavailable(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EROFS) ||
		errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EMLINK)
}

// After a restart a completed copy can predate its first ledger update.
func retainedStage(ctx context.Context, src *os.File, original os.FileInfo, dest string) (os.FileInfo, string, error) {
	info, err := os.Lstat(dest)
	if err != nil || !info.Mode().IsRegular() || info.Size() != original.Size() {
		return nil, "", ErrDestinationExists
	}
	if os.SameFile(info, original) {
		return original, "", nil
	}
	hash, err := digest(ctx, src, original.Size())
	return info, hash, err
}
