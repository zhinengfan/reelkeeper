package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"time"
)

const (
	SnapshotInterval         = 24 * time.Hour
	snapshotBudget     int64 = 1 << 30
	snapshotLimit            = 3
	snapshotProtection       = 2 * time.Hour
)

var (
	ErrSnapshotBudget       = errors.New("snapshots including the new copy exceed 1 GiB. Kept all existing copies. Back up and move older files first")
	ErrSnapshotSpace        = errors.New("insufficient disk space")
	ErrSnapshotProtected    = errors.New("snapshot limit reached, copies under two hours old are protected. No snapshot created")
	ErrSnapshotLock         = errors.New("cannot lock snapshot directory, retry later")
	ErrSnapshotDirectory    = errors.New("snapshot directory must belong to the current user and have mode 0700")
	ErrSnapshotVerification = errors.New("snapshot verification failed")
	ErrSnapshotRegistry     = errors.New("cannot read the registry for backup")
)

type Snapshot struct {
	Path      string    `json:"path"`
	CreatedAt time.Time `json:"created_at"`
	Bytes     int64     `json:"bytes"`
}

type SnapshotReport struct {
	Directory      string     `json:"directory"`
	Snapshots      []Snapshot `json:"snapshots"`
	Created        *Snapshot  `json:"created,omitempty"`
	UsedBytes      int64      `json:"used_bytes"`
	BudgetBytes    int64      `json:"budget_bytes"`
	AvailableBytes int64      `json:"available_bytes"`
	VerifiedFiles  []string   `json:"-"`
}

type snapshotRequest struct {
	list     bool
	cutoff   time.Time
	verified []string
}

func (r SnapshotReport) LatestTime() time.Time {
	if len(r.Snapshots) == 0 {
		return time.Time{}
	}
	return r.Snapshots[len(r.Snapshots)-1].CreatedAt
}

func (r *SnapshotReport) planRotation(size int64, now time.Time) (*Snapshot, error) {
	if size > r.BudgetBytes-r.UsedBytes {
		return nil, ErrSnapshotBudget
	}
	if size > r.AvailableBytes {
		return nil, ErrSnapshotSpace
	}
	if len(r.Snapshots) < snapshotLimit {
		return nil, nil
	}
	oldest := r.Snapshots[0]
	if len(r.Snapshots) > snapshotLimit || now.Sub(oldest.CreatedAt) < snapshotProtection {
		return nil, ErrSnapshotProtected
	}
	return &oldest, nil
}

// SQLite's page count includes committed WAL pages that are not in registry.db yet.
func snapshotSize(ctx context.Context, q queryer) (int64, error) {
	var size int64
	err := q.QueryRowContext(ctx, "SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()").Scan(&size)
	if err == nil && size <= 0 {
		err = errors.New("empty registry")
	}
	return size, err
}

// NextSnapshot returns the size before rotation, even when the new copy would not fit.
func (r SnapshotReport) NextSnapshot(ctx context.Context, db *sql.DB, now time.Time) (int64, error) {
	size, err := snapshotSize(ctx, db)
	if err != nil {
		return 0, err
	}
	_, err = r.planRotation(size, now)
	return size, err
}

func RegistrySnapshots(ctx context.Context, dir string, list bool) (SnapshotReport, error) {
	return registrySnapshots(ctx, dir, snapshotRequest{list: list})
}

// SnapshotStatus reuses checks of unchanged files for frequent health reads.
// Explicit listings, backups and rotation always verify the full contents.
func SnapshotStatus(ctx context.Context, dir string, verified []string) (SnapshotReport, error) {
	return registrySnapshots(ctx, dir, snapshotRequest{list: true, verified: verified})
}

// RegistrySnapshotIfDue checks the verified inventory under the same lock as
// manual creation. A fresh manual copy also satisfies the daily schedule.
func RegistrySnapshotIfDue(ctx context.Context, dir string, now time.Time) (SnapshotReport, error) {
	return registrySnapshots(ctx, dir, snapshotRequest{cutoff: now.Add(-SnapshotInterval)})
}

func registrySnapshots(ctx context.Context, dir string, request snapshotRequest) (SnapshotReport, error) {
	if err := ctx.Err(); err != nil {
		return SnapshotReport{}, err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return SnapshotReport{}, err
	}
	r := SnapshotReport{Directory: filepath.Join(dir, "db-snapshots"), BudgetBytes: snapshotBudget, Snapshots: []Snapshot{}}
	err = r.run(ctx, dir, request)
	return r, err
}
