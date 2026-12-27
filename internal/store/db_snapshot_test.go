//go:build linux || darwin

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func snapshotFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE legacy(value); INSERT INTO legacy VALUES(42); BEGIN; INSERT INTO legacy VALUES(99)"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRegistrySnapshotsWAL(t *testing.T) {
	ctx := context.Background()
	dir := snapshotFixture(t)
	empty, err := RegistrySnapshots(ctx, dir, true)
	if err != nil || len(empty.Snapshots) != 0 {
		t.Fatal(empty, err)
	}
	if _, err = os.Stat(empty.Directory); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "registry.db")
	db, err := sql.Open("sqlite", readOnlySQLiteURI(path, false))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	size, err := empty.NextSnapshot(ctx, db, time.Now())
	file, statErr := os.Stat(path)
	if err != nil || statErr != nil || size <= file.Size() {
		t.Fatal("forecast must count committed WAL pages", size, err, statErr)
	}
	var total int64
	for i := 1; i <= 3; i++ {
		r, err := RegistrySnapshots(ctx, dir, false)
		if err != nil || r.Created == nil || r.Created.Bytes != size || len(r.Snapshots) != i {
			t.Fatal(r, err)
		}
		total += r.Created.Bytes
		db, err := sql.Open("sqlite", readOnlySQLiteURI(r.Created.Path, false)+"&immutable=1")
		if err != nil {
			t.Fatal(err)
		}
		var sum int
		if err = db.QueryRow("SELECT sum(value) FROM legacy").Scan(&sum); err != nil || sum != 42 {
			t.Fatal(sum, err)
		}
		db.Close()
	}
	if r, err := RegistrySnapshots(ctx, dir, false); err == nil || r.Created != nil {
		t.Fatal(r, err)
	}
	list, err := RegistrySnapshots(ctx, dir, true)
	if err != nil || list.UsedBytes != total || len(list.Snapshots) != 3 || list.AvailableBytes <= 0 {
		t.Fatal(list, err)
	}
	if err = os.WriteFile(list.Snapshots[0].Path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = RegistrySnapshots(ctx, dir, false); err == nil {
		t.Fatal("accepted modified snapshot")
	}
}

func TestRegistryHeaderWithPreviousSnapshot(t *testing.T) {
	ctx := context.Background()
	original := t.TempDir()
	legacyBindingSQL(t, original, "CREATE TABLE source(id); INSERT INTO source VALUES(1),(2),(3),(4)")
	saved, err := RegistrySnapshots(ctx, original, false)
	if err != nil || saved.Created == nil {
		t.Fatal("create original snapshot", err)
	}
	dir := t.TempDir()
	if err := os.Rename(saved.Directory, filepath.Join(dir, "db-snapshots")); err != nil {
		t.Fatal(err)
	}
	legacyBindingSQL(t, dir, "PRAGMA page_size=4096; PRAGMA user_version=0")
	if r, err := RegistrySnapshotIfDue(ctx, dir, saved.Created.CreatedAt); !errors.Is(err, ErrRegistryLost) || r.Created != nil {
		t.Error("a recent snapshot hid the empty registry", err)
	}
	if r, err := RegistrySnapshots(ctx, dir, false); !errors.Is(err, ErrRegistryLost) || r.Created != nil {
		t.Error("manual snapshot failed to detect registry loss", err)
	}
	requireLostRegistry(t, dir)
	list, err := RegistrySnapshots(ctx, dir, true)
	if err != nil || len(list.Snapshots) != 1 || filepath.Base(list.Snapshots[0].Path) != filepath.Base(saved.Created.Path) {
		t.Fatal("original snapshot no longer available for recovery", err)
	}
}

func TestSnapshotCrashAndLock(t *testing.T) {
	ctx := context.Background()
	if dir := os.Getenv("RK_TEST_SNAPSHOT_CHILD"); dir != "" {
		r, err := RegistrySnapshots(ctx, dir, false)
		if err == nil || r.Created != nil {
			t.Fatal("lock bypassed")
		}
		return
	}
	dir := snapshotFixture(t)
	first, err := RegistrySnapshots(ctx, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(first.Directory)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if r, err := RegistrySnapshotIfDue(probeCtx, dir, first.Created.CreatedAt.Add(24*time.Hour)); !errors.Is(err, ErrSnapshotLock) || r.Created != nil {
		t.Fatal("expected a busy lock while a manual backup owns the directory", err)
	}
	tmp, err := os.CreateTemp(first.Directory, ".pending-")
	if err != nil {
		t.Fatal(err)
	}
	if err = markSnapshot(tmp); err != nil {
		t.Fatal(err)
	}
	tmp.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestSnapshotCrashAndLock$")
	child.Env = append(os.Environ(), "RK_TEST_SNAPSHOT_CHILD="+dir)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	if _, err = os.Stat(tmp.Name()); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if _, err = RegistrySnapshots(ctx, dir, false); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(tmp.Name()); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err = os.WriteFile(tmp.Name(), []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = RegistrySnapshots(ctx, dir, false); err == nil {
		t.Fatal("accepted unmarked file")
	}
	if data, err := os.ReadFile(tmp.Name()); err != nil || string(data) != "mine" {
		t.Fatal(err)
	}
}

func TestRegistrySnapshotDaily(t *testing.T) {
	ctx := context.Background()
	dir := snapshotFixture(t)
	first, err := RegistrySnapshotIfDue(ctx, dir, time.Now())
	if err != nil || first.Created == nil {
		t.Fatal(first, err)
	}
	manual, err := RegistrySnapshots(ctx, dir, false)
	if err != nil || manual.Created == nil {
		t.Fatal(manual, err)
	}
	due := manual.Created.CreatedAt.Add(24 * time.Hour)
	early, err := RegistrySnapshotIfDue(ctx, dir, due.Add(-time.Nanosecond))
	if err != nil || early.Created != nil || !slices.Equal(early.Snapshots, manual.Snapshots) {
		t.Fatal("manual copy did not postpone the next run", early, err)
	}
	next, err := RegistrySnapshotIfDue(ctx, dir, due)
	if err != nil || next.Created == nil || len(next.Snapshots) != 3 {
		t.Fatal("missed the 24-hour boundary", next, err)
	}
}

func TestRegistrySnapshotStartupOverdue(t *testing.T) {
	ctx := context.Background()
	dir := snapshotFixture(t)
	first, err := RegistrySnapshots(ctx, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	ageSnapshot(t, *first.Created, time.Now().Add(-25*time.Hour))
	startup, err := RegistrySnapshotIfDue(ctx, dir, time.Now())
	if err != nil || startup.Created == nil || len(startup.Snapshots) != 2 {
		t.Fatal("startup did not catch up on a missed day", startup, err)
	}
	again, err := RegistrySnapshotIfDue(ctx, dir, time.Now())
	if err != nil || again.Created != nil || !slices.Equal(again.Snapshots, startup.Snapshots) {
		t.Fatal("restart repeated the catch-up", again, err)
	}
}

func TestSnapshotRotationMatrix(t *testing.T) {
	const mib = 1 << 20
	now := time.Now()
	for _, tc := range []struct {
		size    int64
		minutes int
		free    int64
		want    error
	}{
		{256, 180, 256 * mib, nil},
		{257, 180, 512 * mib, ErrSnapshotBudget},
		{150, 90, 512 * mib, ErrSnapshotProtected},
		{150, 120, 512 * mib, nil},
		{150, 180, 512 * mib, nil},
		{256, 180, 256*mib - 1, ErrSnapshotSpace},
	} {
		t.Run(fmt.Sprintf("%dMiB_%dmin_free%d", tc.size, tc.minutes, tc.free), func(t *testing.T) {
			size := tc.size * mib
			r := SnapshotReport{BudgetBytes: snapshotBudget, UsedBytes: 3 * size, AvailableBytes: tc.free}
			for i := 0; i < 3; i++ {
				r.Snapshots = append(r.Snapshots, Snapshot{Bytes: size, CreatedAt: now.Add(-time.Duration(tc.minutes-i) * time.Minute)})
			}
			old, err := r.planRotation(size, now)
			if !errors.Is(err, tc.want) || (err == nil && (old == nil || *old != r.Snapshots[0])) || (err != nil && old != nil) {
				t.Fatal("rotation selected an unexpected copy", old, err)
			}
		})
	}
}

func TestSnapshotBudget(t *testing.T) {
	now := time.Now()
	r := SnapshotReport{BudgetBytes: 100, AvailableBytes: 100, UsedBytes: 60}
	for i := 0; i < 3; i++ {
		r.Snapshots = append(r.Snapshots, Snapshot{Path: fmt.Sprint(i), Bytes: 20, CreatedAt: now.Add(-2 * time.Hour)})
	}
	_, over := r.planRotation(41, now)
	_, protected := r.planRotation(40, now.Add(-time.Nanosecond))
	if over == nil || protected == nil {
		t.Fatal("budget or protection bypassed")
	}
	if oldest, err := r.planRotation(40, now); err != nil || oldest == nil || *oldest != r.Snapshots[0] || len(r.Snapshots) != 3 || r.UsedBytes != 60 {
		t.Fatal(r, err)
	}
}

func ageSnapshot(t *testing.T, s Snapshot, created time.Time) {
	t.Helper()
	info, err := os.Stat(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	id, tail, _ := strings.Cut(info.Name(), "-")
	_, sum, _ := strings.Cut(tail, "-")
	suffix := fmt.Sprintf("%d-%s", created.UnixNano(), sum)
	if err = unix.Setxattr(s.Path, ownerKey, []byte(identity(info, id)+"-"+suffix), unix.XATTR_REPLACE); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(s.Path, filepath.Join(filepath.Dir(s.Path), id+"-"+suffix)); err != nil {
		t.Fatal(err)
	}
}

func fullSnapshotDir(t *testing.T) (string, []Snapshot) {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE broken(value); INSERT INTO broken VALUES(42)"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		r, err := RegistrySnapshots(ctx, dir, false)
		if err != nil {
			t.Fatal(err)
		}
		ageSnapshot(t, *r.Created, time.Now().Add(time.Duration(i-6)*time.Hour))
	}
	r, err := RegistrySnapshots(ctx, dir, true)
	if err != nil || len(r.Snapshots) != 3 {
		t.Fatal(r, err)
	}
	return dir, r.Snapshots
}

func TestSnapshotCorruptSourcePreservesAllCopies(t *testing.T) {
	dir, old := fullSnapshotDir(t)
	bad := filepath.Join(dir, "registry.db")
	file, err := os.OpenFile(bad, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteAt([]byte{0}, 4096); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if _, err = RegistrySnapshots(context.Background(), dir, false); err == nil {
		t.Fatal("corrupt source accepted")
	}
	list, err := RegistrySnapshots(context.Background(), dir, true)
	if err != nil || !slices.Equal(list.Snapshots, old) {
		t.Fatal("lost a previous snapshot", list, err)
	}
}

func TestSnapshotSealedInterruption(t *testing.T) {
	for _, stage := range []string{"before link", "after link", "damaged", "different inode"} {
		t.Run(stage, func(t *testing.T) {
			dir := snapshotFixture(t)
			run := func(list bool) (SnapshotReport, error) { return RegistrySnapshots(context.Background(), dir, list) }
			first, err := run(false)
			if err != nil {
				t.Fatal(err)
			}
			final := first.Created.Path
			id, _, _ := strings.Cut(filepath.Base(final), "-")
			pending := filepath.Join(first.Directory, ".pending-"+id)
			if stage == "after link" {
				err = os.Link(final, pending)
			} else {
				err = os.Rename(final, pending)
			}
			if err != nil {
				t.Fatal(err)
			}
			switch stage {
			case "damaged", "different inode":
				target := pending
				if stage == "different inode" {
					target = final
				}
				if err = os.WriteFile(target, []byte("mine"), 0600); err != nil {
					t.Fatal(err)
				}
				for _, list := range []bool{true, false} {
					if _, err = run(list); err == nil {
						t.Fatal("accepted invalid pending snapshot")
					}
					if data, err := os.ReadFile(target); err != nil || string(data) != "mine" {
						t.Fatal(err)
					}
					if _, err = os.Stat(pending); err != nil {
						t.Fatal(err)
					}
				}
				return
			}
			published := 0
			if stage == "after link" {
				published = 1
			}
			listed, err := run(true)
			if err != nil || len(listed.Snapshots) != published || listed.UsedBytes != first.Created.Bytes {
				t.Fatal(listed, err)
			}
			if _, err = os.Stat(pending); err != nil {
				t.Fatal(err)
			}
			retry, err := run(false)
			if err != nil || retry.Created == nil || retry.Created.Path == final || len(retry.Snapshots) != published+1 || retry.UsedBytes != int64(published)*first.Created.Bytes+retry.Created.Bytes {
				t.Fatal(retry, err)
			}
			if _, err = os.Stat(pending); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if published == 1 && retry.Snapshots[0] != *first.Created {
				t.Fatal("published snapshot changed")
			}
		})
	}
}

func TestSnapshotRotationInterruption(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprintf("published=%t", published), func(t *testing.T) {
			dir, old := fullSnapshotDir(t)
			run := func(list bool) (SnapshotReport, error) { return RegistrySnapshots(context.Background(), dir, list) }
			staged := filepath.Join(filepath.Dir(old[0].Path), ".rotating-"+filepath.Base(old[0].Path)+".tmp")
			wantBytes := 3 * old[0].Bytes
			if published {
				wantBytes += old[0].Bytes
				if err := os.Link(old[0].Path, filepath.Join(dir, "saved")); err != nil {
					t.Fatal(err)
				}
				r, err := run(false)
				if err != nil || len(r.Snapshots) != 3 || !slices.Equal(r.Snapshots[:2], old[1:]) {
					t.Fatal(r, err)
				}
				if err = os.Rename(filepath.Join(dir, "saved"), staged); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Rename(old[0].Path, staged); err != nil {
				t.Fatal(err)
			}
			r, err := run(true)
			if err != nil || len(r.Snapshots) != 3 || r.UsedBytes != wantBytes {
				t.Fatal(r, err)
			}
			if _, err = os.Stat(staged); err != nil {
				t.Fatal(err)
			}
			if !published {
				if err = os.WriteFile(filepath.Join(dir, "registry.db"), make([]byte, 4096), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err = run(false); err == nil {
					t.Fatal("corrupt source accepted")
				}
				r, err = run(true)
				if err != nil || !slices.Equal(r.Snapshots, old) {
					t.Fatal(r, err)
				}
			} else {
				r, err = run(false)
				if err != nil || len(r.Snapshots) != 3 || r.Created == nil {
					t.Fatal(r, err)
				}
			}
			if _, err = os.Stat(staged); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestFirstSnapshotDuringInventory(t *testing.T) {
	dir := snapshotFixture(t)
	path := filepath.Join(dir, "db-snapshots")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(25 * time.Millisecond)
		done <- unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	}()
	report, err := RegistrySnapshotIfDue(context.Background(), dir, time.Now())
	if unlockErr := <-done; unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if err != nil || report.Created == nil || len(report.Snapshots) != 1 {
		t.Fatal("inventory prevented first snapshot", err)
	}
}
