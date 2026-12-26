package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

type target struct {
	dir, goos, arch string
}

func (t target) goCmd(args ...string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), args...)
	cmd.Dir = t.dir
	cmd.Env = append(os.Environ(), "GOOS="+t.goos, "GOARCH="+t.arch, "CGO_ENABLED=0", "GOWORK=off", "GOTOOLCHAIN=local", "GOFLAGS=-mod=readonly")
	return cmd
}

func (t target) fixture(path string) error {
	if !filepath.IsAbs(path) || t.goos != runtime.GOOS || t.arch != runtime.GOARCH {
		return errors.New("fixture needs an absolute directory and native target")
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	cmd := t.goCmd("test", "-c", "-buildvcs=false", "-trimpath", "-ldflags=-s -w -buildid=", "-o", filepath.Join(path, "rk-pansearch-fixture"), "./rksearch")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build offline search fixture: %w", err)
	}
	return nil
}

// Go's diagnostics can contain upstream plugin paths and raw plugin output.
// Only publish our top-level test names, never the captured lines.
var failedTest = regexp.MustCompile(`(?m)^--- FAIL: (Test[A-Za-z0-9_]+) \(`)

func (t target) build(out string, test bool) error {
	if test {
		if t.goos != runtime.GOOS || t.arch != runtime.GOARCH {
			return errors.New("run tests on the native host")
		}
		check := t.goCmd("test", "-count=1", "-timeout=90s", "./rksearch/...")
		if log, err := check.Output(); err != nil {
			for _, match := range failedTest.FindAllSubmatch(log, -1) {
				fmt.Fprintln(os.Stderr, "failed test", string(match[1]))
			}
			return fmt.Errorf("offline search tests: %w", err)
		}
		fmt.Println("offline search tests passed")
	}
	if out == "" {
		return nil
	}
	if !filepath.IsAbs(out) {
		return errors.New("-out must be an absolute directory")
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		return errors.New("-out must name a new package directory")
	}
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return err
	}
	pkg, err := os.MkdirTemp(filepath.Dir(out), ".rk-pansearch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(pkg)
	bin := filepath.Join(pkg, "rk-pansearch")
	build := t.goCmd("build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w -buildid=", "-o", bin, "./rksearch")
	if err := build.Run(); err != nil {
		return fmt.Errorf("build search child: %w", err)
	}
	if err := t.notices(bin, filepath.Join(pkg, "licenses")); err != nil {
		return err
	}
	artifact, err := os.Stat(bin)
	if err != nil {
		return err
	}
	if err := os.Chmod(pkg, 0755); err != nil {
		return err
	}
	if err := os.Rename(pkg, out); err != nil {
		return err
	}
	fmt.Printf("rk-pansearch %s/%s %d bytes\n", t.goos, t.arch, artifact.Size())
	return nil
}

func (t target) modules() (map[string]string, error) {
	format := "{{if and .Module (not .Module.Main)}}{{.Module.Path}} {{.Module.Version}}\t{{.Module.Dir}}{{end}}"
	list := t.goCmd("list", "-deps", "-f", format, "./rksearch")
	var out bytes.Buffer
	list.Stdout = &out
	if err := list.Run(); err != nil {
		return nil, fmt.Errorf("list search dependencies: %w", err)
	}
	modules := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		if name, path, ok := strings.Cut(line, "\t"); ok {
			modules[name] = path
		}
	}
	return modules, nil
}
