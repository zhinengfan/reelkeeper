package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	check := func() error { return CheckRegistry(context.Background(), path) }
	if check() == nil {
		t.Fatal("missing database accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("PRAGMA journal_mode=WAL; CREATE TABLE legacy(id); PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err = check(); err != nil {
		t.Fatal(err)
	}
	var version int
	if err = db.QueryRow("pragma user_version").Scan(&version); err != nil || version != 1 {
		t.Fatal(err, version)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if check() == nil {
		t.Fatal("corrupt database accepted")
	}
}
