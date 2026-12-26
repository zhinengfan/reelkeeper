package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
)

var ErrPathUnverified = errors.New("no completed download to compare")
var ErrPathMismatch = errors.New("downloader and local folder do not match")

type PathProbe interface {
	ProbePath(ctx context.Context, root, category string) error
}

func (a *QBDownloader) ProbePath(ctx context.Context, root, category string) error {
	rows, err := a.qb.List(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Progress < 1 || row.Category != category || filepath.Clean(row.SavePath) != root || !v1HashPattern.MatchString(row.Hash) {
			continue
		}
		files, err := a.ListFiles(ctx, ExternalHandle{InstanceID: a.instanceID, ID: row.Hash})
		if err != nil {
			return err
		}
		return CompareFiles(root, files)
	}
	return ErrPathUnverified
}

func CompareFiles(root string, files []ExternalFile) error {
	guard, err := libraryfile.NewRootGuard(root)
	if err != nil {
		return ErrPathMismatch
	}
	matched := false
	for _, entry := range files {
		if entry.Progress < 1 || entry.Priority <= 0 || entry.Size <= 0 {
			continue
		}
		if !filepath.IsLocal(entry.Name) || filepath.Clean(entry.Name) != entry.Name {
			return ErrPathMismatch
		}
		f, err := guard.OpenRegular(filepath.Join(root, entry.Name))
		if err != nil {
			return ErrPathMismatch
		}
		info, err := f.Stat()
		closeErr := f.Close()
		if err != nil || closeErr != nil || info.Size() != entry.Size {
			return ErrPathMismatch
		}
		matched = true
	}
	if !matched {
		return ErrPathUnverified
	}
	return nil
}

func FreeSpace(ctx context.Context, dir string) (int64, error) {
	result, err := (systemCapacity{}).Check(ctx, dir, CapacityPolicy{})
	return result.FreeBytes, err
}

func ProbeHardlink(staging, root string) error {
	src, err := os.MkdirTemp(staging, ".rk-test-*")
	if err != nil {
		return err
	}
	defer os.Remove(src)
	dst, err := os.MkdirTemp(root, ".rk-test-*")
	if err != nil {
		return err
	}
	defer os.Remove(dst)
	original, link := filepath.Join(src, "probe"), filepath.Join(dst, "probe")
	if err = os.WriteFile(original, []byte("rk"), 0600); err != nil {
		return err
	}
	defer os.Remove(original)
	if err = os.Link(original, link); err != nil {
		return err
	}
	defer os.Remove(link)
	a, err := os.Lstat(original)
	if err != nil {
		return err
	}
	b, err := os.Lstat(link)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(link)
	if err != nil || string(data) != "rk" || !os.SameFile(a, b) {
		return ErrPathMismatch
	}
	return nil
}
