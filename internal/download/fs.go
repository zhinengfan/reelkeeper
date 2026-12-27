package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

func regularIdentity(path string) (os.FileInfo, uint64, uint64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, 0, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, 0, 0, fmt.Errorf("not a regular non-symlink file: %s", path)
	}
	dev, ino, ok := deviceInode(info)
	if !ok {
		return nil, 0, 0, errors.New("file device/inode identity is unavailable")
	}
	return info, dev, ino, nil
}

func verifyFileEvidence(path string, dev, ino uint64, size int64, digest string) error {
	info, actualDev, actualIno, err := regularIdentity(path)
	if err != nil {
		return err
	}
	if actualDev != dev || actualIno != ino || info.Size() != size {
		return fmt.Errorf("file identity/size changed: %s", path)
	}
	hash, bytes, err := libraryfile.HashLocalFile(context.Background(), path)
	if err != nil {
		return err
	}
	if bytes != size || !strings.EqualFold(hash, digest) {
		return fmt.Errorf("file sha256 changed: %s", path)
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) || current.Size() != size || !current.ModTime().Equal(info.ModTime()) {
		return fmt.Errorf("file changed during verification: %s", path)
	}
	return nil
}

func copyToStaging(ctx context.Context, source, destination string, expectedSize int64) (os.FileInfo, uint64, uint64, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, "", err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return nil, 0, 0, "", err
	}
	dir, err := os.Lstat(filepath.Dir(destination))
	if err != nil {
		return nil, 0, 0, "", err
	}
	if !dir.IsDir() {
		return nil, 0, 0, "", ErrInvalidFile
	}
	rklog.WarnPermissions("staging", dir.Mode())
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		src, openErr := os.Open(source)
		if openErr != nil {
			_ = file.Close()
			_ = os.Remove(destination)
			return nil, 0, 0, "", openErr
		}
		_, copyErr := libraryfile.CopyContext(ctx, file, src)
		closeSrcErr := src.Close()
		if copyErr == nil {
			copyErr = closeSrcErr
		}
		if copyErr == nil {
			copyErr = file.Sync()
		}
		closeErr := file.Close()
		if copyErr == nil {
			copyErr = closeErr
		}
		if copyErr == nil {
			copyErr = os.Chmod(destination, 0o644)
		}
		if copyErr == nil {
			copyErr = libraryfile.SyncDir(filepath.Dir(destination))
		}
		if copyErr != nil {
			_ = os.Remove(destination)
			return nil, 0, 0, "", copyErr
		}
	} else if !os.IsExist(err) {
		return nil, 0, 0, "", err
	}
	info, dev, ino, err := regularIdentity(destination)
	if err != nil {
		return nil, 0, 0, "", err
	}
	if info.Size() != expectedSize {
		return nil, 0, 0, "", fmt.Errorf("staging copy has %d bytes, expected %d", info.Size(), expectedSize)
	}
	digest, bytes, err := libraryfile.HashLocalFile(ctx, destination)
	if err != nil {
		return nil, 0, 0, "", err
	}
	if bytes != expectedSize {
		return nil, 0, 0, "", fmt.Errorf("staging hash read %d bytes, expected %d", bytes, expectedSize)
	}
	return info, dev, ino, digest, nil
}

func removeExactFile(path string, dev, ino uint64, size int64, digest string) error {
	if err := verifyFileEvidence(path, dev, ino, size, digest); err != nil {
		return err
	}
	return os.Remove(path)
}

func sourcePathUnderRoot(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return "", errors.New("download root must be absolute")
	}
	if strings.ContainsRune(rel, 0) || filepath.IsAbs(filepath.FromSlash(rel)) {
		return "", ErrInvalidFile
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if !filepath.IsLocal(clean) || clean != filepath.FromSlash(rel) || clean == "." {
		return "", ErrInvalidFile
	}
	candidate := root
	parts := strings.Split(clean, string(filepath.Separator))
	for i, part := range parts {
		candidate = filepath.Join(candidate, part)
		info, err := os.Lstat(candidate)
		if err != nil {
			return "", err
		}
		last := i == len(parts)-1
		if (last && !info.Mode().IsRegular()) || (!last && !info.IsDir()) {
			return "", ErrInvalidFile
		}
	}
	return candidate, nil
}
