package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Value(device.Scope(), ref, "password", ""); err == nil {
		t.Fatal("read a world-readable credential")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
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
	if _, err := vault.DriveHome("baidu", "north", true); err == nil {
		t.Fatal("adopted shared profile")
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
