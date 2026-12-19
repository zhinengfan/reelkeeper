package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestDownloadReadCommandsLeaveOldRegistryUntouched(t *testing.T) {
	for _, tt := range []struct {
		table string
		args  []string
	}{
		{"download_job", []string{"download", "list"}},
		{"download_job", []string{"download", "show", "--job-id", "1"}},
		{"local_save_intent", []string{"library", "save", "list"}},
		{"local_save_intent", []string{"library", "save", "status", "--tmdb", "1"}},
		{"download_job", []string{"episode", "fetch", "--source", "bt", "--tmdb-id", "1", "--season", "1", "--episodes", "1", "--dry-run"}},
	} {
		t.Run(tt.args[0]+"/"+tt.args[1]+"/"+tt.args[len(tt.args)-1], func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "registry.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("CREATE TABLE artifact (id INTEGER PRIMARY KEY, path TEXT)")
			closeErr := db.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("create old registry: exec=%v close=%v", err, closeErr)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			err = runDownloadReadCommand(dir, tt.args...)
			var upgrade *store.SchemaError
			if !errors.As(err, &upgrade) || upgrade.Table != tt.table {
				t.Fatalf("missing schema error=%v, want missing table %s", err, tt.table)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("old registry changed: error=%v", err)
			}
		})
	}
}

func TestDownloadReadCommandsCanQueryReadOnlyRegistry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	one := 1
	_, err = st.CreateJob(ctx, registry.DownloadJob{
		MediaType: "tv", TMDBID: 1, Season: &one, Episode: &one,
		TargetQuality: "1080p", Authorization: registry.JobAuthorizationManual,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// A portable, checkpointed snapshot uses rollback-journal mode. Live
	// read-only WAL handles can instead open the existing WAL and SHM files.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("PRAGMA journal_mode=DELETE")
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("checkpoint registry: exec=%v close=%v", err, closeErr)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })

	for _, args := range [][]string{
		{"download", "list"}, {"download", "show", "--job-id", "1"},
		{"library", "save", "list"}, {"library", "save", "status", "--tmdb", "1"},
	} {
		if err := runDownloadReadCommand(dir, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("current registry changed: error=%v", err)
	}
}

func runDownloadReadCommand(dir string, args ...string) error {
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"--config", dir, "--json"}, args...))
	return root.Execute()
}
