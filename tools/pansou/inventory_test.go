package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func registration(name string) string {
	return fmt.Sprintf(`package sample
const pluginName = %q
const index = "https://index.example/search"
func init() { plugin.RegisterGlobalPlugin(plugin.NewBaseAsyncPlugin(pluginName, 1)) }
`, name)
}

func upstream(t *testing.T, plugin, channel string) string {
	t.Helper()
	dir := t.TempDir()
	put(t, filepath.Join(dir, "main.go"), fmt.Sprintf("package main\nimport _ %q\n// import _ \"pansou/plugin/ignored\"\n", "pansou/plugin/"+plugin))
	put(t, filepath.Join(dir, "plugin", plugin, "search.go"), registration(plugin))
	put(t, filepath.Join(dir, "config/config.go"), `package config
func getEnabledPlugins() []string { return nil }
func getDefaultChannels() []string { return []string{"builtin"} }
`)
	put(t, filepath.Join(dir, "util/parse.go"), `package util
func BuildSearchURL() string { return "https://channel.example/s/" }
`)
	put(t, filepath.Join(dir, "docker-compose.yml"), fmt.Sprintf("services:\n  pansou:\n    environment:\n      - ENABLED_PLUGINS=%s\n      - CHANNELS=%s\n", plugin, channel))
	return dir
}

func discovered(t *testing.T, dir string) []*entry {
	t.Helper()
	entries, err := discover(dir)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestReviewUpdateAndRollback(t *testing.T) {
	before := upstream(t, "sample", "builtin,extra")
	entries := discovered(t, before)
	if len(entries) != 3 {
		t.Fatal("expected plugin and two distinct channels")
	}
	var rows []panwire.Source
	for _, e := range entries {
		s := e.Source
		if s.Policy != "unreviewed" {
			t.Fatal("unexpected permission before review")
		}
		switch e.name {
		case "sample":
			if s.ImportLine != "2" || s.ComposeIndex != "1" || s.Default != "no" {
				t.Fatal("plugin lost registration or Compose metadata")
			}
		case "builtin":
			if s.Default != "yes" || s.ComposeIndex != "1" {
				t.Fatal("default and example must be tracked separately")
			}
		}
		s.Policy = "anonymous"
		s.Methods = "get"
		for origin := range e.origins {
			s.Origins = origin
		}
		rows = append(rows, s)
	}
	var original, candidate, rollback bytes.Buffer
	if err := audit("v1", entries, "v1", rows, &original); err != nil {
		t.Fatal(err)
	}
	after := upstream(t, "added", "new")
	next := discovered(t, after)
	if err := audit("v2", next, "v1", rows, &candidate); err == nil {
		t.Fatal("unreviewed update accepted")
	}
	if strings.Count(candidate.String(), "\tunreviewed\t") != 3 ||
		strings.Contains(candidate.String(), digest("plugin:sample")) ||
		!strings.Contains(candidate.String(), digest("plugin:added")) ||
		!strings.Contains(candidate.String(), digest("tg:builtin")) ||
		strings.Contains(candidate.String(), ".example") {
		t.Fatal("candidate missed changes, dropped default, or disclosed an origin")
	}
	if err := audit("v1", discovered(t, before), "v1", rows, &rollback); err != nil || rollback.String() != original.String() {
		t.Fatal("previous package no longer reproducible")
	}
	if audit("v1", entries, "v1", append(rows, rows[0]), io.Discard) == nil {
		t.Fatal("duplicate review accepted")
	}
	changed := append([]panwire.Source(nil), rows...)
	changed[0].Origins = digest("https://other.example")
	if audit("v1", entries, "v1", changed, io.Discard) == nil {
		t.Fatal("unreviewed destination accepted")
	}
	put(t, filepath.Join(before, "plugin/sample/search.go"), registration("sample")+"\nconst change = 1")
	candidate.Reset()
	if audit("v1", discovered(t, before), "v1", rows, &candidate) == nil || strings.Count(candidate.String(), "\tunreviewed\t") != 1 {
		t.Fatal("modified plugin kept its previous permission")
	}
}

func TestUnexpectedRegistrationAndConfiguration(t *testing.T) {
	for name, contents := range map[string]string{
		"plugin/sample/search.go": registration("different"),
		"config/config.go": `package config
func getEnabledPlugins() []string { return nil }
func getDefaultChannels() []string { return unknown() }
`,
		"main.go":            `package main; import "pansou/plugin/sample"`,
		"docker-compose.yml": "services:\n  pansou:\n    environment: [CHANNELS=x, CHANNELS=y, ENABLED_PLUGINS=sample]",
	} {
		t.Run(name, func(t *testing.T) {
			dir := upstream(t, "sample", "extra")
			put(t, filepath.Join(dir, name), contents)
			if _, err := discover(dir); err == nil {
				t.Fatal("unrecognized input accepted")
			}
		})
	}
}
