//go:build linux || darwin

package download

import (
	"context"
	"fmt"
	"syscall"
)

type systemCapacity struct{}

func (systemCapacity) Check(ctx context.Context, path string, policy CapacityPolicy) (CapacityResult, error) {
	if err := ctx.Err(); err != nil {
		return CapacityResult{}, err
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return CapacityResult{}, fmt.Errorf("download: statfs %q: %w", path, err)
	}
	free := int64(stat.Bavail) * int64(stat.Bsize)
	return CapacityResult{Path: path, FreeBytes: free, RequiredBytes: policy.RequiredFreeBytes, Sufficient: free >= policy.RequiredFreeBytes}, nil
}
