package main

// CLI-level regressions: the two failure modes that used to make
// the command *report* an error while leaving the config in a worse state.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// writeCandidateFor writes a candidate named after one of the seven documents.
func writeCandidateFor(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write candidate %s: %v", name, err)
	}
	return path
}

// TestRulesRollbackRefusesCorruptBackupWithoutPublishing is the gap-2 regression
// at the CLI level: rollback validates the backup *before* publishing, so a
// corrupt (or swapped) backup leaves the live document untouched.
func TestRulesRollbackRefusesCorruptBackupWithoutPublishing(t *testing.T) {
	dir := writeCLIConfigDir(t)
	target := filepath.Join(dir, rules.CorrectionsFile)
	candidate := writeCandidateFor(t, t.TempDir(), rules.CorrectionsFile,
		"corrections:\n  - pattern: \"^good$\"\n    tmdb_id: 3\n")

	if _, stderr, err := runRoot(t, "rules", "apply", "--file", candidate, "--apply", "--config", dir); err != nil {
		t.Fatalf("apply: %v\nstderr=%s", err, stderr)
	}
	live, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read live: %v", err)
	}

	backups, err := rules.ListBackups(dir, rules.CorrectionsFile)
	if err != nil || len(backups) == 0 {
		t.Fatalf("ListBackups: %v (%d)", err, len(backups))
	}
	// Swap the backup for something that does not validate.
	corrupt := []byte("corrections:\n  - pattern: \"([bad\"\n    tmdb_id: 5\n")
	if err := os.WriteFile(backups[0].Path, corrupt, 0o600); err != nil {
		t.Fatalf("corrupt backup: %v", err)
	}

	stdout, stderr, err := runRoot(t, "rules", "rollback", "--to", backups[0].Path, "--config", dir)
	if err == nil {
		t.Fatalf("rollback accepted a corrupt backup\nstdout=%s", stdout)
	}
	report := stdout + stderr + err.Error()
	if !strings.Contains(report, "cannot verify origin or contents") {
		t.Errorf("output does not name the validation failure:\n%s", report)
	}
	if !strings.Contains(report, "No changes made") {
		t.Errorf("output does not say nothing was written:\n%s", report)
	}
	after, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read live after refused rollback: %v", readErr)
	}
	if string(after) != string(live) {
		t.Errorf("a refused rollback still changed the live document:\n%s", after)
	}
	if strings.Contains(string(after), "([bad") {
		t.Error("the corrupt backup reached the live document")
	}
}

// TestRulesRollbackRestoresMissingDocument: rolling back to the marker of a
// document created by `apply` removes it again (the file must not linger as an
// empty document).
func TestRulesRollbackRestoresMissingDocument(t *testing.T) {
	dir := writeCLIConfigDir(t)
	docName := "selection.pan.yaml"
	target := filepath.Join(dir, docName)
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove fixture: %v", err)
	}
	candidate := writeCandidateFor(t, t.TempDir(), docName, "selection.pan: {}\n")
	stdout, stderr, err := runRoot(t, "rules", "apply", "--file", candidate, "--apply", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("apply: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var applied rulesApplyReport
	if err := json.Unmarshal([]byte(stdout), &applied); err != nil {
		t.Fatalf("decode: %v\n%s", err, stdout)
	}
	if _, statErr := os.Stat(target); statErr != nil {
		t.Fatalf("document was not created: %v", statErr)
	}

	if _, stderr, err := runRoot(t, "rules", "rollback", "--to", applied.Backup, "--config", dir); err != nil {
		t.Fatalf("rollback: %v\nstderr=%s", err, stderr)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Errorf("document still exists after restoring 'missing': %v", statErr)
	}
}

// TestRulesApplyReportsPublishedWhenAuditFails pins the message split: when the
// document is published but the audit append fails, the CLI and --json must say
// "in effect, audit failed" with the backup path — never "not applied".
func TestRulesApplyReportsPublishedWhenAuditFails(t *testing.T) {
	dir := writeCLIConfigDir(t)
	// A directory where rules-history.jsonl should be makes the append fail.
	if err := os.Mkdir(filepath.Join(dir, rules.HistoryFile), 0o700); err != nil {
		t.Fatalf("mkdir history: %v", err)
	}
	candidate := writeCandidateFor(t, t.TempDir(), rules.CorrectionsFile,
		"corrections:\n  - pattern: \"^audited$\"\n    tmdb_id: 4\n")

	stdout, stderr, err := runRoot(t, "rules", "apply", "--file", candidate, "--apply", "--json", "--config", dir)
	if err == nil {
		t.Fatalf("apply succeeded although the audit append must fail\nstdout=%s", stdout)
	}
	var report rulesApplyReport
	if jsonErr := json.Unmarshal([]byte(stdout), &report); jsonErr != nil {
		t.Fatalf("decode report: %v\n%s", jsonErr, stdout)
	}
	if !report.Applied {
		t.Error("json says applied=false although the document was published")
	}
	if report.AuditErr == "" {
		t.Error("json has no audit_error")
	}
	if report.Backup == "" {
		t.Error("json has no backup path")
	}
	if report.OK {
		t.Error("json says ok=true although the audit failed")
	}
	// The rule is in effect on disk: the message must not contradict that.
	written, readErr := os.ReadFile(filepath.Join(dir, rules.CorrectionsFile))
	if readErr != nil {
		t.Fatalf("read corrections: %v", readErr)
	}
	if !strings.Contains(string(written), "audited") {
		t.Errorf("document was not published:\n%s", written)
	}
	if strings.Contains(stderr, "No changes made") || strings.Contains(stderr, "not applied") {
		t.Errorf("error text claims nothing was applied:\n%s", stderr)
	}
	if !strings.Contains(stderr, "rules updated") && !strings.Contains(err.Error(), "rules updated") {
		t.Errorf("error text does not say the rule is in effect: %v / %s", err, stderr)
	}
}

// TestRulesApplyStaleBaseIsRefusedOnDisk: the CLI re-reads and re-checks inside
// the critical section, so a document that moved between the plan and the write
// is refused with a message that tells the operator to re-preview.
func TestRulesApplyStaleBaseIsRefusedOnDisk(t *testing.T) {
	dir := writeCLIConfigDir(t)
	target := filepath.Join(dir, rules.CorrectionsFile)
	candidate := writeCandidateFor(t, t.TempDir(), rules.CorrectionsFile,
		"corrections:\n  - pattern: \"^mine$\"\n    tmdb_id: 1\n")

	// Compute the plan (as the CLI does) directly, then let a second writer change
	// the document before committing — this is the deterministic version of the
	// window between "preview" and "--apply".
	plan, err := rules.PlanDocument(dir, candidate)
	if err != nil {
		t.Fatalf("PlanDocument: %v", err)
	}
	other := "corrections:\n  - pattern: \"^theirs$\"\n    tmdb_id: 2\n"
	if err := os.WriteFile(target, []byte(other), 0o644); err != nil {
		t.Fatalf("second write: %v", err)
	}
	if _, err := rules.CommitPlan(plan, "ai"); err == nil {
		t.Fatal("CommitPlan accepted a stale plan")
	} else if !strings.Contains(err.Error(), "since preview") {
		t.Errorf("stale-plan error is not actionable: %v", err)
	}
	current, _ := os.ReadFile(target)
	if string(current) != other {
		t.Errorf("stale plan overwrote the newer document:\n%s", current)
	}
}

func TestRulesApplyReportsBackupQuotaFailure(t *testing.T) {
	dir := writeCLIConfigDir(t)
	candidate := writeCandidateFor(t, t.TempDir(), rules.CorrectionsFile, "corrections: []\n# first\n")
	apply := func() (string, error) {
		out, _, err := runRoot(t, "rules", "apply", "--file", candidate, "--apply", "--json", "--config", dir)
		return out, err
	}
	out, err := apply()
	if err != nil {
		t.Fatal(err)
	}
	var first rulesApplyReport
	if err := json.Unmarshal([]byte(out), &first); err != nil || !first.Applied || first.Backup == "" {
		t.Fatalf("first apply: %s %v", out, err)
	}
	filler := filepath.Join(filepath.Dir(first.Backup), ".tmp-unknown")
	if err := os.WriteFile(filler, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filler, 64<<20); err != nil {
		t.Fatal(err)
	}
	writeCandidateFor(t, filepath.Dir(candidate), rules.CorrectionsFile, "corrections: []\n# second\n")
	out, err = apply()
	if err == nil || !strings.Contains(err.Error(), "64 MiB") {
		t.Fatalf("expected quota refusal: %s %v", out, err)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(out), &report); err != nil || report["ok"] != false || report["applied"] != false {
		t.Fatalf("expected ok=false and applied=false: %s %v", out, err)
	}
	for path, want := range map[string]string{
		first.Backup: "corrections: []\n",
		filepath.Join(dir, rules.CorrectionsFile): "corrections: []\n# first\n",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s after failure: %q %v", path, got, err)
		}
	}
}
