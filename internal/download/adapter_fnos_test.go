package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func fnosDriver(t *testing.T, script string) *FNOSDownloader {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fnos-cli"), []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	c, err := bt.NewFNOS(bt.FNOSConfig{Profile: "nas"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewFNOSDownloader("nas", c)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestFNOSManualOnly(t *testing.T) {
	ctx := context.Background()
	record := filepath.Join(t.TempDir(), "calls")
	d := fnosDriver(t, fmt.Sprintf(`
echo "$*" >> '%s'
[ "$*" = "--profile nas download ls" ]
echo '{"tasks":[{"id":12,"uri":"private-response","name":"example"}]}'`, record))
	var driver BTDownloader = d
	var selector FileSelector = d
	if driver.InstanceID() != "nas" || driver.Kind() != "bt" || driver.Capabilities() != (Capabilities{}) {
		t.Fatal("advertised unverified capabilities")
	}
	if err := d.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := selector.SelectionSupported(ctx); err != nil || ok {
		t.Fatalf("unexpected selection support %t %v", ok, err)
	}
	h := ExternalHandle{InstanceID: "nas", ID: strings.Repeat("a", 40)}
	for _, err := range []error{
		driver.Submit(ctx, SubmitRequest{Handle: h, Stopped: true}),
		driver.Submit(ctx, SubmitRequest{Handle: h}),
		selector.SetFilePriority(ctx, h, []int{0}, 1), selector.Start(ctx, h), selector.Stop(ctx, h),
	} {
		if !errors.Is(err, ErrFNOSManualHandoff) || !errors.Is(err, ErrUnsupported) || !errors.Is(err, bt.ErrCommandNotSent) {
			t.Fatalf("unexpected gate %v", err)
		}
	}
	if _, found, err := driver.Inspect(ctx, h); found || !errors.Is(err, ErrFNOSManualHandoff) {
		t.Fatalf("unverified ownership %v %v", found, err)
	}
	if files, err := driver.ListFiles(ctx, h); len(files) != 0 || !errors.Is(err, ErrFNOSManualHandoff) {
		t.Fatalf("unverified files %v", err)
	}
	if err := driver.Cancel(ctx, h); !errors.Is(err, ErrFNOSManualHandoff) {
		t.Fatalf("unverified cancel %v", err)
	}
	calls, err := os.ReadFile(record)
	if err != nil || string(calls) != "--profile nas download ls\n" {
		t.Fatal("manual-only driver invoked additional commands")
	}
}

func TestFNOSProbePath(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ep.mkv"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir  string
		completion int
		file       string
		want       error
	}{
		{"match", root, 12, `{"index":0,"name":"ep.mkv","size":3,"priority":1,"progress":1}`, nil},
		{"different root", root + "-another", 12, `{}`, ErrPathUnverified},
		{"no completion", root, 0, `{}`, ErrPathUnverified},
		{"size mismatch", root, 12, `{"index":0,"name":"ep.mkv","size":4,"priority":1,"progress":1}`, ErrPathMismatch},
		{"skipped", root, 12, `{"index":0,"name":"ep.mkv","size":3,"priority":0,"progress":1}`, ErrPathUnverified},
		{"incomplete", root, 12, `{"index":0,"name":"ep.mkv","size":3,"priority":1,"progress":0.9}`, ErrPathUnverified},
		{"mixed progress", root, 12, `{"index":0,"name":"ep.mkv","size":3,"priority":1,"progress":1},{"index":1,"name":"other.mkv","size":3,"priority":1,"progress":0.2}`, ErrPathUnverified},
		{"missing selection", root, 12, `{"index":0,"name":"ep.mkv","size":3,"priority":1,"progress":1},{"index":1,"name":"other.mkv","size":3,"progress":1}`, ErrPathUnverified},
		{"escape", root, 12, `{"index":0,"name":"../ep.mkv","size":3,"priority":1,"progress":1}`, ErrPathMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := fnosDriver(t, fmt.Sprintf(`
case "$*" in
  "--profile nas download ls") echo '{"tasks":[{"id":42,"save_dir":"%s"}]}' ;;
  "--profile nas download info 42") echo '{"result":"succ","data":{"body":{"save_path":"%s","completion_date":%d}}}' ;;
  "--profile nas download files 42") echo '{"code":200,"body":[%s]}' ;;
  *) exit 1 ;;
esac`, root, tc.dir, tc.completion, tc.file))
			var probe PathProbe = d
			if err := probe.ProbePath(ctx, root, "local"); !errors.Is(err, tc.want) {
				t.Fatalf("path result %v, want %v", err, tc.want)
			}
		})
	}
}
