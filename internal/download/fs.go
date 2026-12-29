package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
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
