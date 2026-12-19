package rules

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func backupFixture(t *testing.T) (string, string) {
	t.Helper()
	dir := newRuleDir(t)
	root := filepath.Join(dir, backupDir)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	return dir, root
}

func seedVersion(t *testing.T, root, file, body string, at time.Time) string {
	t.Helper()
	path, err := saveVersion(root, file, []byte(body), false, at)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBackupRetentionAndLegacy(t *testing.T) {
	dir, root := backupFixture(t)
	now := time.Now().UTC()
	legacy := filepath.Join(dir, RulesFile+".bak-20010101T000000.000000000Z")
	manual := filepath.Join(root, filepath.Base(legacy))
	for _, path := range []string{legacy, manual} {
		if err := os.WriteFile(path, []byte("manual"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, RulesFile+".bak-20010101T000000.000000001Z")
	if err := os.Symlink(legacy, link); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		seedVersion(t, root, RulesFile, "same", now.Add(time.Duration(i)*time.Second))
	}
	check := func(want int) {
		t.Helper()
		list, err := ListBackups(dir, RulesFile)
		if err != nil || len(list) != want+1 || list[want].Path != legacy {
			t.Fatalf("want %d plus legacy, got %+v, %v", want, list, err)
		}
	}
	check(8)
	seedVersion(t, root, HooksFile, "hooks", now.Add(2*time.Hour-time.Second))
	check(8)
	seedVersion(t, root, RulesFile, "latest", now.Add(3*time.Hour))
	check(5)
	if _, err := PlanRestore(dir, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanRestore(dir, manual); !errors.Is(err, ErrBadBackup) {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(manual); err != nil || string(body) != "manual" {
		t.Fatalf("manual %s %v", body, err)
	}
	if got, err := os.Readlink(link); err != nil || got != legacy {
		t.Fatalf("symlink %s %v", got, err)
	}
}

func TestBackupQuotaPreservesLastAndRefusesPublish(t *testing.T) {
	dir, root := backupFixture(t)
	then := time.Now().UTC().Add(-5 * time.Hour)
	oldest := seedVersion(t, root, RulesFile, "12345", then)
	last := seedVersion(t, root, RulesFile, "abc", then.Add(time.Second))
	other := seedVersion(t, root, HooksFile, "def", then.Add(2*time.Second))
	unknown := filepath.Join(root, ".tmp-unknown")
	if err := os.WriteFile(unknown, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(unknown, backupLimit-11); err != nil {
		t.Fatal(err)
	}
	fresh := seedVersion(t, root, CorrectionsFile, "12345", time.Now().UTC())
	if _, err := os.Lstat(oldest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected eviction: %v", err)
	}
	target := filepath.Join(dir, RulesFile)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanRestore(dir, last)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := CommitPlan(plan, ""); result != nil || err == nil || !strings.Contains(err.Error(), "64 MiB") {
		t.Fatalf("quota: %+v %v", result, err)
	}
	after, err := os.ReadFile(target)
	if err != nil || string(after) != string(before) {
		t.Fatalf("changed %s %v", after, err)
	}
	if _, err := os.Stat(filepath.Join(dir, HistoryFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, path := range []string{last, other, fresh} {
		if _, err := PlanRestore(dir, path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBackupProofCollisionAndRecovery(t *testing.T) {
	dir, root := backupFixture(t)
	now := time.Now().UTC()
	path := seedVersion(t, root, RulesFile, missingDocumentMarker, now)
	plan, err := PlanRestore(dir, path)
	if err != nil || plan.RestoresMissing {
		t.Fatalf("real marker bytes: %+v %v", plan, err)
	}
	if _, err := saveVersion(root, RulesFile, []byte("different"), false, now); !errors.Is(err, os.ErrExist) {
		t.Fatalf("collision %v", err)
	}
	tmp := filepath.Join(root, ".tmp-"+filepath.Base(path))
	if err := os.Link(path, tmp); err != nil {
		t.Fatal(err)
	}
	orphan := seedVersion(t, root, HooksFile, "orphan", now)
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published temp: %v", err)
	}
	if _, err := PlanRestore(dir, path); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(root, ".tmp-"+filepath.Base(orphan))
	if err := os.Rename(orphan, pending); err != nil {
		t.Fatal(err)
	}
	untouched := filepath.Join(root, ".tmp-"+SourcesFile+".bak-"+now.Format(backupStamp))
	if err := os.WriteFile(untouched, []byte("unknown"), 0600); err != nil {
		t.Fatal(err)
	}
	seedVersion(t, root, SourcesFile, "next", now.Add(time.Second))
	for _, p := range []string{pending, proofPath(orphan, sha256Hex([]byte("orphan")), false)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan %q: %v", p, err)
		}
	}
	if body, err := os.ReadFile(untouched); err != nil || string(body) != "unknown" {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(missingDocumentMarker), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CommitPlan(plan, ""); !errors.Is(err, ErrBadBackup) {
		t.Fatalf("swapped source: %v", err)
	}
}

func TestBackupDirectorySymlink(t *testing.T) {
	dir := newRuleDir(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, backupDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := writeBackup(filepath.Join(dir, RulesFile), nil, false); !errors.Is(err, ErrBadBackup) {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("outside: %v %v", entries, err)
	}
}
