package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

func TestCredentialsStayWithOriginalService(t *testing.T) {
	s := Credentials{DataDir: t.TempDir()}
	device := Downloader{ID: "main", Driver: "qbittorrent", URL: "https://downloader.example"}
	ref, err := s.Save(device.Scope(), map[string]string{"password": "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_PRIVATE_VALUE", "deployment")
	if value, err := s.Value(device.Scope(), ref, "password", "TEST_PRIVATE_VALUE"); err != nil || value != "deployment" {
		t.Fatal("deployment lost precedence", err)
	}
	t.Setenv("TEST_PRIVATE_VALUE", "")
	if value, err := s.Value(device.Scope(), ref, "password", "TEST_PRIVATE_VALUE"); err != nil || value != "synthetic" {
		t.Fatal("private reference not resolved", err)
	}
	path := filepath.Join(s.DataDir, "credentials", ref)
	moved := device
	moved.URL = "https://other.example"
	if value, err := s.Value(moved.Scope(), ref, "password", ""); err == nil || value != "" || strings.Contains(err.Error(), "synthetic") {
		t.Fatal("disclosed on new endpoint")
	}
	if err := s.Forget(device.Scope(), ref); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("outside", path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Value(device.Scope(), ref, "password", ""); err == nil {
		t.Fatal("followed a credential link")
	}
}

func TestCredentialPermissionsWarnWithoutChangingAccess(t *testing.T) {
	old := rklog.Default()
	t.Cleanup(func() { rklog.SetDefault(old) })
	vault := Credentials{DataDir: t.TempDir()}
	ref, err := vault.Save("original", map[string]string{"password": "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(vault.DataDir, "credentials")
	path := filepath.Join(dir, ref)
	for _, mode := range []os.FileMode{0600, 0700, 0644, 0777} {
		var buf bytes.Buffer
		rklog.SetDefault(rklog.New(&buf, rklog.LevelWarn))
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if value, err := vault.Value("original", ref, "password", ""); err != nil || value != "synthetic" {
				t.Fatalf("mode %04o: credential unavailable: %v", mode, err)
			}
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("changed mode %04o", mode)
		}
		if mode == 0600 {
			if buf.Len() != 0 {
				t.Fatal("warning on default permissions")
			}
			continue
		}
		var line map[string]any
		if json.Unmarshal(buf.Bytes(), &line) != nil || line["level"] != "warn" || line["mode"] != fmt.Sprintf("%04o", mode) {
			t.Fatal("expected one warning with actual mode")
		}
		for _, private := range []string{dir, ref, "synthetic", "original"} {
			if strings.Contains(buf.String(), private) {
				t.Fatal("permission warning leaked private data")
			}
		}
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Value("different", ref, "password", ""); err == nil {
		t.Fatal("sharing bypassed credential scope")
	}
	if _, err := vault.Save("second", map[string]string{"password": "another"}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0777 {
		t.Fatal("changed credentials directory")
	}
}

func TestServiceCatalogIsExplicitAndHasIndependentRoles(t *testing.T) {
	d := Downloader{ID: "a", Driver: "transmission", URL: "http://transfer.example", SavePath: "/downloads", Category: "tv"}
	s := Services{Downloaders: []Downloader{d}, DefaultDownloaderID: "a"}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	s.DefaultDownloaderID = ""
	if err := s.Validate(); err == nil {
		t.Fatal("chose an implicit downloader")
	}
	s.DefaultDownloaderID = "a"
	d.ID = "b"
	s.Downloaders = append(s.Downloaders, d)
	if err := s.Validate(); err == nil {
		t.Fatal("registered the same device twice")
	}
	s = Services{Drives: []Drive{{ID: "local", Provider: "aliyun", Root: "/inbox"}}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	s.Drives = append(s.Drives, Drive{ID: "other", Provider: "baidu", Root: "/inbox/other"})
	if err := s.Validate(); err == nil {
		t.Fatal("accepted overlapping delivery roots")
	}
	for _, address := range []string{"http://user@i.example", "https://i.example/api?key=value", "file:///etc"} {
		if err := (Indexer{ID: "i", Driver: "torznab", URL: address}).Validate(); err == nil {
			t.Fatalf("accepted unsafe endpoint")
		}
	}
}

func TestOfficialDrivesHaveScopedPrivateProfiles(t *testing.T) {
	vault := Credentials{DataDir: t.TempDir()}
	if _, err := vault.DriveHome("baidu", "north", false); err == nil {
		t.Fatal("probe created credentials")
	}
	first, err := vault.DriveHome("baidu", "north", true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := vault.DriveHome("quark", "north", true)
	if err != nil || first == second {
		t.Fatal("profiles overlap")
	}
	if _, err := vault.DriveHome("quark", "../other", true); err == nil {
		t.Fatal("invalid profile")
	}
	if err := os.Chmod(first, 0755); err != nil {
		t.Fatal(err)
	}
	if path, err := vault.DriveHome("baidu", "north", true); err != nil || path != first {
		t.Fatal("shared profile unavailable", err)
	}
	s := Services{Drives: []Drive{{ID: "one", Official: true, Provider: "baidu", Account: strings.Repeat("a", 64)}, {ID: "two", Official: true, Provider: "quark", Account: strings.Repeat("b", 64), Destination: "0"}}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if s.Drives[0].RemoteFolder() != "/apps/bdpan" {
		t.Fatal("Baidu app directory")
	}
	bound := s.Drives[1].Identity()
	s.Drives[1].Destination = "child"
	if bound == s.Drives[1].Identity() {
		t.Fatal("unbound destination")
	}
	s.Drives[1].Destination = ""
	if s.Validate() == nil {
		t.Fatal("assumed Quark root")
	}
	s.Drives[1].Destination = "0"
	s.Drives[0].Destination = "/apps/bdpan/../elsewhere"
	if s.Validate() == nil {
		t.Fatal("invalid app destination")
	}
}
