package setup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

func TestReceiptReplayAndConflict(t *testing.T) {
	dir := t.TempDir()
	lookup := func(value string) (*Receipt, *string, error) { return Lookup[string](dir, "agent", "once", value) }
	r, previous, err := lookup("first")
	if err != nil || previous != nil {
		t.Fatal(err)
	}
	competing, _, err := lookup("first")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Start(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lookup("first"); !errors.Is(err, ErrInterrupted) {
		t.Fatal(err)
	}
	if err := competing.Start(); !errors.Is(err, ErrRequestConflict) {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Dir(r.path), r.path} {
		if err := os.Chmod(path, 0777); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Finish("done"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(r.path); err != nil || info.Mode().Perm() != 0777 {
		t.Fatal("changed receipt permissions")
	}
	if _, prior, err := lookup("first"); err != nil || prior == nil || *prior != "done" {
		t.Fatal("lost original result")
	}
	if _, _, err := lookup("second"); !errors.Is(err, ErrRequestConflict) {
		t.Fatal(err)
	}
	if _, prior, err := Lookup[string](dir, "admin", "once", "first"); err != nil || prior != nil {
		t.Fatal("cross-role replay")
	}
}

func TestDeviceVerificationBindsConfigAndIdentity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEVICE_USER", "test-user")
	d := config.Downloader{ID: "a", Driver: "qbittorrent", URL: "https://device.invalid", UsernameEnv: "DEVICE_USER", SavePath: "/landing", Category: "test"}
	vault := config.Credentials{DataDir: dir}
	if Verified(d, vault) {
		t.Fatal("assumed a new device was verified")
	}
	if _, err := os.Lstat(filepath.Join(dir, "setup-state")); !os.IsNotExist(err) {
		t.Fatal("status mutated state")
	}
	if err := RecordVerification(d, vault, true); err != nil {
		t.Fatal(err)
	}
	if !Verified(d, vault) {
		t.Fatal("verification missing")
	}
	for _, f := range []func(*config.Downloader){
		func(d *config.Downloader) { d.ID = "b" },
		func(d *config.Downloader) { d.URL = "http://other.invalid" },
		func(d *config.Downloader) { d.SavePath = "/other" },
		func(d *config.Downloader) { d.Drain = true },
	} {
		other := d
		f(&other)
		if Verified(other, vault) {
			t.Fatal("verification crossed an identity boundary")
		}
	}
	t.Setenv("DEVICE_USER", "replacement")
	if Verified(d, vault) {
		t.Fatal("verification survived account change")
	}
}
