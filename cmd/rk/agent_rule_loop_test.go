package main

// "rk library state" and the rule iteration loop it feeds.
//
// The contract is a reproducible loop:
//
//	behaviour (user_state) → Agent adjusts a rule → preview → validate → apply
//	  → the platform acts on the new rule with no Agent running → rollback
//
// These tests build that loop on real files and a real registry, with a stub CMS
// server, so the "Agent offline" half is proven by running `rk auto` after the
// rule document is in place — no Agent process is involved at that point.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// seedBehaviour writes a real registry with titles and synced user_state rows
// through the production APIs (store.CreateTitle + lifecycle.PutUserState, not
// raw SQL), so the read path is tested against the schema rk actually writes.
func seedBehaviour(t *testing.T, dir string) {
	t.Helper()
	ctx := context.Background()

	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	for _, title := range []registry.Title{
		{TMDBID: 101, MediaType: "tv", State: registry.StateAvailable, NameZH: ptrString("收藏的韩剧"), Year: ptrInt(2020)},
		{TMDBID: 102, MediaType: "tv", State: registry.StateWatching, NameZH: ptrString("看到一半的综艺"), Year: ptrInt(2019)},
		{TMDBID: 103, MediaType: "tv", State: registry.StateMatched, NameZH: ptrString("没同步的作品"), Year: ptrInt(2021)},
	} {
		title := title
		if err := registryStore.CreateTitle(ctx, &title); err != nil {
			t.Fatalf("CreateTitle(%d): %v", title.TMDBID, err)
		}
	}
	if err := registryStore.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	aux, err := lifecycle.OpenRegistry(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	defer aux.Close()
	favorite, watched := true, false
	lastSeen := int64(1700000000)
	progress := 7
	if err := aux.PutUserState(ctx, &registry.UserState{
		TMDBID: 101, Favorited: &favorite, LastSeen: &lastSeen,
	}); err != nil {
		t.Fatalf("PutUserState(101): %v", err)
	}
	if err := aux.PutUserState(ctx, &registry.UserState{
		TMDBID: 102, Favorited: &watched, WatchedTo: &progress,
	}); err != nil {
		t.Fatalf("PutUserState(102): %v", err)
	}
	if err := aux.Close(); err != nil {
		t.Fatalf("close registry: %v", err)
	}

	// A discovered row the Agent has to deal with: the raw title keeps failing to
	// match, and no TMDB key is needed once a correction covers it.
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	discovered := registry.Title{
		TMDBID:    -777,
		MediaType: "tv",
		State:     registry.StateDiscovered,
		NameZH:    ptrString("收藏的韩剧 花絮"),
		Year:      ptrInt(2020),
	}
	if err := st.CreateTitle(ctx, &discovered); err != nil {
		t.Fatalf("CreateTitle(-777): %v", err)
	}
}

// seedDiscovered adds one Discovered row, the input `rk match run` scans.
func seedDiscovered(t *testing.T, dir string, tmdbID int64, name string, year int) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	title := registry.Title{
		TMDBID:    tmdbID,
		MediaType: "tv",
		State:     registry.StateDiscovered,
		NameZH:    ptrString(name),
		Year:      ptrInt(year),
	}
	if err := st.CreateTitle(context.Background(), &title); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
}

// ptrString / ptrInt are local pointer helpers for the fixtures above.
func ptrString(value string) *string { return &value }
func ptrInt(value int) *int          { return &value }

// TestLibraryStateReportsBehaviourReadOnly pins the contract an Agent depends
// on: favourites and progress come out ordered, NULL stays NULL, and the command
// does not write to the registry.
func TestLibraryStateReportsBehaviourReadOnly(t *testing.T) {
	dir := writeCLIConfigDir(t)
	seedBehaviour(t, dir)
	dbPath := filepath.Join(dir, "registry.db")
	before, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat registry: %v", err)
	}

	stdout, stderr, err := runRoot(t, "library", "state", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("library state: %v\nstderr=%s", err, stderr)
	}
	var report libraryStateReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode json: %v\n%s", err, stdout)
	}
	if report.Total != 2 || report.Favorited != 1 || report.Watching != 1 {
		t.Errorf("totals = total %d / favorited %d / watching %d, want 2/1/1",
			report.Total, report.Favorited, report.Watching)
	}
	if len(report.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(report.Rows))
	}
	// Favourites first, and the title metadata is joined in.
	first := report.Rows[0]
	if first.TMDBID != 101 {
		t.Errorf("first row tmdb_id = %d, want 101 (the favourite)", first.TMDBID)
	}
	if first.NameZH == nil || *first.NameZH != "收藏的韩剧" {
		t.Errorf("first row name_zh = %v, want the joined title", first.NameZH)
	}
	if first.State == nil || *first.State != string(registry.StateAvailable) {
		t.Errorf("first row state = %v, want Available", first.State)
	}
	// watched_to NULL on the favourite: not "watched 0".
	if first.WatchedTo != nil {
		t.Errorf("first row watched_to = %v, want null (never watched)", *first.WatchedTo)
	}
	if second := report.Rows[1]; second.WatchedTo == nil || *second.WatchedTo != 7 {
		t.Errorf("second row watched_to = %v, want 7", second.WatchedTo)
	}

	after, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat registry again: %v", err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("registry changed: size %d→%d, mtime %s→%s",
			before.Size(), after.Size(), before.ModTime(), after.ModTime())
	}

	// Filters narrow without changing the totals.
	stdout, _, err = runRoot(t, "library", "state", "--json", "--favorited", "--config", dir)
	if err != nil {
		t.Fatalf("library state --favorited: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if len(report.Rows) != 1 || report.Rows[0].TMDBID != 101 || report.Total != 2 {
		t.Errorf("favorited filter = %d rows (total %d), want 1 row and total 2",
			len(report.Rows), report.Total)
	}
}

// TestLibraryStateDoesNotCreateOrMigrate keeps the read-only promise: a missing
// registry is an error, and the file is not conjured.
func TestLibraryStateDoesNotCreateOrMigrate(t *testing.T) {
	dir := writeCLIConfigDir(t)
	dbPath := filepath.Join(dir, "registry.db")
	if _, _, err := runRoot(t, "library", "state", "--config", dir); err == nil {
		t.Fatal("library state succeeded without a registry")
	}
	if _, err := os.Stat(dbPath); err == nil {
		t.Error("library state created registry.db")
	}
}

// agentLoopFixture is the isolated, reproducible sample: a config directory, a
// behaviour registry, and the CMS fixture the offline round talks to.
func TestAgentRuleLoopAdjustPreviewApplyRollback(t *testing.T) {
	dir := writeCLIConfigDir(t)
	seedBehaviour(t, dir)

	candidate := filepath.Join(t.TempDir(), rules.CorrectionsFile)
	candidateBody := "corrections:\n" +
		"  # 依据 rk library state：用户收藏并看过这一系列；这条花絮每次匹配都失败\n" +
		"  - pattern: \"^收藏的韩剧 花絮$\"\n" +
		"    year: 2020\n" +
		"    tmdb_id: 202\n" +
		"    media_type: tv\n" +
		"    note: \"行为数据：收藏 101 / 已看 1 集\"\n" +
		"    added_by: ai\n" +
		"    added_at: \"2026-11-24\"\n"
	if err := os.WriteFile(candidate, []byte(candidateBody), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	target := filepath.Join(dir, rules.CorrectionsFile)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read corrections: %v", err)
	}

	// 1) preview: diff shown, nothing written.
	stdout, stderr, err := runRoot(t, "rules", "apply", "--file", candidate, "--json", "--config", dir)
	if err != nil {
		t.Fatalf("rules apply (preview): %v\nstderr=%s", err, stderr)
	}
	var preview rulesApplyReport
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("decode preview: %v\n%s", err, stdout)
	}
	if !preview.DryRun || preview.Applied || preview.Errors != 0 || preview.Diff == "" {
		t.Errorf("preview = %+v, want dry-run, no errors, a diff", preview)
	}
	if current, _ := os.ReadFile(target); string(current) != string(before) {
		t.Fatal("preview wrote to corrections.yaml")
	}

	// 1b) With no correction and no TMDB key, `rk match run` cannot resolve the
	// discovered row. That failure is the baseline the rule has to change.
	if _, _, err := runRoot(t, "match", "run", "--config", dir); err == nil {
		t.Fatal("match run resolved the row without a correction or TMDB key")
	}

	// 2) apply: written, backed up, recorded.
	stdout, stderr, err = runRoot(t, "rules", "apply", "--file", candidate, "--apply",
		"--by", "ai", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("rules apply --apply: %v\nstderr=%s", err, stderr)
	}
	var applied rulesApplyReport
	if err := json.Unmarshal([]byte(stdout), &applied); err != nil {
		t.Fatalf("decode apply: %v\n%s", err, stdout)
	}
	if !applied.Applied || applied.Backup == "" || applied.WrittenSHA == "" {
		t.Errorf("apply report = %+v", applied)
	}
	written, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read corrections: %v", err)
	}
	if string(written) != candidateBody {
		t.Errorf("corrections.yaml = %q, want the candidate bytes", written)
	}
	backupBody, err := os.ReadFile(applied.Backup)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if string(backupBody) != string(before) {
		t.Error("backup does not hold the previous corrections document")
	}

	// 3) the platform acts on the rule with no Agent running: `rk match run` reads
	// the documents and resolves the row from the correction, without any TMDB
	// call (no TMDB_API_KEY is set in this test).
	matchOut, stderr, err := runRoot(t, "match", "run", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("match run after apply: %v\nstderr=%s", err, stderr)
	}
	var matchReport struct {
		Count   int `json:"count"`
		Results []struct {
			RawTitle string `json:"raw_title"`
			TMDBID   int64  `json:"tmdb_id"`
			Source   string `json:"source"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(matchOut), &matchReport); err != nil {
		t.Fatalf("decode match run: %v\n%s", err, matchOut)
	}
	if matchReport.Count != 1 || len(matchReport.Results) != 1 {
		t.Fatalf("match run resolved %d row(s), want 1\n%s", matchReport.Count, matchOut)
	}
	got := matchReport.Results[0]
	if got.Source != "correction" || got.TMDBID != 202 {
		t.Errorf("match result = %+v, want source=correction tmdb_id=202", got)
	}

	// 4) rollback: byte-identical restore, and the rollback itself is undoable.
	stdout, stderr, err = runRoot(t, "rules", "rollback", "--to", applied.Backup, "--json", "--config", dir)
	if err != nil {
		t.Fatalf("rules rollback: %v\nstderr=%s", err, stderr)
	}
	var rolledBack rules.Result
	if err := json.Unmarshal([]byte(stdout), &rolledBack); err != nil {
		t.Fatalf("decode rollback: %v\n%s", err, stdout)
	}
	restored, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read corrections: %v", err)
	}
	if string(restored) != string(before) {
		t.Errorf("rollback did not restore the previous bytes:\n%s", restored)
	}
	// The correction is gone from the documents: the engine no longer has it.
	engine, err := rules.Load(dir)
	if err != nil {
		t.Fatalf("rules.Load after rollback: %v", err)
	}
	if _, ok := engine.LookupCorrection("收藏的韩剧 花絮", 2020); ok {
		t.Error("the correction still applies after rollback")
	}

	// A fresh row with the same raw title still resolves — but from the *alias*
	// the first match wrote into the registry, not from the rolled-back rule.
	// This is the documented boundary of "rollback": it restores documents, and
	// deliberately does not rewrite state the platform already recorded (the
	// state machine never rewinds; undoing matched rows is a different task).
	seedDiscovered(t, dir, -778, "收藏的韩剧 花絮", 2020)
	afterRollback, stderr, err := runRoot(t, "match", "run", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("match run after rollback: %v\nstderr=%s", err, stderr)
	}
	var aliasReport struct {
		Results []struct {
			TMDBID int64  `json:"tmdb_id"`
			Source string `json:"source"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(afterRollback), &aliasReport); err != nil {
		t.Fatalf("decode match run: %v\n%s", err, afterRollback)
	}
	if len(aliasReport.Results) != 1 {
		t.Fatalf("match run after rollback resolved %d row(s), want 1\n%s", len(aliasReport.Results), afterRollback)
	}
	if got := aliasReport.Results[0]; got.Source != "alias" {
		t.Errorf("post-rollback source = %q, want alias (the rule is gone; the registry alias remains)", got.Source)
	}

	// 5) --list shows both backups (the apply's and the rollback's).
	stdout, _, err = runRoot(t, "rules", "rollback", "--list", "--file", rules.CorrectionsFile, "--json", "--config", dir)
	if err != nil {
		t.Fatalf("rules rollback --list: %v", err)
	}
	var backups []rules.Backup
	if err := json.Unmarshal([]byte(stdout), &backups); err != nil {
		t.Fatalf("decode backups: %v\n%s", err, stdout)
	}
	if len(backups) != 2 {
		t.Errorf("backups = %d, want 2 (apply + rollback)", len(backups))
	}

	// 6) history is append-only and names both actions.
	history, err := os.ReadFile(filepath.Join(dir, rules.HistoryFile))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if got := strings.Count(string(history), "\n"); got != 2 {
		t.Errorf("history lines = %d, want 2\n%s", got, history)
	}
	for _, want := range []string{`"action":"apply"`, `"action":"rollback"`, `"by":"ai"`} {
		if !strings.Contains(string(history), want) {
			t.Errorf("history missing %s:\n%s", want, history)
		}
	}
}

// TestRulesApplyRefusesInvalidCandidate is the guard that keeps a bad rule out
// of the config directory: validation runs on a staged copy, and a candidate
// that fails it leaves every real file untouched.
func TestRulesApplyRefusesInvalidCandidate(t *testing.T) {
	dir := writeCLIConfigDir(t)
	target := filepath.Join(dir, rules.CorrectionsFile)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read corrections: %v", err)
	}

	// An unparseable regex: rk rules validate reports it as an error.
	candidate := filepath.Join(t.TempDir(), rules.CorrectionsFile)
	if err := os.WriteFile(candidate, []byte("corrections:\n  - pattern: \"([a-z\"\n    tmdb_id: 5\n"), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	stdout, stderr, err := runRoot(t, "rules", "apply", "--file", candidate, "--apply", "--config", dir)
	if err == nil {
		t.Fatalf("apply accepted an invalid candidate\nstdout=%s", stdout)
	}
	report := stdout + stderr
	if !strings.Contains(err.Error(), "failed validation") || !strings.Contains(stderr, "error:") || strings.Contains(report, "failed validation") {
		t.Errorf("output does not explain the validation failure: %v / %s", err, report)
	}
	if !strings.Contains(err.Error(), "No changes made") {
		t.Errorf("output does not say that nothing was written: %s", report)
	}
	if strings.Contains(report, "rules apply: updated") {
		t.Errorf("rejected candidate still reported a write:\n%s", report)
	}
	if current, _ := os.ReadFile(target); string(current) != string(before) {
		t.Error("a rejected candidate was written anyway")
	}
	if _, err := os.Stat(filepath.Join(dir, rules.HistoryFile)); err == nil {
		t.Error("a rejected candidate appended to the history")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".bak-") {
			t.Errorf("a rejected candidate left a backup: %s", entry.Name())
		}
	}
}

// TestRulesApplyRejectsNonDocumentCandidate keeps "apply" from becoming a way to
// write any file into the config directory.
func TestRulesApplyRejectsNonDocumentCandidate(t *testing.T) {
	dir := writeCLIConfigDir(t)
	candidate := filepath.Join(t.TempDir(), "notes.yaml")
	if err := os.WriteFile(candidate, []byte("hello: 1\n"), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	if _, _, err := runRoot(t, "rules", "apply", "--file", candidate, "--apply", "--config", dir); err == nil {
		t.Fatal("apply accepted a file that is not one of the seven documents")
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.yaml")); err == nil {
		t.Error("apply wrote an unknown document into the config directory")
	}
}
