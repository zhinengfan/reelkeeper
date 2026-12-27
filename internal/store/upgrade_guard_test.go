package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise the offline transaction on the test's private fixture, including
// malformed schemas that would fail a full backup's preflight.
func upgradeFixture(t *testing.T, path string, from int) error {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Dir(path)
	saved := t.TempDir()
	if err := backupMaintenanceDB(ctx, dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(dir, maintenanceDir)
	if err := os.Mkdir(control, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(control)
	backup := maintenanceManifest{OriginalDir: saved}
	backup.Registry.Version = from
	return backup.upgradeMaintenanceDB(ctx, saved, dir)
}

func registryDigests(t *testing.T, path string) map[string][sha256.Size]byte {
	t.Helper()
	files, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][sha256.Size]byte)
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(file)] = sha256.Sum256(data)
	}
	return out
}

func requireWriteRefusal(t *testing.T, path string, want error) {
	t.Helper()
	before := registryDigests(t, path)
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=rw&_pragma=journal_mode(WAL)"}
	for _, tc := range []struct {
		name string
		open func() (*Store, error)
	}{
		{"OpenExisting", func() (*Store, error) { return OpenExisting(context.Background(), path) }},
		{"Open", func() (*Store, error) { return Open(path) }},
		{"Open URI", func() (*Store, error) { return Open(uri.String()) }},
	} {
		s, err := tc.open()
		if s != nil {
			s.Close()
			t.Errorf("%s returned a writable store", tc.name)
		}
		if !errors.Is(err, want) {
			t.Errorf("%s returned %v, want %v", tc.name, err, want)
		} else if want == ErrSchemaIncompatible && (!strings.Contains(err.Error(), "rk db preflight") || !strings.Contains(err.Error(), "rk db maintenance")) {
			t.Errorf("%s omitted offline upgrade instructions: %v", tc.name, err)
		}
		after := registryDigests(t, path)
		for file, sum := range before {
			if after[file] != sum {
				t.Errorf("%s changed %s", tc.name, file)
			}
		}
		if len(before) != len(after) {
			t.Errorf("%s changed the number of registry files", tc.name)
		}
	}
}

func TestLegacyRegistryRejectsWriters(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			src := maintenanceFixture(t, version)
			path := filepath.Join(src.Dir, "registry.db")
			requireWriteRefusal(t, path, ErrSchemaIncompatible)
			report, err := InspectUpgrade(ctx, path, src.MediaRoot)
			if err != nil || report.Version != version || report.Jobs != 1 {
				t.Fatalf("preflight after refusal: %+v %v", report, err)
			}
			if version >= 2 {
				preview, err := OpenReadOnly(path, "download_job")
				if err != nil {
					t.Fatal(err)
				}
				defer preview.Close()
				if jobs, err := preview.ListJobs(ctx, JobFilter{}); err != nil || len(jobs) != 1 {
					t.Fatal("missing historical job", err)
				}
			}
		})
	}
}

func TestLegacyRegistryPreservesUncheckpointedWAL(t *testing.T) {
	live := filepath.Join(maintenanceFixture(t, 3).Dir, "registry.db")
	db, err := sql.Open("sqlite", live)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Only the WAL contains the committed version. Simulate a stopped writer
	// that left no shared-memory index.
	if _, err := db.Exec("PRAGMA user_version=0; PRAGMA journal_mode=WAL; PRAGMA user_version=3"); err != nil {
		t.Fatal(err)
	}
	// A same-process SQLite reader advances the shared-memory read mark.
	// Establish the committed version before comparing the live files.
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("live version = %d, want 3: %v", version, err)
	}
	requireWriteRefusal(t, live, ErrSchemaIncompatible)
	path := filepath.Join(t.TempDir(), "registry.db")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	requireWriteRefusal(t, path, ErrSchemaIncompatible)
}

func TestLegacyRegistryLeavesCheckpointedWALAlone(t *testing.T) {
	src := maintenanceFixture(t, 3)
	legacyBindingSQL(t, src.Dir, "PRAGMA journal_mode=WAL")
	path := filepath.Join(src.Dir, "registry.db")
	if len(registryDigests(t, path)) != 1 {
		t.Fatal("expected a checkpointed registry without sidecars")
	}
	// Detect both transient sidecars and unnecessary snapshots of the whole file.
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	stamp := time.Unix(1_000_000_000, 0)
	for _, dir := range []string{src.Dir, scratch} {
		if err := os.Chtimes(dir, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	requireWriteRefusal(t, path, ErrSchemaIncompatible)
	for _, dir := range []string{src.Dir, scratch} {
		if info, err := os.Stat(dir); err != nil || !info.ModTime().Equal(stamp) {
			t.Fatal("version check wrote sidecars or copied the registry", err)
		}
	}
}

func TestUpgradeRequiresUnsealedMaintenanceCopy(t *testing.T) {
	src := maintenanceFixture(t, 3)
	if err := os.Chmod(filepath.Join(src.Dir, "registry.db"), 0600); err != nil {
		t.Fatal(err)
	}
	backup := src.makeBackup(t)
	manifest, err := upgradeBackup(backup.Dir, backup.MigrationID)
	if err != nil {
		t.Fatal(err)
	}
	dirs := []string{src.Dir, backup.Dir}
	for _, dir := range []string{src.Dir, backup.Dir} {
		alias, err := newMaintenanceTarget(filepath.Join(t.TempDir(), "alias"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(dir, "registry.db"), filepath.Join(alias, "registry.db")); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, alias)
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, "registry.db")
		before := registryDigests(t, path)
		if err := manifest.upgradeMaintenanceDB(context.Background(), backup.Dir, dir); !errors.Is(err, errMaintenanceCopy) {
			t.Fatalf("upgrade outside an unsealed copy: %v", err)
		}
		if !maps.Equal(before, registryDigests(t, path)) {
			t.Fatal("upgrade changed the original or sealed backup")
		}
	}
}

func TestEmptyRegistryRequiresInitialization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenExisting(context.Background(), path); !errors.Is(err, ErrSchemaIncompatible) {
		s.Close()
		t.Fatal("OpenExisting accepted an empty registry", err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatal("OpenExisting initialized the registry", err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	var journal string
	if err := s.db.QueryRow("SELECT user_version, journal_mode FROM pragma_user_version, pragma_journal_mode").Scan(&version, &journal); err != nil || version != 4 || journal != "wal" {
		t.Fatalf("initialized v%d with journal mode %q: %v", version, journal, err)
	}
}

func TestRegistryHeaderWithPrivatePayload(t *testing.T) {
	dir := t.TempDir()
	legacyBindingSQL(t, dir, "PRAGMA page_size=4096; PRAGMA user_version=0")
	payload := filepath.Join(dir, "downloads", "private", "old.payload")
	if err := os.MkdirAll(filepath.Dir(payload), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(payload, []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	requireLostRegistry(t, dir)
	if data, err := os.ReadFile(payload); err != nil || string(data) != "saved" {
		t.Fatal("private payload changed", err)
	}
}

func requireLostRegistry(t *testing.T, dir string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(dir, "registry.db")
	before := registryDigests(t, path)
	if err := CheckDispatch(dir); !errors.Is(err, ErrRegistryLost) {
		t.Errorf("dispatch allowed an empty registry with earlier data: %v", err)
	}
	if err := CheckStartup(ctx, dir); !errors.Is(err, ErrRegistryLost) {
		t.Errorf("startup allowed an empty registry with earlier data: %v", err)
	}
	if err := CheckConfigWrite(ctx, dir); !errors.Is(err, ErrRegistryLost) {
		t.Errorf("configuration write allowed with earlier data: %v", err)
	}
	if !maps.Equal(before, registryDigests(t, path)) {
		t.Fatal("preflight changed the registry")
	}
	requireWriteRefusal(t, path, ErrRegistryLost)
}

func TestRegistryHeaderWithEmptyDirectories(t *testing.T) {
	dir := t.TempDir()
	legacyBindingSQL(t, dir, "PRAGMA user_version=0")
	for _, name := range []string{"downloads", "db-snapshots"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := CheckStartup(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	st, err := Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal("empty directories blocked first setup", err)
	}
	defer st.Close()
	if err := CheckSchema(context.Background(), st.db); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryFirstWALCommit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA page_size=4096; PRAGMA journal_mode=WAL; PRAGMA cache_size=5; PRAGMA cache_spill=5"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Spill uncommitted pages to disk while the main file has only a header.
	const write = `CREATE TABLE first(data);
INSERT INTO first VALUES(zeroblob(65536));
PRAGMA user_version=%d`
	if _, err := tx.Exec(fmt.Sprintf(write, registrySchemaVersion)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatal("expected an uncommitted WAL", err)
	}
	if ready, err := RegistryInitialized(ctx, path); ready || err != nil {
		t.Fatal("uncommitted first schema", ready, err)
	}
	if err := CheckConfigWrite(ctx, dir); err != nil {
		t.Fatal("first WAL mistaken for a lost registry", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if ready, err := RegistryInitialized(ctx, path); !ready || err != nil {
		t.Fatal("committed schema in WAL was not recognized", err)
	}
}

func TestConcurrentRegistryInitialization(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	if s, err := OpenExisting(ctx, path); err == nil {
		s.Close()
		t.Fatal("opened a missing registry")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("OpenExisting created the registry", err)
	}
	const writers = 8
	start := make(chan struct{})
	done := make(chan error, writers)
	for range writers {
		go func() {
			<-start
			s, err := Open(path)
			if err == nil {
				err = errors.Join(s.AppendEvent(ctx, "started", nil), s.Close())
			}
			done <- err
		}()
	}
	close(start)
	for range writers {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	s, err := OpenExisting(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if count, err := s.CountEventsByTopic(ctx, "started"); err != nil || count != writers {
		t.Fatalf("startup events = %d, want %d: %v", count, writers, err)
	}
}

func TestStartupWaitsForFirstSQLiteCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", registrySchemaVersion)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatal("expected the first page to be uncommitted", err)
	}
	if _, err := os.Stat(path + "-journal"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := CheckConfigWrite(ctx, dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("a pending first commit should respect the caller's deadline", err)
	}
	commit := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		commit <- tx.Commit()
	}()
	err = CheckConfigWrite(context.Background(), dir)
	if commitErr := <-commit; commitErr != nil {
		t.Fatal(commitErr)
	}
	if err != nil {
		t.Fatal("first commit misidentified as a lost database", err)
	}
}

func TestNewRegistryChecksRuntimeHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history string
		lost    bool
	}{
		{"disabled before setup", `{"stages":[{"stage":"sync","state":"disabled","updated_at":50}]}`, false},
		{"failed first attempt", `{"snapshot":{"last_attempt_at":50,"reason":"registry_missing"}}`, false},
		{"previous snapshot", `{"snapshot":{"last_success_at":10,"last_attempt_at":50,"reason":"registry_missing"}}`, true},
		{"completed snapshot", `{"snapshot":{"last_complete_at":10}}`, true},
		{"verified copies", `{"verified_files":["copy-a","copy-b"]}`, true},
		{"previous sync", `{"stages":[{"stage":"sync","state":"disabled","last_success_at":10}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			path := filepath.Join(dir, "registry.db")
			history := filepath.Join(dir, "runtime-health", "current.json")
			if err := os.Mkdir(filepath.Dir(history), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(history, []byte(tc.history), 0600); err != nil {
				t.Fatal(err)
			}
			if !tc.lost {
				if err := CheckStartup(ctx, dir); err != nil {
					t.Fatal(err)
				}
				st, err := Open(path)
				if err != nil {
					t.Fatal("first installation blocked", err)
				}
				st.Close()
				return
			}
			for _, state := range []string{"missing", "zero bytes", "empty SQLite database"} {
				switch state {
				case "zero bytes":
					if err := os.WriteFile(path, nil, 0600); err != nil {
						t.Fatal(err)
					}
				case "empty SQLite database":
					legacyBindingSQL(t, dir, "PRAGMA user_version=0")
				}
				requireLostRegistry(t, dir)
			}
			if raw, err := os.ReadFile(history); err != nil || string(raw) != tc.history {
				t.Fatal("lost the evidence from the original volume")
			}
		})
	}
}
