package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestMaintenanceBlocksAdminAgentAndCLI(t *testing.T) {
	a := fixtureSetup(t)
	ctx := context.Background()
	admin := changeSetup(t, a, "new-root", setup.Draft{MediaRoot: t.TempDir()})
	change := agentChange(t, a, "switch", panel.AgentDraft{DefaultDownloaderID: "other"})
	if err := os.Mkdir(filepath.Join(a.dir, ".rk-maintenance"), 0700); err != nil {
		t.Fatal(err)
	}
	status, err := a.AgentStatus(ctx)
	if err != nil || status.Reason != "maintenance" || adminStatus(t, a).Reason != "maintenance" {
		t.Fatal(status, err)
	}
	if _, err = a.AgentApply(ctx, change); !errors.Is(err, store.ErrMaintenance) {
		t.Fatal(err)
	}
	if _, err = a.AdminApply(ctx, admin); !errors.Is(err, store.ErrMaintenance) {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"serve"}, {"library", "sync"}, {"rules", "apply", "--file", "candidate", "--apply"}, {"scan", "trigger"}, {"auto", "--download"}, {"download", "run", "--once"}, {"episode", "fetch", "--source", "pan", "--title", "Demo"},
	} {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"--config", a.dir, "--json"}, args...))
		cmd.SetContext(ctx)
		err := cmd.Execute()
		if !errors.Is(err, store.ErrMaintenance) || !json.Valid(out.Bytes()) || strings.Contains(out.String(), a.dir) {
			t.Fatalf("%v: %v %q", args, err, out.String())
		}
	}
	entries, err := os.ReadDir(a.dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".rk-maintenance" {
		t.Fatal("files created in a paused registry", entries, err)
	}
}

func TestLegacyRegistryStopsServiceAndConfigWriters(t *testing.T) {
	a := fixtureSetup(t)
	ctx := context.Background()
	admin := changeSetup(t, a, "new-root", setup.Draft{MediaRoot: t.TempDir()})
	agent := agentChange(t, a, "switch", panel.AgentDraft{DefaultDownloaderID: "other"})
	path := filepath.Join(a.dir, "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 3"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertUpgrade := func(operation string, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrSchemaIncompatible) || !strings.Contains(err.Error(), "rk db maintenance") {
			t.Errorf("%s should require offline upgrade, got %v", operation, err)
		}
	}
	_, err = a.AdminApply(ctx, admin)
	assertUpgrade("admin", err)
	_, err = a.AgentApply(ctx, agent)
	assertUpgrade("agent", err)
	for _, args := range [][]string{
		{"serve", "--addr", "127.0.0.1:0", "--auto-interval=0", "--download-interval=0"},
		{"rules", "apply", "--file", "candidate", "--apply"}, {"auto", "--download"},
	} {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"--config", a.dir, "--json"}, args...))
		deadline, cancel := context.WithTimeout(ctx, time.Second)
		err := cmd.ExecuteContext(deadline)
		cancel()
		assertUpgrade(args[0], err)
		if !json.Valid(out.Bytes()) || strings.Contains(out.String(), a.dir) {
			t.Errorf("%s: expected a redacted JSON error", args[0])
		}
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(original, got) {
		t.Fatal("changed old database")
	}
	if entries, err := os.ReadDir(a.dir); err != nil || len(entries) != 1 {
		t.Fatal("created files beside the old database")
	}
}
