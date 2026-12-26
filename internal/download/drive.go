package download

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
)

type Drive struct {
	ID, Provider, Root, Identity string
	Official                     bool
	Client                       DriveClient
}

func validateDrives(cfg *Config) error {
	cfg.Drives = slices.Clone(cfg.Drives)
	used := map[string]bool{}
	resolve := func(path string) string {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			return real
		}
		return path
	}
	roots := []string{cfg.MediaRoot, cfg.StagingDir, cfg.PrivateDir, cfg.LockDir}
	if cfg.Adapter != nil {
		roots = append(roots, cfg.SavePath)
	}
	for _, inst := range cfg.Instances {
		roots = append(roots, inst.SavePath)
	}
	for _, d := range cfg.Drives {
		if d.Official && d.Provider == "aliyun" || d.ID == "" || used[d.ID] || d.Identity == "" || !filepath.IsAbs(d.Root) || filepath.Clean(d.Root) != d.Root ||
			d.Provider != "baidu" && d.Provider != "quark" && d.Provider != "aliyun" {
			return errors.New("download: invalid drive instance")
		}
		if info, err := os.Lstat(d.Root); err == nil && !info.IsDir() {
			return errors.New("download: a drive must use a real directory")
		}
		for _, root := range roots {
			actual, other := resolve(d.Root), resolve(root)
			if libraryfile.WithinRoot(d.Root, root) || libraryfile.WithinRoot(root, d.Root) || libraryfile.WithinRoot(actual, other) || libraryfile.WithinRoot(other, actual) {
				return errors.New("download: drive directories must be separate from each other, downloads, library and private data")
			}
		}
		used[d.ID] = true
		roots = append(roots, d.Root)
	}
	return nil
}
