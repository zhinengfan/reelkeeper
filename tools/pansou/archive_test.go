package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bundle(t *testing.T, commit, license, extra string) (pin, []byte) {
	t.Helper()
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	writer := tar.NewWriter(z)
	if err := writer.WriteHeader(&tar.Header{
		Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": commit}, Format: tar.FormatPAX,
	}); err != nil {
		t.Fatal(err)
	}
	for _, file := range [][2]string{{"LICENSE", license}, {"main.go", "package main"}, {"ignored.sh", "ignored"}, {"plugin/sample/skip_test.go", "ignored"}, {extra, ""}} {
		hdr := &tar.Header{Name: "pansou-" + commit + "/" + file[0], Size: int64(len(file[1])), Typeflag: tar.TypeReg}
		if file[0] == "symlink" {
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, "../other"
		}
		if err := writer.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, file[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return pin{commit, fmt.Sprintf("%x", sha256.Sum256(data.Bytes()))}, data.Bytes()
}

func TestPinnedArchive(t *testing.T) {
	license, err := os.ReadFile("LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	p, data := bundle(t, commit, string(license), "config/config.go")
	dir := t.TempDir()
	if err := p.unpack(bytes.NewReader(data), dir); err != nil {
		t.Fatal(err)
	}
	for name, wanted := range map[string]bool{"main.go": true, "config/config.go": true, "ignored.sh": false, "plugin/sample/skip_test.go": false} {
		_, err := os.Stat(filepath.Join(dir, name))
		if (err == nil) != wanted {
			t.Fatalf("unexpected extraction of %s", name)
		}
	}
	if p.unpack(bytes.NewReader(append(data, 0)), t.TempDir()) == nil {
		t.Fatal("accepted altered archive")
	}
	p.commit = strings.Repeat("b", 40)
	if p.unpack(bytes.NewReader(data), t.TempDir()) == nil {
		t.Fatal("accepted another commit")
	}
	for _, extra := range []string{"symlink", "../leak.go", "main.go", "plugin/../alt.go"} {
		p, data := bundle(t, commit, string(license), extra)
		if p.unpack(bytes.NewReader(data), t.TempDir()) == nil {
			t.Fatalf("accepted %s", extra)
		}
	}
	p, data = bundle(t, commit, "changed terms", "config/config.go")
	if p.unpack(bytes.NewReader(data), t.TempDir()) == nil {
		t.Fatal("accepted unreviewed license")
	}
}

func TestBuildDiagnosticsHideLocalPaths(t *testing.T) {
	for _, failure := range []error{
		&os.PathError{Op: "read", Path: "private/archive", Err: os.ErrNotExist},
		&os.LinkError{Op: "rename", Old: "private/temp", New: "private/package", Err: os.ErrExist},
	} {
		if strings.Contains(diagnostic(failure).Error(), "private") {
			t.Fatal("build error exposed a local path")
		}
	}
}
