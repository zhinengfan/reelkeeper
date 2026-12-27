package download

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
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
	lock, err := rules.LockDirContext(ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("download: acquire %s lock: %w", dir, err)
	}
	return func() { _ = lock.Unlock() }, nil
}

func (l fileLocks) LockWork(ctx context.Context, key string) (func(), error) {
	sum := sha256.Sum256([]byte(key))
	kind := "transfer"
	if strings.HasPrefix(key, "search/") {
		kind = "search"
	}
	return lockDirectory(ctx, filepath.Join(l.dir, "work", kind, fmt.Sprintf("%02x", sum[0])))
}

func transferLockKey(kind, instance, resource string) string {
	return kind + "\x00" + instance + "\x00" + resource
}

func (r *Runner) lockJob(ctx context.Context, job registry.DownloadJob) (func(), error) {
	key := fmt.Sprintf("search/%d", job.TMDBID)
	if job.AttemptNo > 0 && job.State != registry.JobSearching {
		attempts, err := r.cfg.Store.ListAttempts(ctx, job.ID)
		if err != nil {
			return nil, err
		}
		if len(attempts) > 0 && attempts[0].Generation == job.AttemptNo && attempts[0].ExternalID != nil {
			a := attempts[0]
			key = transferLockKey(a.DownloaderKind, a.DownloaderInstanceID, *a.ExternalID)
		}
	}
	unlock, err := r.cfg.Locks.LockWork(ctx, key)
	if err != nil {
		return nil, err
	}
	current, err := r.cfg.Store.GetJob(ctx, job.ID)
	if err == nil && (current.Version != job.Version || current.AttemptNo != job.AttemptNo) {
		err = store.ErrVersionConflict
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}
