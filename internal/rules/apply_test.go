package rules

// Preview / apply / rollback mechanics. These tests pin the properties the CLI
// relies on: a plan never writes and an unchanged candidate plans to no change;
// apply writes exactly the candidate bytes, leaves a backup, appends one history
// line; rollback restores the previous bytes byte-for-byte and backs up what it
// replaced (so rollback is itself reversible); a candidate that is not one of
// the seven documents, or a backup outside the config directory, is refused —
// "apply" must not become "copy any file into the config dir".

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newRuleDir writes a minimal valid document set.
func newRuleDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		RulesFile:       "match:\n  auto_accept_score: 0.85\nrouting: []\n",
		CorrectionsFile: "corrections: []\n",
		SourcesFile:     "cms: []\n",
		HooksFile:       "hooks: {}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func TestUnifiedDiffShowsChangedLinesWithContext(t *testing.T) {
	before := []byte("a\nb\nc\nd\n")
	after := []byte("a\nb\nC\nd\n")
	diff := UnifiedDiff("rules.yaml", before, after)
	if diff == "" {
		t.Fatal("diff of a changed document is empty")
	}
	for _, want := range []string{"--- rules.yaml (current)", "+++ rules.yaml (candidate)", "-c", "+C", "@@"} {
		if !strings.Contains(diff, want) {
			t.Errorf("diff missing %q:\n%s", want, diff)
		}
	}
	if got := UnifiedDiff("rules.yaml", before, before); got != "" {
		t.Errorf("identical documents produced a diff:\n%s", got)
	}
}

func TestUnifiedDiffShowsFinalNewlineChange(t *testing.T) {
	for _, tc := range []struct{ before, after, hunk string }{
		{"routing: []", "routing: []\n", "-routing: []\n\\ No newline at end of file\n+routing: []\n"},
		{"routing: []\n", "routing: []", "-routing: []\n+routing: []\n\\ No newline at end of file\n"},
	} {
		diff := UnifiedDiff(RulesFile, []byte(tc.before), []byte(tc.after))
		if !strings.Contains(diff, tc.hunk) {
			t.Errorf("missing final newline change in %q", diff)
		}
	}
}

func TestPlanDocumentDoesNotWrite(t *testing.T) {
	dir := newRuleDir(t)
	candidate := filepath.Join(t.TempDir(), CorrectionsFile)
	body := "corrections:\n  - pattern: \"^x$\"\n    tmdb_id: 42\n"
	if err := os.WriteFile(candidate, []byte(body), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	before, err := os.ReadFile(filepath.Join(dir, CorrectionsFile))
	if err != nil {
		t.Fatalf("read current: %v", err)
	}

	plan, err := PlanDocument(dir, candidate)
	if err != nil {
		t.Fatalf("PlanDocument: %v", err)
	}
	if !plan.Changed || plan.Diff == "" {
		t.Fatalf("plan = %+v, want a changed plan with a diff", plan)
	}
	after, err := os.ReadFile(filepath.Join(dir, CorrectionsFile))
	if err != nil {
		t.Fatalf("read current again: %v", err)
	}
	if string(before) != string(after) {
		t.Error("PlanDocument modified the document")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 4 {
		t.Errorf("PlanDocument created files: %d entries, want 4", len(entries))
	}
}

func TestPlanDocumentRejectsUnknownAndEmptyCandidates(t *testing.T) {
	dir := newRuleDir(t)
	scratch := t.TempDir()

	notADocument := filepath.Join(scratch, "notes.yaml")
	if err := os.WriteFile(notADocument, []byte("hello: 1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := PlanDocument(dir, notADocument); err == nil {
		t.Error("PlanDocument accepted a file that is not one of the seven documents")
	}

	empty := filepath.Join(scratch, CorrectionsFile)
	if err := os.WriteFile(empty, []byte("   \n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := PlanDocument(dir, empty); err == nil {
		t.Error("PlanDocument accepted an empty candidate")
	}
}

func TestCommitPlanWritesCandidateBacksUpAndRecordsHistory(t *testing.T) {
	dir := newRuleDir(t)
	currentPath := filepath.Join(dir, CorrectionsFile)
	previous, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatalf("read current: %v", err)
	}

	candidateBody := "corrections:\n  - pattern: \"^信号$\"\n    tmdb_id: 65432\n    added_by: ai\n"
	candidate := filepath.Join(t.TempDir(), CorrectionsFile)
	if err := os.WriteFile(candidate, []byte(candidateBody), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	plan, err := PlanDocument(dir, candidate)
	if err != nil {
		t.Fatalf("PlanDocument: %v", err)
	}

	result, err := CommitPlan(plan, AddedByAI)
	if err != nil {
		t.Fatalf("CommitPlan: %v", err)
	}
	written, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatalf("read written: %v", err)
	}
	if string(written) != candidateBody {
		t.Errorf("written document = %q, want the candidate bytes", written)
	}
	if result.Backup == "" {
		t.Fatal("CommitPlan returned no backup path")
	}
	backupBody, err := os.ReadFile(result.Backup)
	if err != nil {
		t.Fatalf("read backup %q: %v", result.Backup, err)
	}
	if string(backupBody) != string(previous) {
		t.Errorf("backup = %q, want the previous document %q", backupBody, previous)
	}
	if !strings.HasPrefix(filepath.Base(result.Backup), CorrectionsFile+".bak-") {
		t.Errorf("backup name %q does not follow <document>.bak-<time>", filepath.Base(result.Backup))
	}

	history, err := os.ReadFile(filepath.Join(dir, HistoryFile))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(history)), "\n")
	if len(lines) != 1 {
		t.Fatalf("history lines = %d, want 1:\n%s", len(lines), history)
	}
	var entry historyEntry
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("history line is not JSON: %v\n%s", err, lines[0])
	}
	if entry.Action != "apply" || entry.File != CorrectionsFile || entry.By != AddedByAI {
		t.Errorf("history entry = %+v", entry)
	}
	if entry.PreviousSHA == "" || entry.WrittenSHA == "" || entry.PreviousSHA == entry.WrittenSHA {
		t.Errorf("history shas = %q → %q", entry.PreviousSHA, entry.WrittenSHA)
	}
	if entry.WrittenSHA != sha256Hex([]byte(candidateBody)) {
		t.Error("history written_sha256 does not match the candidate bytes")
	}
}

func TestRollbackRestoresPreviousBytesAndIsItselfReversible(t *testing.T) {
	dir := newRuleDir(t)
	currentPath := filepath.Join(dir, CorrectionsFile)
	original, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatalf("read current: %v", err)
	}

	candidate := filepath.Join(t.TempDir(), CorrectionsFile)
	if err := os.WriteFile(candidate, []byte("corrections:\n  - pattern: \"^y$\"\n    tmdb_id: 7\n"), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	plan, err := PlanDocument(dir, candidate)
	if err != nil {
		t.Fatalf("PlanDocument: %v", err)
	}
	applied, err := CommitPlan(plan, AddedByAI)
	if err != nil {
		t.Fatalf("CommitPlan: %v", err)
	}

	restorePlan, err := PlanRestore(dir, applied.Backup)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	rolledBack, err := CommitPlan(restorePlan, "")
	if err != nil {
		t.Fatalf("CommitPlan(restore): %v", err)
	}
	restored, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatalf("read restored: %v", err)
	}
	if string(restored) != string(original) {
		t.Errorf("restored document = %q, want %q", restored, original)
	}
	if rolledBack.Action != "rollback" {
		t.Errorf("result action = %q, want rollback", rolledBack.Action)
	}

	// The rollback backed up what it replaced: using that backup undoes the rollback.
	secondPlan, err := PlanRestore(dir, rolledBack.Backup)
	if err != nil {
		t.Fatalf("PlanRestore(second): %v", err)
	}
	if _, err := CommitPlan(secondPlan, ""); err != nil {
		t.Fatalf("CommitPlan(second): %v", err)
	}
	again, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatalf("read again: %v", err)
	}
	if string(again) == string(original) {
		t.Error("rolling back the rollback returned the original file; the applied candidate should be back")
	}

	history, err := os.ReadFile(filepath.Join(dir, HistoryFile))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if got := strings.Count(string(history), "\n"); got != 3 {
		t.Errorf("history lines = %d, want 3 (apply + rollback + rollback)\n%s", got, history)
	}
}

func TestRollbackRefusesBackupsOutsideTheConfigDir(t *testing.T) {
	dir := newRuleDir(t)
	outside := filepath.Join(t.TempDir(), CorrectionsFile+".bak-20260101T000000.000000000Z")
	if err := os.WriteFile(outside, []byte("corrections: []\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := PlanRestore(dir, outside); err == nil {
		t.Error("PlanRestore accepted a backup outside the config directory")
	}

	// A backup inside the dir but named for a non-document is refused too.
	odd := filepath.Join(dir, "notes.yaml.bak-20260101T000000.000000000Z")
	if err := os.WriteFile(odd, []byte("hello: 1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := PlanRestore(dir, odd); err == nil {
		t.Error("PlanRestore accepted a backup whose document is not one of the seven")
	}
}

func TestListBackupsNewestFirst(t *testing.T) {
	dir := newRuleDir(t)
	candidate := filepath.Join(t.TempDir(), CorrectionsFile)
	for i, body := range []string{
		"corrections:\n  - pattern: \"^a$\"\n    tmdb_id: 1\n",
		"corrections:\n  - pattern: \"^b$\"\n    tmdb_id: 2\n",
	} {
		if err := os.WriteFile(candidate, []byte(body), 0o644); err != nil {
			t.Fatalf("write candidate %d: %v", i, err)
		}
		plan, err := PlanDocument(dir, candidate)
		if err != nil {
			t.Fatalf("PlanDocument %d: %v", i, err)
		}
		if _, err := CommitPlan(plan, AddedByAI); err != nil {
			t.Fatalf("CommitPlan %d: %v", i, err)
		}
	}

	backups, err := ListBackups(dir, CorrectionsFile)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(backups) != 2 {
		t.Fatalf("backups = %d, want 2", len(backups))
	}
	if backups[0].Path < backups[1].Path {
		t.Errorf("backups not newest-first: %s then %s", backups[0].Path, backups[1].Path)
	}
	for _, backup := range backups {
		if backup.SHA256 == "" || backup.Size == 0 {
			t.Errorf("backup %q missing sha/size: %+v", backup.Path, backup)
		}
	}
	if _, err := ListBackups(dir, "notes.yaml"); err == nil {
		t.Error("ListBackups accepted a non-document name")
	}
}

func TestCommitPlanOnMissingDocumentRecordsCreation(t *testing.T) {
	dir := t.TempDir()
	// Only rules.yaml exists; applying a corrections candidate creates the file.
	if err := os.WriteFile(filepath.Join(dir, RulesFile), []byte("routing: []\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	candidate := filepath.Join(t.TempDir(), CorrectionsFile)
	body := "corrections:\n  - pattern: \"^new$\"\n    tmdb_id: 9\n"
	if err := os.WriteFile(candidate, []byte(body), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	plan, err := PlanDocument(dir, candidate)
	if err != nil {
		t.Fatalf("PlanDocument: %v", err)
	}
	if plan.Exists || !plan.Changed {
		t.Fatalf("plan = %+v, want exists=false changed=true", plan)
	}
	result, err := CommitPlan(plan, AddedByAI)
	if err != nil {
		t.Fatalf("CommitPlan: %v", err)
	}
	if result.ReplacedExist {
		t.Error("result says the document was replaced, but it did not exist")
	}
	written, err := os.ReadFile(filepath.Join(dir, CorrectionsFile))
	if err != nil {
		t.Fatalf("read created: %v", err)
	}
	if string(written) != body {
		t.Errorf("created document = %q, want the candidate", written)
	}
}
