package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const archiveLimit = 32 << 20

type pin struct {
	commit string
	digest string
}

func readPin() (pin, error) {
	b, err := os.ReadFile("upstream.lock")
	if err != nil {
		return pin{}, err
	}
	p := strings.Fields(string(b))
	if len(p) != 2 || len(p[0]) != 40 || len(p[1]) != 64 {
		return pin{}, errors.New("expected full commit and SHA-256 in upstream.lock")
	}
	if _, err := hex.DecodeString(p[0] + p[1]); err != nil {
		return pin{}, errors.New("invalid upstream pin")
	}
	return pin{p[0], p[1]}, nil
}

func (p pin) open(ctx context.Context, file string) (io.ReadCloser, error) {
	if file != "" {
		return os.Open(file)
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://codeload.github.com/fish2018/pansou/tar.gz/"+p.commit, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("cannot download pinned PanSou archive")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("archive HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// GitHub records the original commit in the archive's global PAX header.
func (p pin) unpack(r io.Reader, dir string) error {
	b, err := io.ReadAll(io.LimitReader(r, archiveLimit+1))
	if err != nil || len(b) > archiveLimit || fmt.Sprintf("%x", sha256.Sum256(b)) != p.digest {
		return errors.New("archive size or SHA-256 mismatch")
	}
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer z.Close()
	tr := tar.NewReader(io.LimitReader(z, 128<<20))
	meta, err := tr.Next()
	if err != nil || meta.Typeflag != tar.TypeXGlobalHeader || meta.PAXRecords["comment"] != p.commit {
		return errors.New("archive commit mismatch")
	}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(h.Name, "pansou-"+p.commit+"/")
		if !ok || (name != "" && !filepath.IsLocal(name)) {
			return errors.New("unexpected archive path")
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg || filepath.Clean(name) != name {
			return errors.New("unsupported archive entry")
		}
		if !buildInput(name) {
			continue
		}
		dest := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	license, err := os.ReadFile("LICENSE")
	if err != nil {
		return err
	}
	got, err := os.ReadFile(filepath.Join(dir, "LICENSE"))
	if err != nil || !bytes.Equal(license, got) {
		return errors.New("upstream LICENSE changed")
	}
	return nil
}

func buildInput(name string) bool {
	switch name {
	case "main.go", "go.mod", "go.sum", "LICENSE", "docker-compose.yml":
		return true
	}
	top, _, _ := strings.Cut(name, "/")
	switch top {
	case "config", "plugin", "model", "util":
		return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
	}
	return false
}
