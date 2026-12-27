package store_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestSchemaInitLogsOneLine(t *testing.T) {
	original := rklog.Default()
	t.Cleanup(func() { rklog.SetDefault(original) })
	var buf bytes.Buffer
	rklog.SetDefault(rklog.New(&buf, rklog.LevelInfo))

	dbPath := t.TempDir() + "/registry.db"
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want exactly 1: %v", len(lines), lines)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, lines[0])
	}
	if line["msg"] != "store.schema_initialized" {
		t.Errorf("msg = %v, want store.schema_initialized", line["msg"])
	}
	if _, exists := line["path"]; exists || strings.Contains(buf.String(), dbPath) {
		t.Error("registry initialization disclosed the local path")
	}
	if line["version"] != float64(4) {
		t.Errorf("version = %v, want the registry schema version 4", line["version"])
	}
	if objects, ok := line["objects"].(float64); !ok || objects <= 0 {
		t.Errorf("objects = %v, want a positive object count", line["objects"])
	}
	if line["level"] != "info" {
		t.Errorf("level = %v, want info", line["level"])
	}
	_ = s.Close()

	// Reopen: the schema is already current, so nothing new is logged.
	buf.Reset()
	s2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	_ = s2.Close()
	if strings.TrimSpace(buf.String()) != "" {
		t.Errorf("reopen logged %q, want silence", buf.String())
	}
}
