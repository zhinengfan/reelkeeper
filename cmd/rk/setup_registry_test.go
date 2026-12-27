//go:build linux || darwin

package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestSnapshotBeforeFirstSetup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("PRAGMA user_version=0")
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	// The snapshot timer can run while the operator is still in the wizard.
	s := snapshotScheduler{dir: dir}
	s.run(context.Background(), time.Now)
	h, err := loadHealth(dir)
	if err != nil || h.Snapshot.LastSuccessAt != 0 || len(h.VerifiedFiles) != 0 || h.Snapshot.Reason == "" {
		t.Fatal("an empty SQLite file was reported as a verified registry", err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal("snapshot attempt blocked first setup", err)
	}
	defer st.Close()
	if _, _, err := runRoot(t, "db", "snapshot", "--config", dir, "--json"); err != nil {
		t.Fatal(err)
	}
	h, err = loadHealth(dir)
	if err != nil || h.Snapshot.LastSuccessAt == 0 || len(h.VerifiedFiles) != 1 {
		t.Fatal("initialized registry was not backed up", err)
	}
}

func TestServePreservesUnmountedRegistryHistory(t *testing.T) {
	source, _ := healthFixture(t)
	if _, _, err := runRoot(t, "db", "snapshot", "--config", source, "--json"); err != nil {
		t.Fatal(err)
	}
	before, err := loadHealth(source)
	if err != nil || len(before.VerifiedFiles) == 0 || before.Snapshot.LastSuccessAt == 0 {
		t.Fatal("missing verified snapshot history", err)
	}
	// Only the status volume is mounted on restart.
	dir := t.TempDir()
	if err := os.Rename(healthDirectory(source), healthDirectory(dir)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = runServe(ctx, &globalOptions{config: dir}, &serveOptions{addr: "127.0.0.1:0", autoInterval: time.Hour})
	if !errors.Is(err, store.ErrRegistryLost) {
		t.Fatal("startup did not detect the missing registry", err)
	}
	for _, name := range []string{"registry.db", "db-snapshots"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("startup created a replacement", name, err)
		}
	}
	after, err := loadHealth(dir)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("startup overwrote the recovery evidence", err)
	}
}

func TestFirstScheduledSnapshotWaitsForSchema(t *testing.T) {
	for _, header := range []bool{false, true} {
		name := "empty"
		if header {
			name = "header"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "registry.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if header {
				_, err = db.Exec("PRAGMA user_version=0")
			} else {
				err = db.Ping()
			}
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := startSnapshotLoop(ctx, dir)
			defer func() { cancel(); <-done }()
			time.Sleep(150 * time.Millisecond)
			before, err := loadHealth(dir)
			if err != nil || before.Snapshot.LastAttemptAt != 0 {
				t.Fatalf("attempted to back up an uninitialized registry: %s %v", before.Snapshot.Reason, err)
			}
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			waitForRoundSync(t, "first verified snapshot", 6*time.Second, func() bool {
				after, err := loadHealth(dir)
				return err == nil && after.Snapshot.LastSuccessAt > 0 && after.Snapshot.ConsecutiveFailures == 0 && len(after.VerifiedFiles) == 1
			})
		})
	}
}
