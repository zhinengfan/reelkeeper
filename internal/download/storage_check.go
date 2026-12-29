package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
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

// StagingDir stays outside the scan tree but uses the same data mount.
func StagingDir(media string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(media)), ".rk-staging")
}

// ProbePublication exercises the same path as saving without keeping a new directory.
func ProbePublication(media, target string) error {
	return checkPublication(StagingDir(media), media, target, false)
}

func (r *Runner) checkPublication() error {
	return checkPublication(r.cfg.StagingDir, r.cfg.MediaRoot, "", true)
}

func (r *Runner) prepareStaging(dir string) error {
	if err := r.checkPublication(); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return r.checkPrivateStageDir(dir)
}

func (r *Runner) waitForStaging(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, string, error) {
	const reason = "staging_filesystem"
	out, err := r.wait(ctx, job, reason, "check staging and media mounts with rk library check-write --publish", r.now().Add(max(time.Minute, r.policyConfig().PollInterval)))
	return out, reason, err
}

func checkPublication(staging, media, target string, keep bool) error {
	guard, err := libraryfile.NewRootGuard(media)
	if err != nil {
		return err
	}
	if target == "" {
		target = filepath.Join(guard.Lexical(), "tv")
		if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
			target = guard.Lexical()
		}
	}
	if err := guard.CheckDir(target, nil); err != nil {
		return err
	}
	if err := os.Mkdir(staging, 0700); err == nil {
		if !keep {
			defer os.Remove(staging)
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(staging)
	if err != nil || !info.IsDir() {
		return ErrPathMismatch
	}
	real, err := filepath.EvalSymlinks(staging)
	if err != nil || libraryfile.WithinRoot(guard.Real(), real) || libraryfile.WithinRoot(real, guard.Real()) {
		return ErrPathMismatch
	}
	// Two independent bind mounts can have identical device numbers yet reject link(2).
	return probeHardlink(staging, target)
}

func probeHardlink(staging, root string) error {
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
