package main

// Owner decision 13 through the real CLI: an explicit save intent created with
// `rk library save enable` survives preview→apply and keeps the saved file.
// All paths are temp dirs; no real media root or registry is touched.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
)

func TestLibraryCleanupCLISaveIntentProtectsSavedFile(t *testing.T) {
	dir, mediaRoot, prunedMP4, prunedStrm, _, _ := seedCleanupCLI(t)
	wantStrm, err := os.ReadFile(prunedStrm)
	if err != nil {
		t.Fatalf("read strm: %v", err)
	}
	wantMP4, err := os.ReadFile(prunedMP4)
	if err != nil {
		t.Fatalf("read mp4: %v", err)
	}

	if _, _, err := runRK(t, "--config", dir, "library", "save", "enable",
		"--tmdb", "1", "--scope", "episode", "--season", "1", "--episode", "2"); err != nil {
		t.Fatalf("library save enable: %v", err)
	}

	planPath := filepath.Join(t.TempDir(), "save-intent-plan.json")
	preview, _, err := runRoot(t, "library", "cleanup", "--config", dir,
		"--media-root", mediaRoot, "--json", "--plan-out", planPath)
	if err != nil {
		t.Fatalf("cleanup preview: %v\n%s", err, preview)
	}
	if !strings.Contains(preview, lifecycle.ReasonSaveIntentProtected) {
		t.Fatalf("preview does not name the protection:\n%s", preview)
	}
	var report lifecycle.LibraryCleanupReport
	if err := json.Unmarshal([]byte(preview), &report); err != nil {
		t.Fatalf("decode preview: %v\n%s", err, preview)
	}
	foundProtected := false
	for _, entry := range report.Actions {
		if entry.Path == prunedStrm {
			foundProtected = true
			if entry.Action != lifecycle.CleanupActionSkip || entry.Reason != lifecycle.ReasonSaveIntentProtected {
				t.Fatalf("preview action for protected file = %+v, want skip/%s", entry, lifecycle.ReasonSaveIntentProtected)
			}
		}
	}
	if !foundProtected {
		t.Fatal("preview has no action for the protected file")
	}

	applied, _, err := runRoot(t, "library", "cleanup", "--config", dir,
		"--media-root", mediaRoot, "--json", "--apply", "--plan", planPath)
	if err != nil {
		t.Fatalf("cleanup apply: %v\n%s", err, applied)
	}
	for _, path := range []string{prunedStrm, prunedMP4} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("protected file %q was touched: %v", path, statErr)
		}
	}
	gotStrm, err := os.ReadFile(prunedStrm)
	if err != nil || string(gotStrm) != string(wantStrm) {
		t.Fatalf("protected strm bytes changed: got %q (err %v), want %q", gotStrm, err, wantStrm)
	}
	gotMP4, err := os.ReadFile(prunedMP4)
	if err != nil || string(gotMP4) != string(wantMP4) {
		t.Fatalf("protected mp4 bytes changed: got %d bytes (err %v), want %d", len(gotMP4), err, len(wantMP4))
	}
}
