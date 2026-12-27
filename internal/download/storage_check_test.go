package download

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSharedDirectoryProof(t *testing.T) {
	root := t.TempDir()
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	f := ExternalFile{Priority: 1, Progress: 1, Size: 3}
	for _, name := range []string{"link", "../other", other, "missing"} {
		f.Name = name
		if err := CompareFiles(root, []ExternalFile{f}); !errors.Is(err, ErrPathMismatch) {
			t.Fatalf("accepted unsafe path: %v", err)
		}
	}
	f.Priority = 0
	if !errors.Is(CompareFiles(root, []ExternalFile{f}), ErrPathUnverified) {
		t.Fatal("skipped file cannot prove a mount")
	}
}
