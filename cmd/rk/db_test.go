//go:build linux || darwin

package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestDBTextOutput(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) (string, string, error) {
		cmd := newRootCmd()
		var out, diagnostic bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&diagnostic)
		cmd.SetArgs(append([]string{"--config", dir, "db"}, args...))
		err := cmd.Execute()
		return out.String(), diagnostic.String(), err
	}
	if _, _, err := run("snapshot"); err == nil {
		t.Fatal("missing registry accepted")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("create table legacy(id)"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"check"}, {"snapshot"}, {"snapshot", "--list"}} {
		if out, diagnostic, err := run(args...); err != nil || out == "" || diagnostic != "" {
			t.Fatal(args, out, diagnostic, err)
		}
	}
}
