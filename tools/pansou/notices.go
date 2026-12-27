package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func copyNotice(out, name, path string) error {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return fmt.Errorf("missing notice %s", name)
	}
	file := filepath.Join(out, name)
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		return err
	}
	return os.WriteFile(file, data, 0644)
}

// Check the linked modules as well as go list. An updated dependency is a
// review decision even when it happens to use the same license filename.
func (t target) notices(bin, dir string) error {
	info, err := buildinfo.ReadFile(bin)
	if err != nil {
		return err
	}
	linked := map[string]bool{}
	for _, m := range info.Deps {
		if m.Replace != nil {
			return errors.New("unexpected module replacement")
		}
		linked[m.Path+" "+m.Version] = true
	}
	modules, err := t.modules()
	if err != nil {
		return err
	}
	lock, err := os.ReadFile("dependencies.tsv")
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSpace(string(lock)), "\n")
	matched := []string{lines[0]}
	for _, line := range lines[1:] {
		fields := strings.Split(line, "\t")
		if len(fields) != 5 || fields[3] == "" || fields[3] == "?" {
			return errors.New("invalid dependency review")
		}
		if fields[2] != "both" && fields[2] != t.arch {
			continue
		}
		key := fields[0] + " " + fields[1]
		if !linked[key] || modules[key] == "" {
			return fmt.Errorf("review changed dependency %s", key)
		}
		for _, file := range strings.Split(fields[4], ",") {
			if !filepath.IsLocal(file) {
				return errors.New("invalid notice path")
			}
			if err := copyNotice(dir, filepath.Join("modules", fields[0]+"@"+fields[1], file), filepath.Join(modules[key], file)); err != nil {
				return err
			}
		}
		matched = append(matched, line)
		delete(linked, key)
		delete(modules, key)
	}
	if len(linked) != 0 || len(modules) != 0 {
		return errors.New("unreviewed module in search child, update dependencies.tsv")
	}
	for name, path := range map[string]string{
		"pansou/LICENSE":       "LICENSE",
		"pansou/upstream.lock": "upstream.lock",
		"pansou/sources.tsv":   "../../internal/source/pan/panwire/sources.tsv",
		"reelkeeper/LICENSE":   "../../LICENSE",
		"THIRD_PARTY.md":       "../../THIRD_PARTY.md",
		"go/LICENSE":           filepath.Join(runtime.GOROOT(), "LICENSE"),
		"go/PATENTS":           filepath.Join(runtime.GOROOT(), "PATENTS"),
	} {
		if err := copyNotice(dir, name, path); err != nil {
			return err
		}
	}
	for _, module := range []string{"crypto", "net", "sys", "text"} {
		for _, notice := range []string{"LICENSE", "PATENTS"} {
			file := filepath.Join("src", "vendor", "golang.org", "x", module, notice)
			if err := copyNotice(dir, filepath.Join("go", file), filepath.Join(runtime.GOROOT(), file)); err != nil {
				return err
			}
		}
	}
	return os.WriteFile(filepath.Join(dir, "dependencies.tsv"), []byte(strings.Join(matched, "\n")+"\n"), 0644)
}
