package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func runMaintenance(t *testing.T, dir string, args ...string) (store.MaintenanceReport, error) {
	t.Helper()
	cmd := newRootCmd()
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"--json", "--config", dir, "db", "maintenance"}, args...))
	err := cmd.Execute()
	for _, value := range []string{dir, "fixture-value", "fixture-private"} {
		if strings.Contains(out.String()+stderr.String(), value) || err != nil && strings.Contains(err.Error(), value) {
			t.Fatal("private maintenance detail in CLI output")
		}
	}
	var report store.MaintenanceReport
	if parseErr := json.Unmarshal(out.Bytes(), &report); parseErr != nil {
		t.Fatalf("invalid JSON for %s: %v", args[0], parseErr)
	}
	return report, err
}

func TestDBMaintenanceNoImplicitInitialization(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"preflight"}, {"maintenance", "backup", "--to", filepath.Join(dir, "bad")}, {"maintenance", "verify"}, {"maintenance", "reconcile"}} {
		cmd := newRootCmd()
		cmd.SetArgs(append([]string{"--config", dir, "db"}, args...))
		if err := cmd.Execute(); err == nil {
			t.Fatalf("missing source accepted by %s", args[0])
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("preflight or maintenance created files")
	}
}

func TestDBMaintenanceExternalAcceptanceAfterBackup(t *testing.T) {
	defer rklog.SetDefault(rklog.Default())
	rklog.SetDefault(rklog.New(io.Discard, rklog.LevelError))
	var received, original atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		if r.URL.Path == "/episode-1" {
			original.Add(1)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer mock.Close()
	root := t.TempDir()
	dir := filepath.Join(root, "fixture-private")
	media := t.TempDir()
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte("# fixture-value\nfntv:\n  media_root: "+media+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(root, "backup")
	saved, err := runMaintenance(t, dir, "backup", "--to", backup, "--media-root", media, "--program-version", "v2.0")
	if err != nil || saved.MigrationID == "" || saved.Review.Downloaders != "pending" {
		t.Fatal("backup failed", err)
	}
	if _, err := runMaintenance(t, backup, "verify", "--migration", saved.MigrationID); err != nil {
		t.Fatal(err)
	}
	post := func(episode string) {
		t.Helper()
		res, err := mock.Client().Post(mock.URL+episode, "application/octet-stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusAccepted {
			t.Fatal(res.StatusCode)
		}
	}
	post("/episode-1")
	// The task accepted after this snapshot has no row in the restored registry.
	target := filepath.Join(root, "isolated")
	common := []string{"--migration", saved.MigrationID, "--program-version", "v2.0", "--media-root", media}
	restored, err := runMaintenance(t, backup, append([]string{"restore", "--to", target}, common...)...)
	if err != nil || restored.Registry.Jobs != 0 || restored.Operation != "restore" {
		t.Fatal(restored, err)
	}
	gatedPost := func(episode string) error {
		s, err := store.OpenReadOnly(filepath.Join(target, "registry.db"))
		if err != nil {
			return err
		}
		defer s.Close()
		if err := s.CheckDispatch(); err != nil {
			return err
		}
		post(episode)
		return nil
	}
	if err := gatedPost("/episode-1"); !errors.Is(err, store.ErrMaintenance) {
		t.Fatalf("expected pause, got %v", err)
	}
	for _, status := range []string{"accepted", "unknown", "unsupported", ""} {
		args := append([]string{"reconcile", "--downloaders", status, "--drives", "clear", "--selections", "clear", "--files", "clear"}, common...)
		if _, err := runMaintenance(t, target, args...); err == nil {
			t.Fatalf("approved %q", status)
		}
		if err := gatedPost("/episode-1"); !errors.Is(err, store.ErrMaintenance) {
			t.Fatal("dispatch reopened")
		}
	}
	if got := received.Load(); got != 1 {
		t.Fatalf("external requests=%d, wanted only the original", got)
	}
	if err := store.CheckRegistry(context.Background(), filepath.Join(target, "registry.db")); err != nil {
		t.Fatal(err)
	}
	// The operator has now accounted for the original action and its files.
	args := append([]string{"reconcile", "--downloaders", "clear", "--drives", "clear", "--selections", "clear", "--files", "clear"}, common...)
	if report, err := runMaintenance(t, target, args...); err != nil || report.Review.Downloaders != "clear" {
		t.Fatal(report, err)
	}
	if err := gatedPost("/episode-2"); err != nil || received.Load() != 2 || original.Load() != 1 {
		t.Fatal("explicitly released path is still blocked", err)
	}
}
