//go:build integration && (linux || darwin)

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The largest case needs room for registry.db and four 256 MiB copies.
func TestSnapshotLargeRotation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		mib     int64
		minutes int
		want    error
	}{
		{256, 180, nil},
		{257, 180, ErrSnapshotBudget},
		{150, 90, ErrSnapshotProtected},
		{150, 180, nil},
	} {
		t.Run(fmt.Sprintf("%dMiB_%dmin", tc.mib, tc.minutes), func(t *testing.T) {
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// One row per leaf page, plus the schema and the table root.
			size := tc.mib << 20
			_, err = db.Exec(`PRAGMA page_size=65536;
CREATE TABLE catalog (data BLOB);
WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i < ?)
INSERT INTO catalog SELECT zeroblob(64000) FROM seq`, size/65536-2)
			if err != nil {
				t.Fatal(err)
			}
			oldest := time.Now().Add(-time.Duration(tc.minutes) * time.Minute)
			for i := 0; i < 3; i++ {
				r, err := RegistrySnapshots(ctx, dir, false)
				if err != nil || r.Created == nil || r.Created.Bytes != size {
					t.Fatal("unexpected fixture size", r, err)
				}
				ageSnapshot(t, *r.Created, oldest.Add(time.Duration(i)*time.Minute))
			}
			before, err := RegistrySnapshots(ctx, dir, true)
			if err != nil || len(before.Snapshots) != 3 || before.UsedBytes != 3*size {
				t.Fatal(before, err)
			}
			next, err := before.NextSnapshot(ctx, db, time.Now())
			if next != size || !errors.Is(err, tc.want) {
				t.Fatal("unexpected capacity forecast", next, err)
			}
			if tc.mib == 256 {
				checkSnapshotInterruption(t, dir, before)
			}
			r, err := RegistrySnapshots(ctx, dir, false)
			if !errors.Is(err, tc.want) || (r.Created == nil) != (tc.want != nil) {
				t.Fatal("rotation disagrees with forecast", r, err)
			}
			after, err := RegistrySnapshots(ctx, dir, true)
			if err != nil || after.UsedBytes != 3*size || len(after.Snapshots) != 3 {
				t.Fatal(after, err)
			}
			want := before.Snapshots
			if tc.want == nil {
				want = append(want[1:], *r.Created)
			}
			if !slices.Equal(after.Snapshots, want) {
				t.Fatal("wrong copies retained", before, after)
			}
		})
	}
}

func checkSnapshotInterruption(t *testing.T, dir string, before SnapshotReport) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := RegistrySnapshots(ctx, dir, false)
		done <- err
	}()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			paths, err := filepath.Glob(filepath.Join(before.Directory, ".pending-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(paths) != 0 && ctx.Err() == nil {
				auto, err := RegistrySnapshotIfDue(ctx, dir, time.Now())
				cancel()
				if !errors.Is(err, ErrSnapshotLock) || auto.Created != nil {
					t.Error("automatic run overlapped a manual backup", err)
				}
			}
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal("backup completed without observing shutdown", err)
			}
			after, err := RegistrySnapshots(context.Background(), dir, true)
			if err != nil || after.UsedBytes != before.UsedBytes || !slices.Equal(after.Snapshots, before.Snapshots) {
				t.Fatal("shutdown lost a copy or left temporary data", after, err)
			}
			return
		case <-timer.C:
			t.Fatal("backup did not stop")
		}
	}
}
