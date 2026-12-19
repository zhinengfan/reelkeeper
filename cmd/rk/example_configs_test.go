package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/events"
)

func TestExampleConfigsAreAValidFreshInstall(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"rules", "corrections", "sources", "hooks",
		"selection.cms", "selection.bt", "selection.pan",
	} {
		src := filepath.Join("..", "..", "configs", name+".example.yaml")
		body, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read example config %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".yaml"), body, 0o644); err != nil {
			t.Fatalf("write %s.yaml: %v", name, err)
		}
	}
	out, diag, err := runRoot(t, "rules", "validate", "--config", dir)
	if err != nil || !strings.Contains(out, "rules validate: OK") {
		t.Fatalf("rules validate: %v\n%s%s", err, out, diag)
	}
}

// TestExampleHooksShipDisabled pins the open-source promise: the example carries
// no enabled subscription, so a new install delivers nothing until the operator
// fills in their own endpoint.
func TestExampleHooksShipDisabled(t *testing.T) {
	subs, err := events.LoadSubscribers(filepath.Join("..", "..", "configs", "hooks.example.yaml"))
	if err != nil {
		t.Fatalf("load hooks.example.yaml: %v", err)
	}
	if n := len(subs); n != 0 {
		t.Fatalf("hooks.example.yaml ships %d enabled subscription(s); the example must not point at any host", n)
	}
}
