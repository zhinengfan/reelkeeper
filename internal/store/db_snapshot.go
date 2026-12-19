package store

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

const (
	snapshotBudget     int64 = 1 << 30
	snapshotLimit            = 3
	snapshotProtection       = 2 * time.Hour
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
}

func (r *SnapshotReport) planRotation(size int64, now time.Time) (*Snapshot, error) {
	if size > r.BudgetBytes-r.UsedBytes {
		return nil, errors.New("snapshots including the new copy exceed 1 GiB. Kept all existing copies. Back up and move older files first")
	}
	if size > r.AvailableBytes {
		return nil, errors.New("insufficient disk space")
	}
	if len(r.Snapshots) < snapshotLimit {
		return nil, nil
	}
	oldest := r.Snapshots[0]
	if len(r.Snapshots) > snapshotLimit || now.Sub(oldest.CreatedAt) < snapshotProtection {
		return nil, errors.New("snapshot limit reached, copies under two hours old are protected. No snapshot created")
	}
	return &oldest, nil
}

func RegistrySnapshots(ctx context.Context, dir string, list bool) (SnapshotReport, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return SnapshotReport{}, err
	}
	r := SnapshotReport{Directory: filepath.Join(dir, "db-snapshots"), BudgetBytes: snapshotBudget, Snapshots: []Snapshot{}}
	err = r.run(ctx, dir, list)
	return r, err
}
