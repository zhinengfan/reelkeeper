package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/match"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const cliRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`

const cliSources = `cms:
  - key: stub
    name: 测试站
    api: https://example.test/api.php/provide/vod/
    referer: https://example.test/
    alive: true
`

const cliHooks = `hooks:
  on_available: []
`

// writeCLIConfigDir creates a complete data directory for command tests.
func writeCLIConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		rules.RulesFile:       cliRules,
		rules.CorrectionsFile: "corrections: []\n",
		rules.SourcesFile:     cliSources,
		rules.HooksFile:       cliHooks,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// runRoot executes rk with args and returns stdout/stderr.
func runRoot(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	root := newRootCmd()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

func seedDecision(t *testing.T, dir string, raw string, year int) int64 {
	t.Helper()
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer registryStore.Close()
	id, err := registryStore.PushDecision(context.Background(), match.KindNoMatch, match.QueuePayload{
		RawTitle: raw, Year: year, MediaType: "tv",
	})
	if err != nil {
		t.Fatalf("PushDecision: %v", err)
	}
	return id
}

// TestMatchConfirmCLIDoesAllThreeThings end to end:
// title update + alias + corrections.yaml append, through the real CLI.
func TestMatchConfirmCLIDoesAllThreeThings(t *testing.T) {
	dir := writeCLIConfigDir(t)
	queueID := seedDecision(t, dir, "信号", 2016)

	stdout, stderr, err := runRoot(t, "match", "confirm", strconv.FormatInt(queueID, 10),
		"--tmdb", "94796", "--note", "确认是韩剧 tvN", "--by", "ai", "--config", dir)
	if err != nil {
		t.Fatalf("match confirm: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	for _, want := range []string{"confirmed", "title:", "alias:      written", "correction: written"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q:\n%s", want, stdout)
		}
	}

	// 1/3 title updated and advanced to Matched.
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer registryStore.Close()
	ctx := context.Background()
	title, err := registryStore.GetTitle(ctx, 94796)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if title.State != registry.StateMatched {
		t.Errorf("state = %s, want Matched", title.State)
	}
	// 2/3 alias written.
	if tmdbID, found, err := registryStore.GetAlias(ctx, "信号"); err != nil || !found || tmdbID != 94796 {
		t.Errorf("alias = %d found=%v err=%v", tmdbID, found, err)
	}
	// Queue item resolved.
	decision, err := registryStore.GetDecision(ctx, queueID)
	if err != nil {
		t.Fatalf("GetDecision: %v", err)
	}
	if decision.ResolvedAt == nil {
		t.Error("decision still pending after confirm")
	}

	// 3/3 correction appended, still valid YAML with provenance.
	path := filepath.Join(dir, rules.CorrectionsFile)
	doc, err := rules.LoadCorrectionsFile(path)
	if err != nil {
		t.Fatalf("LoadCorrectionsFile: %v", err)
	}
	if len(doc.Corrections) != 1 {
		t.Fatalf("corrections = %d, want 1", len(doc.Corrections))
	}
	added := doc.Corrections[0]
	if added.Pattern != "^信号$" || added.TMDBID != 94796 || added.Year != 2016 {
		t.Errorf("correction = %+v", added)
	}
	if added.AddedBy != rules.AddedByAI || added.AddedAt == "" {
		t.Errorf("provenance = %+v", added)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read corrections: %v", err)
	}
	body := string(raw)
	for _, want := range []string{"  - pattern: ^信号$", "    added_by: ai", `    added_at: "`} {
		if !strings.Contains(body, want) {
			t.Errorf("yaml missing %q:\n%s", want, body)
		}
	}
	t.Logf("appended corrections.yaml:\n%s", body)
}

// TestMatchRunCLIUsesCorrection proves the CLI pipeline order: a correction is
// answered without a TMDB client (no key is set in this shell).
func TestMatchRunCLIUsesCorrection(t *testing.T) {
	dir := writeCLIConfigDir(t)
	if err := os.WriteFile(filepath.Join(dir, rules.CorrectionsFile), []byte(`corrections:
  - pattern: "^信号$"
    year: 2016
    tmdb_id: 65432
    added_by: ai
    added_at: "2026-10-23"
`), 0o644); err != nil {
		t.Fatalf("write corrections: %v", err)
	}

	stdout, stderr, err := runRoot(t, "match", "run", "--title", "信号", "--year", "2016", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("match run: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var decoded matchRunItem
	if err := json.Unmarshal([]byte(stdout), &decoded); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, stdout)
	}
	if decoded.Source != match.SourceCorrection || decoded.TmdbID != 65432 {
		t.Errorf("decoded = %+v", decoded)
	}
}

func TestMatchPendingCLI(t *testing.T) {
	dir := writeCLIConfigDir(t)
	queueID := seedDecision(t, dir, "待定的剧", 2021)

	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.PushDecision(context.Background(), registry.KindNoSource, map[string]string{"name": "缺源作品"}); err != nil {
		t.Fatal(err)
	}
	ambiguousID, err := st.PushDecision(context.Background(), registry.KindMatchAmbiguous, map[string]string{"raw_title": "未匹配作品"})
	if err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runRoot(t, "match", "pending", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("match pending: %v", err)
	}
	var items []pendingItem
	if err := json.Unmarshal([]byte(stdout), &items); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, stdout)
	}
	if len(items) != 2 || items[0].ID != queueID || items[0].RawTitle != "待定的剧" || items[1].ID != ambiguousID {
		t.Fatalf("items = %+v", items)
	}
}
