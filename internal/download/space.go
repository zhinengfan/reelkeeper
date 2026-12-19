package download

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// The library is a hard link to staging. The qB download may share that
// filesystem, in which case its preallocation and the private copies add up.
func (r *Runner) transferCapacity(ctx context.Context, cfg rules.DownloadRules, hash string) (CapacityResult, error) {
	download, stage, err := r.cfg.Store.DownloadReservations(ctx, r.cfg.AdapterKind, r.cfg.AdapterInstanceID, hash)
	if err != nil {
		return CapacityResult{}, err
	}
	if download < 0 || stage < 0 || download > math.MaxInt64-stage {
		return CapacityResult{}, fmt.Errorf("download: invalid space reservation")
	}
	root := r.cfg.MediaRoot
	staging := r.cfg.StagingDir
	for {
		if _, err := os.Stat(staging); !os.IsNotExist(err) {
			break
		}
		parent := filepath.Dir(staging)
		if parent == staging {
			break
		}
		staging = parent
	}
	devices := map[string]uint64{}
	for _, path := range []string{r.cfg.SavePath, root, staging} {
		info, err := os.Stat(path)
		if err != nil {
			return CapacityResult{}, fmt.Errorf("download: check mounted directory %q: %w", path, err)
		}
		dev, _, ok := deviceInode(info)
		if !ok || !info.IsDir() {
			return CapacityResult{}, fmt.Errorf("download: cannot identify storage at %q", path)
		}
		devices[path] = dev
	}
	if devices[staging] != devices[root] {
		return CapacityResult{}, fmt.Errorf("download: staging and media must share a filesystem")
	}
	if devices[root] == devices[r.cfg.SavePath] {
		stage += download
		download = stage
	}
	var result CapacityResult
	for _, path := range []string{r.cfg.SavePath, staging, root} {
		estimate := stage
		if path == r.cfg.SavePath {
			estimate = download
		}
		required := cfg.RequiredFreeBytes(estimate)
		if required < estimate {
			return CapacityResult{}, fmt.Errorf("download: space requirement overflow")
		}
		result, err = r.cfg.Capacity.Check(ctx, path, CapacityPolicy{RequiredFreeBytes: required})
		if err != nil || !result.Sufficient {
			return result, err
		}
	}
	return result, nil
}
