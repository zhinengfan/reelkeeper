package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
