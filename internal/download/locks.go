package download

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type fileLocks struct{ dir string }

func (l fileLocks) LockScheduler(ctx context.Context) (func(), error) {
	return lockDirectory(ctx, filepath.Join(l.dir, "scheduler"))
}

func (l fileLocks) LockLibrary(ctx context.Context) (func(), error) {
	return lockDirectory(ctx, filepath.Join(l.dir, "library"))
}

func lockDirectory(ctx context.Context, dir string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lock, err := rules.LockDir(dir)
	if err != nil {
		return nil, fmt.Errorf("download: acquire %s lock: %w", dir, err)
	}
	return func() { _ = lock.Unlock() }, nil
}
