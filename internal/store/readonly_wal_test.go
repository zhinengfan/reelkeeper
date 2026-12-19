package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenReadOnlyCheckpointedWALDoesNotCreateSidecars(t *testing.T) {
	for _, memory := range []bool{false, true} {
		name := "private temporary file"
		if memory {
			name = "no writable temporary directory"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "registry.db")
			writer, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before[18:20], []byte{2, 2}) {
				t.Fatalf("fixture does not have a WAL header: %v", before[18:20])
			}
			if memory {
				t.Setenv("TMPDIR", dir)
			}
			reader, err := OpenReadOnly(path, "download_job")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reader.ListJobs(context.Background(), JobFilter{}); err != nil {
				t.Fatal(err)
			}
			if _, err := reader.db.Exec("DROP TABLE download_job"); err == nil {
				t.Fatal("read-only registry accepted a write")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || entries[0].Name() != "registry.db" {
				t.Fatalf("registry directory contents: %v, err=%v", entries, err)
			}
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("registry bytes changed: %v", err)
			}
		})
	}
}

func TestOpenReadOnlyPreservesEmptySidecarPermissions(t *testing.T) {
	for _, tc := range []struct {
		name           string
		main, wal, shm os.FileMode
	}{
		{"read-only main", 0444, 0644, 0644},
		{"private sidecars", 0644, 0600, 0600},
		{"private WAL", 0644, 0600, 0644},
		{"private index", 0644, 0644, 0600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "registry.db")
			writer, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.main); err != nil {
				t.Fatal(err)
			}
			writeEmptySidecar(t, path+"-wal", tc.wal)
			writeEmptySidecar(t, path+"-shm", tc.shm)

			reader, err := OpenReadOnly(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			checkEmptySidecar(t, path+"-wal", tc.wal)
			checkEmptySidecar(t, path+"-shm", tc.shm)
		})
	}
}

func writeEmptySidecar(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func checkEmptySidecar(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 || info.Mode().Perm() != mode {
		t.Errorf("%s: got %d bytes and mode %04o, want 0 bytes and mode %04o", filepath.Base(path), info.Size(), info.Mode().Perm(), mode)
	}
}

func TestOpenReadOnlyReadsCommittedWALWithAndWithoutIndex(t *testing.T) {
	ctx := context.Background()
	live := filepath.Join(t.TempDir(), "registry.db")
	writer, err := Open(live)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if _, err := writer.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(live, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(live+"-wal", 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(live)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	checkEmptySidecar(t, live+"-wal", 0600)
	if _, err = writer.db.Exec(`INSERT INTO download_job
(idem_key, media_type, tmdb_id, season, episode, target_quality, state, created_at, updated_at, authorization)
VALUES ('uncheckpointed', 'tv', 4321, 1, 1, '1080p', 'requested', 1, 1, 'manual')`); err != nil {
		t.Fatal(err)
	}
	if jobs, err := reader.ListJobs(ctx, JobFilter{TMDBID: 4321}); err != nil || len(jobs) != 1 {
		t.Fatalf("same reader after commit to empty WAL: jobs=%+v err=%v", jobs, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	snapshot := filepath.Join(dir, "registry.db")
	source, err := lockReadOnlySource(live)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	if err := writeReadOnlyCopy(snapshot, source.copyTo); err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(live + "-wal")
	if err != nil || len(wal) == 0 {
		t.Fatalf("uncheckpointed WAL bytes=%d err=%v", len(wal), err)
	}
	if err := os.WriteFile(snapshot+"-wal", wal, 0600); err != nil {
		t.Fatal(err)
	}
	// The guard holds a SQLite shared lock across another connection's close.
	// SQLite cannot remove the sidecars while a reader is selecting its input.
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(live + "-shm"); err != nil {
		t.Fatalf("writer removed the WAL index during read-only admission: %v", err)
	}

	checkCommittedJob := func(path string) {
		t.Helper()
		reader, err := OpenReadOnly(path, "download_job")
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := reader.ListJobs(ctx, JobFilter{TMDBID: 4321})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%s: committed job visible only in WAL: jobs=%+v err=%v", path, jobs, err)
		}
		after, err := os.ReadFile(path + "-wal")
		if err != nil || !bytes.Equal(after, wal) {
			t.Fatalf("WAL changed in read-only query: %v", err)
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
	}
	checkCommittedJob(live)
	checkCommittedJob(snapshot)
	if _, err := os.Stat(snapshot + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private replay wrote an index next to the original: %v", err)
	}
	writeEmptySidecar(t, snapshot+"-shm", 0644)
	checkCommittedJob(snapshot)
	checkEmptySidecar(t, snapshot+"-shm", 0644)
}

func TestOpenReadOnlyPreservesWALPermissionsAcrossCheckpoint(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+"-wal", 0600); err != nil {
		t.Fatal(err)
	}
	if wal, err := os.Stat(path + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatalf("expected a populated WAL before the checkpoint: %v", err)
	}

	// A checkpoint can truncate the WAL between connection setup and the
	// first query, when SQLite normally opens the WAL.
	db := sql.OpenDB(readOnlyRegistry{path: path})
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := writer.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	checkEmptySidecar(t, path+"-wal", 0600)
	if _, err := conn.ExecContext(ctx, "SELECT count(*) FROM withdrawal"); err != nil {
		t.Fatal(err)
	}
	checkEmptySidecar(t, path+"-wal", 0600)
}

func TestOpenReadOnlyObservesFirstCommitAfterCheckpointedOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(path, "download_job")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if jobs, err := reader.ListJobs(ctx, JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatalf("initial jobs = %+v, err=%v", jobs, err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reader created WAL before first writer: %v", err)
	}

	writer, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.db.Exec(`INSERT INTO download_job
(idem_key, media_type, tmdb_id, season, episode, target_quality, state, created_at, updated_at, authorization)
VALUES ('first-write', 'tv', 4321, 1, 1, '1080p', 'requested', 1, 1, 'manual')`); err != nil {
		t.Fatal(err)
	}
	if jobs, err := reader.ListJobs(ctx, JobFilter{TMDBID: 4321}); err != nil || len(jobs) != 1 {
		t.Fatalf("same reader after writer's first commit: jobs=%+v err=%v", jobs, err)
	}
}
