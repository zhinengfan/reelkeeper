package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// TestRulesValidateCLIValid checks the happy path against all four documents.
func TestRulesValidateCLIValid(t *testing.T) {
	dir := writeCLIConfigDir(t)
	stdout, stderr, err := runRoot(t, "rules", "validate", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("rules validate: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var report rulesValidateReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, stdout)
	}
	if !report.OK || report.Errors != 0 {
		t.Fatalf("report = %+v", report)
	}
}

func TestRulesValidateCLIRuntimeSettings(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "http://rk.test:7570")
	dir := writeCLIConfigDir(t)
	for name, body := range map[string]string{
		rules.RulesFile: "limits: {max_episodes_per_title: -1}\nrouting: [{when: {typo: true}}]\n",
		rules.HooksFile: "hooks: {on_any: [{url: missing-scheme}]}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stdout, _, err := runRoot(t, "rules", "validate", "--config", dir, "--json")
	var report rulesValidateReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); decodeErr != nil {
		t.Fatalf("decode JSON: %v\n%s", decodeErr, stdout)
	}
	if err == nil || report.OK || report.Errors != 2 || report.Warnings != 1 {
		t.Fatalf("err = %v, report = %+v", err, report)
	}
	for file, text := range map[string]string{
		rules.RulesFile: "limits.max_episodes_per_title",
		rules.HooksFile: "on_any[0]",
	} {
		found := false
		for _, issue := range report.Issues {
			if issue.File == file && issue.Severity == rules.SeverityError && strings.Contains(issue.Message, text) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing error for %s in %s", text, stdout)
		}
	}
}

// TestRulesValidateCLIBadSamples: the command must catch
// an uncompilable regex, a duplicate pattern, and tmdb_id 0.
func TestRulesValidateCLIBadSamples(t *testing.T) {
	cases := []struct {
		name         string
		corrections  string
		wantFragment string
	}{
		{
			name: "bad regex",
			corrections: `corrections:
  - pattern: "[unclosed"
    tmdb_id: 1
`,
			wantFragment: "does not compile",
		},
		{
			name: "duplicate pattern",
			corrections: `corrections:
  - pattern: "^重复$"
    tmdb_id: 2
  - pattern: "^重复$"
    tmdb_id: 3
`,
			wantFragment: "duplicate pattern",
		},
		{
			name: "tmdb_id zero",
			corrections: `corrections:
  - pattern: "^零$"
    tmdb_id: 0
`,
			wantFragment: "tmdb_id must be > 0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeCLIConfigDir(t)
			if err := os.WriteFile(filepath.Join(dir, rules.CorrectionsFile), []byte(tc.corrections), 0o644); err != nil {
				t.Fatalf("write corrections: %v", err)
			}
			stdout, stderr, err := runRoot(t, "rules", "validate", "--config", dir)
			if err == nil {
				t.Fatalf("rules validate accepted a bad sample\n%s", stdout)
			}
			if stdout != "" || !strings.Contains(stderr, "error:") || !strings.Contains(stderr, tc.wantFragment) {
				t.Errorf("expected %q on stderr only: stdout=%q stderr=%q", tc.wantFragment, stdout, stderr)
			}
		})
	}
}

// TestRulesAddCLIWritesProvenance checks `rk rules add` end to end.
func TestRulesAddCLIWritesProvenance(t *testing.T) {
	dir := writeCLIConfigDir(t)
	stdout, stderr, err := runRoot(t, "rules", "add",
		"--pattern", "^信号$", "--tmdb", "65432", "--year", "2016",
		"--note", "韩剧 tvN", "--by", "ai", "--config", dir)
	if err != nil {
		t.Fatalf("rules add: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	doc, err := rules.LoadCorrectionsFile(filepath.Join(dir, rules.CorrectionsFile))
	if err != nil {
		t.Fatalf("LoadCorrectionsFile: %v", err)
	}
	if len(doc.Corrections) != 1 {
		t.Fatalf("corrections = %d, want 1", len(doc.Corrections))
	}
	added := doc.Corrections[0]
	if added.Pattern != "^信号$" || added.TMDBID != 65432 || added.Year != 2016 {
		t.Errorf("correction = %+v", added)
	}
	if added.AddedBy != rules.AddedByAI || added.AddedAt == "" {
		t.Errorf("provenance = %+v", added)
	}
	if !strings.Contains(stdout, "correction written") {
		t.Errorf("stdout = %s", stdout)
	}
}

// TestRulesListCLIShowsHitCounts surfaced to operators.
func TestRulesListCLIShowsHitCounts(t *testing.T) {
	dir := writeCLIConfigDir(t)
	if err := os.WriteFile(filepath.Join(dir, rules.CorrectionsFile), []byte(`corrections:
  - pattern: "^信号$"
    tmdb_id: 65432
    added_by: ai
    added_at: "2026-10-23"
`), 0o644); err != nil {
		t.Fatalf("write corrections: %v", err)
	}
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := registryStore.IncrementCorrectionHit(ctx, "^信号$"); err != nil {
			t.Fatalf("IncrementCorrectionHit: %v", err)
		}
	}
	registryStore.Close()

	stdout, stderr, err := runRoot(t, "rules", "list", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("rules list: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var items []rulesListItem
	if err := json.Unmarshal([]byte(stdout), &items); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, stdout)
	}
	if len(items) != 1 {
		t.Fatalf("items = %+v", items)
	}
	if items[0].Hits != 2 || items[0].Pattern != "^信号$" || items[0].TMDBID != 65432 {
		t.Errorf("item = %+v, want hits=2", items[0])
	}
}

// TestRulesValidateCLISelectionFiles checks that "rk rules validate" covers the
// three selection.<kind>.yaml documents even though they live in
// internal/config and are decoded by internal/select. Each case drops one
// broken selection file on top of an otherwise valid data directory.
//
// Before this, `rules validate` returned OK for a hand-edited
// selection.bt.yaml with a negative weight: the file was only ever read by
// `rk episode fetch --source bt`, so the mistake surfaced only when the BT
// fetch path loaded the file.
func TestRulesValidateCLISelectionFiles(t *testing.T) {
	cases := []struct {
		name     string
		file     string
		body     string
		wantFile string
		wantMsg  string
	}{
		{
			name:     "cms negative min_score",
			file:     "selection.cms.yaml",
			body:     "min_score: -1\n",
			wantFile: "selection.cms.yaml",
			wantMsg:  "min_score -1 must be >= 0",
		},
		{
			name:     "bt negative year_tolerance",
			file:     "selection.bt.yaml",
			body:     "filters:\n  year_tolerance: -1\n",
			wantFile: "selection.bt.yaml",
			wantMsg:  "filters.year_tolerance -1 must be >= 0",
		},
		{
			name:     "pan whitelist collides with blacklist",
			file:     "selection.pan.yaml",
			body:     "type_whitelist: [\"测试冲突类\"]\nfilters:\n  type_blacklist: [\"测试冲突类\"]\n",
			wantFile: "selection.pan.yaml",
			wantMsg:  "in both type_whitelist and filters.type_blacklist",
		},
		{
			name:     "bt unparsable YAML",
			file:     "selection.bt.yaml",
			body:     "min_score: [\n",
			wantFile: "selection.bt.yaml",
			wantMsg:  "parse YAML",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeCLIConfigDir(t)
			if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.body), 0o644); err != nil {
				t.Fatalf("write %s: %v", tc.file, err)
			}

			stdout, _, err := runRoot(t, "rules", "validate", "--json", "--config", dir)
			if err == nil {
				t.Fatalf("rules validate accepted a broken %s\nstdout=%s", tc.file, stdout)
			}
			var report rulesValidateReport
			if decodeErr := json.Unmarshal([]byte(stdout), &report); decodeErr != nil {
				t.Fatalf("decode JSON: %v\n%s", decodeErr, stdout)
			}
			if report.OK {
				t.Fatalf("report.OK = true for a broken %s: %+v", tc.file, report)
			}
			for _, issue := range report.Issues {
				if issue.File == tc.wantFile &&
					issue.Severity == rules.SeverityError &&
					strings.Contains(issue.Message, tc.wantMsg) {
					// The issue must not repeat the absolute path: the file
					// name is already in Issue.File.
					if strings.Contains(issue.Message, dir) {
						t.Errorf("issue message repeats the data dir: %q", issue.Message)
					}
					return
				}
			}
			t.Fatalf("no error issue on %s containing %q; issues=%+v",
				tc.wantFile, tc.wantMsg, report.Issues)
		})
	}
}

// TestRulesValidateCLISelectionFilesOptional pins the other half of the
// contract: the selection documents are optional, so a data directory without
// any of them is valid (the loaders fall back to the built-in defaults).
func TestRulesValidateCLISelectionFilesOptional(t *testing.T) {
	dir := writeCLIConfigDir(t)
	for _, kind := range []string{"cms", "bt", "pan"} {
		path := filepath.Join(dir, "selection."+kind+".yaml")
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("%s unexpectedly exists in the fixture; the test proves nothing", path)
		}
	}

	stdout, stderr, err := runRoot(t, "rules", "validate", "--config", dir)
	if err != nil {
		t.Fatalf("rules validate without selection files: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "rules validate: OK") {
		t.Fatalf("stdout = %q, want rules validate: OK", stdout)
	}
}

// TestRulesValidateCLISelectionFilesValid: a valid override is accepted and the
// report stays clean.
func TestRulesValidateCLISelectionFilesValid(t *testing.T) {
	dir := writeCLIConfigDir(t)
	body := "min_score: 75\nscoring:\n  site_bonus: {prowlarr: 5}\n"
	if err := os.WriteFile(filepath.Join(dir, "selection.bt.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write selection.bt.yaml: %v", err)
	}

	stdout, stderr, err := runRoot(t, "rules", "validate", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("rules validate: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var report rulesValidateReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); decodeErr != nil {
		t.Fatalf("decode JSON: %v\n%s", decodeErr, stdout)
	}
	if !report.OK || report.Errors != 0 {
		t.Fatalf("report = %+v", report)
	}
}

// failingWriter simulates an stdout that cannot be written to.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("injected stdout failure") }

// TestRulesApplyJSONEncodeFailureIsSaidOutLoud: when the --json report cannot
// be encoded, the command must say so out loud on stderr and still exit
// non-zero — an empty report must never be readable as "nothing was wrong".
func TestRulesApplyJSONEncodeFailureIsSaidOutLoud(t *testing.T) {
	dir := writeCLIConfigDir(t)
	candidate := writeCandidateFor(t, t.TempDir(), rules.CorrectionsFile,
		"corrections:\n  - pattern: \"\"\n")

	root := newRootCmd()
	var stderr bytes.Buffer
	root.SetOut(failingWriter{})
	root.SetErr(&stderr)
	root.SetArgs([]string{"rules", "apply", "--file", candidate, "--json", "--config", dir})
	err := root.Execute()
	if err == nil {
		t.Fatal("apply returned success although validation failed")
	}
	if !strings.Contains(stderr.String(), "encode JSON report") {
		t.Errorf("stderr does not name the encode failure: %s", stderr.String())
	}
}
