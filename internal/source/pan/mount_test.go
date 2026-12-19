package pan

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeMounts writes a /proc/mounts fixture and returns its path.
func writeMounts(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mounts")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write mounts fixture: %v", err)
	}
	return path
}

func TestReadMountsParsesRcloneOnly(t *testing.T) {
	path := writeMounts(t, strings.Join([]string{
		"/dev/sda1 / ext4 rw,relatime 0 0",
		"proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0",
		"example-drive:remote/folder /mnt/example-drive fuse.rclone rw,nosuid,nodev,relatime,user_id=0,group_id=0,allow_other 0 0",
		"rclone:quark /vol02/quark fuse.rclone rw 0 0",
		"",
		"short line",
	}, "\n"))

	mounts, err := ReadMounts(path)
	if err != nil {
		t.Fatalf("ReadMounts: %v", err)
	}
	if len(mounts) != 2 {
		t.Fatalf("mounts = %+v, want 2 rclone entries", mounts)
	}
	if mounts[0].Device != "example-drive:remote/folder" ||
		mounts[0].Path != "/mnt/example-drive" ||
		mounts[0].FSType != "fuse.rclone" {
		t.Errorf("mounts[0] = %+v", mounts[0])
	}
	if mounts[1].Device != "rclone:quark" || mounts[1].Path != "/vol02/quark" {
		t.Errorf("mounts[1] = %+v", mounts[1])
	}
}

func TestReadMountsNoRcloneReturnsEmptySlice(t *testing.T) {
	path := writeMounts(t, "/dev/sda1 / ext4 rw 0 0\nproc /proc proc rw 0 0\n")
	mounts, err := ReadMounts(path)
	if err != nil {
		t.Fatalf("ReadMounts: %v", err)
	}
	if mounts == nil {
		t.Fatal("mounts = nil, want an empty non-nil slice for stable JSON")
	}
	if len(mounts) != 0 {
		t.Fatalf("mounts = %+v, want none", mounts)
	}
}

func TestReadMountsUnescapesOctal(t *testing.T) {
	path := writeMounts(t, `rclone:quark /vol02/my\040disk fuse.rclone rw 0 0`+"\n")
	mounts, err := ReadMounts(path)
	if err != nil {
		t.Fatalf("ReadMounts: %v", err)
	}
	if len(mounts) != 1 || mounts[0].Path != "/vol02/my disk" {
		t.Fatalf("mounts = %+v, want the decoded space", mounts)
	}
}

func TestReadMountsMissingFile(t *testing.T) {
	_, err := ReadMounts(filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Fatal("ReadMounts returned nil for a missing file")
	}
	if !strings.Contains(err.Error(), "read mount table") {
		t.Errorf("error = %q, want context", err)
	}
}

// TestDetectMountsNonLinux proves the non-Linux branch returns empty instead
// of panicking, without needing a non-Linux runner.
func TestDetectMountsNonLinux(t *testing.T) {
	for _, goos := range []string{"darwin", "windows"} {
		mounts, err := detectMounts(goos, filepath.Join(t.TempDir(), "does-not-exist"))
		if !errors.Is(err, ErrMountsUnsupported) {
			t.Errorf("%s: err = %v, want ErrMountsUnsupported", goos, err)
		}
		if mounts == nil || len(mounts) != 0 {
			t.Errorf("%s: mounts = %+v, want empty non-nil", goos, mounts)
		}
	}
}

func TestDetectMountsOnThisMachineDoesNotPanic(t *testing.T) {
	mounts, err := DetectMounts()
	if err != nil && !errors.Is(err, ErrMountsUnsupported) {
		t.Fatalf("DetectMounts: %v", err)
	}
	if err == nil && mounts == nil {
		t.Fatal("DetectMounts = nil mounts with nil error")
	}
}
