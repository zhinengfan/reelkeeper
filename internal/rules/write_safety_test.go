package rules

// Write-safety regressions. Three gaps pinned: (1) a plan computed against
// snapshot S must not overwrite a document that changed to S' meanwhile, nor a
// neighbour that participated in validation; (2) rollback must not publish an
// unvalidated backup, and restoring "the document did not exist" must actually
// delete it; (3) an existing 0600 document stays 0600, new documents/backups/
// history are owner-only, backups are created exclusively, and a failed audit
// append after publish is reported as "in effect". The concurrency tests use
// the real file lock from several goroutines — the same code path a second
// process takes: the lock lives on the filesystem, not in process memory.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeCandidate writes a corrections candidate and returns its path.
func writeCandidate(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), CorrectionsFile)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	return path
}

// planFor builds a corrections plan for body against dir.
func planFor(t *testing.T, dir, body string) *Plan {
	t.Helper()
	return planForNamed(t, dir, CorrectionsFile, body)
}

// planForNamed builds a plan for one of the seven documents.
func planForNamed(t *testing.T, dir, name, body string) *Plan {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	plan, err := PlanDocument(dir, path)
	if err != nil {
		t.Fatalf("PlanDocument(%s): %v", name, err)
	}
	return plan
}

func TestCommitPlanRefusesStaleSnapshot(t *testing.T) {
	dir := newRuleDir(t)
	plan := planFor(t, dir, "corrections:\n  - pattern: \"^mine$\"\n    tmdb_id: 1\n")

	// Someone else (a hand edit, or another tool) changes the document after the
	// plan was computed against its hash.
	otherBody := "corrections:\n  - pattern: \"^theirs$\"\n    tmdb_id: 2\n"
	if err := os.WriteFile(filepath.Join(dir, CorrectionsFile), []byte(otherBody), 0o644); err != nil {
		t.Fatalf("second write: %v", err)
	}

	if _, err := CommitPlan(plan, AddedByAI); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("CommitPlan error = %v, want ErrStalePlan", err)
	}
	current, err := os.ReadFile(filepath.Join(dir, CorrectionsFile))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(current) != otherBody {
		t.Errorf("stale commit overwrote the newer content:\n%s", current)
	}
	if _, err := os.Stat(filepath.Join(dir, HistoryFile)); err == nil {
		t.Error("a refused stale commit appended to the history")
	}
	if backups, _ := ListBackups(dir, CorrectionsFile); len(backups) != 0 {
		t.Errorf("a refused stale commit left %d backup(s)", len(backups))
	}
}

func TestCommitPlanRefusesChangedNeighbour(t *testing.T) {
	dir := newRuleDir(t)
	plan := planFor(t, dir, "corrections:\n  - pattern: \"^mine$\"\n    tmdb_id: 1\n")

	// sources.yaml took part in validation (the whole seven-document set is
	// validated), so changing it invalidates the preview.
	if err := os.WriteFile(filepath.Join(dir, SourcesFile), []byte("cms:\n  - key: x\n"), 0o644); err != nil {
		t.Fatalf("write neighbour: %v", err)
	}
	if _, err := CommitPlan(plan, AddedByAI); !errors.Is(err, ErrAdjacentChanged) {
		t.Fatalf("CommitPlan error = %v, want ErrAdjacentChanged", err)
	}
	if _, err := os.Stat(filepath.Join(dir, HistoryFile)); err == nil {
		t.Error("a refused commit appended to the history")
	}
}

func TestCommitPlanRefusesExistenceChange(t *testing.T) {
	dir := t.TempDir()
	// No corrections.yaml yet: the plan is "create it".
	plan := planFor(t, dir, "corrections:\n  - pattern: \"^mine$\"\n    tmdb_id: 1\n")
	if plan.Exists {
		t.Fatalf("plan.Exists = true, want false")
	}
	// Someone else creates it first.
	if err := os.WriteFile(filepath.Join(dir, CorrectionsFile), []byte("corrections: []\n"), 0o644); err != nil {
		t.Fatalf("second write: %v", err)
	}
	if _, err := CommitPlan(plan, AddedByAI); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("CommitPlan error = %v, want ErrStalePlan", err)
	}
	current, _ := os.ReadFile(filepath.Join(dir, CorrectionsFile))
	if string(current) != "corrections: []\n" {
		t.Errorf("stale create overwrote the existing document:\n%s", current)
	}
}

// TestConcurrentAppendsDoNotLoseRules is the cross-writer regression for
// `rk rules add` / `rk match confirm`: every append re-reads the document inside
// the lock, so eight concurrent appends must all survive. Without the critical
// section the last writer's read-modify-write discards the others.
func TestConcurrentAppendsDoNotLoseRules(t *testing.T) {
	dir := newRuleDir(t)
	const writers = 8

	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = AppendCorrectionFile(filepath.Join(dir, CorrectionsFile), Correction{
				Pattern:   fmt.Sprintf("^rule-%d$", i),
				TMDBID:    int64(100 + i),
				MediaType: MediaTypeTV,
				AddedBy:   AddedByAI,
				AddedAt:   "2026-11-24",
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	doc, err := LoadCorrectionsFile(filepath.Join(dir, CorrectionsFile))
	if err != nil {
		t.Fatalf("load corrections: %v", err)
	}
	if len(doc.Corrections) != writers {
		t.Fatalf("corrections = %d, want %d (a concurrent append was lost)", len(doc.Corrections), writers)
	}
	seen := map[string]bool{}
	for _, c := range doc.Corrections {
		seen[c.Pattern] = true
	}
	for i := 0; i < writers; i++ {
		if pattern := fmt.Sprintf("^rule-%d$", i); !seen[pattern] {
			t.Errorf("rule %s is missing", pattern)
		}
	}
	// The lock file is a permanent rendezvous point (never unlinked); what must
	// be gone is the kernel lock. Prove it by acquiring it again.
	again, err := LockDir(dir)
	if err != nil {
		t.Fatalf("lock still held after all appends finished: %v", err)
	}
	if err := again.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
}

// TestConcurrentAppliesToSameDocumentAreSerialised proves the publish itself is
// serialised: whatever the interleaving, the document must equal exactly one
// candidate (never a mixture) and every successful write must be in the history.
func TestConcurrentAppliesToSameDocumentAreSerialised(t *testing.T) {
	dir := newRuleDir(t)
	const writers = 6

	// Pre-build every plan before the race: each one shares the same base, so all
	// but the first will be refused as stale — which is the point.
	bodies := make([]string, writers)
	plans := make([]*Plan, writers)
	for i := 0; i < writers; i++ {
		bodies[i] = fmt.Sprintf("corrections:\n  - pattern: \"^w%d$\"\n    tmdb_id: %d\n", i, i+1)
		plans[i] = planFor(t, dir, bodies[i])
	}

	var wg sync.WaitGroup
	results := make([]*Result, writers)
	errs := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = CommitPlan(plans[i], AddedByAI)
		}(i)
	}
	wg.Wait()

	written := 0
	for i := 0; i < writers; i++ {
		switch {
		case errs[i] == nil:
			written++
		case errors.Is(errs[i], ErrStalePlan), errors.Is(errs[i], ErrAdjacentChanged):
			// Expected for everyone who lost the race.
		default:
			t.Fatalf("writer %d: unexpected error %v", i, errs[i])
		}
	}
	if backups, err := ListBackups(dir, CorrectionsFile); err != nil || len(backups) != 1 {
		t.Fatalf("concurrent backups: %+v %v", backups, err)
	}
	if written != 1 {
		t.Fatalf("successful writes = %d, want 1 (the others must be refused as stale)", written)
	}

	current, err := os.ReadFile(filepath.Join(dir, CorrectionsFile))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	matches := 0
	for _, body := range bodies {
		if string(current) == body {
			matches++
		}
	}
	if matches != 1 {
		t.Errorf("document is not exactly one candidate (matches %d):\n%s", matches, current)
	}
	history, err := os.ReadFile(filepath.Join(dir, HistoryFile))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if got := strings.Count(string(history), "\n"); got != 1 {
		t.Errorf("history lines = %d, want 1 (only the successful write)\n%s", got, history)
	}
	_ = results
}

// TestRestoreMissingDocumentDeletesIt covers the "document did not exist" marker:
// restoring it must remove the document (not write an empty file), and rolling
// that back must bring the created document back.
func TestRestoreMissingDocumentDeletesIt(t *testing.T) {
	dir := newRuleDir(t)
	target := filepath.Join(dir, "selection.pan.yaml")
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove fixture: %v", err)
	}

	plan := planForNamed(t, dir, "selection.pan.yaml", "selection.pan: {}\n")
	if plan.File != "selection.pan.yaml" {
		t.Fatalf("plan file = %q", plan.File)
	}
	created, err := CommitPlan(plan, AddedByAI)
	if err != nil {
		t.Fatalf("CommitPlan(create): %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("document was not created: %v", err)
	}
	markerBody, err := os.ReadFile(created.Backup)
	if err != nil {
		t.Fatalf("read marker backup: %v", err)
	}
	if string(markerBody) != missingDocumentMarker {
		t.Errorf("marker backup = %q, want %q", markerBody, missingDocumentMarker)
	}

	restore, err := PlanRestore(dir, created.Backup)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if !restore.RestoresMissing || !restore.Changed {
		t.Fatalf("restore plan = %+v, want RestoresMissing and Changed", restore)
	}
	removed, err := CommitPlan(restore, "")
	if err != nil {
		t.Fatalf("CommitPlan(restore missing): %v", err)
	}
	if !removed.Removed {
		t.Error("result.Removed = false, want true")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("document still exists after restoring 'missing': %v", err)
	}

	// The removal is itself reversible: the pre-removal content is a backup.
	back, err := PlanRestore(dir, removed.Backup)
	if err != nil {
		t.Fatalf("PlanRestore(undo removal): %v", err)
	}
	if back.RestoresMissing {
		t.Fatal("the backup taken before the removal is a missing marker; it should hold the created document")
	}
	if _, err := CommitPlan(back, ""); err != nil {
		t.Fatalf("CommitPlan(undo removal): %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("document was not restored by the second rollback: %v", err)
	}
}

// TestEmptyFileBackupIsNotEmptyMarker keeps "empty document" and "document did
// not exist" distinguishable: an empty backup restores an empty file.
func TestEmptyFileBackupIsNotEmptyMarker(t *testing.T) {
	dir := newRuleDir(t)
	target := filepath.Join(dir, CorrectionsFile)
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatalf("write empty document: %v", err)
	}
	plan := planFor(t, dir, "corrections:\n  - pattern: \"^x$\"\n    tmdb_id: 1\n")
	created, err := CommitPlan(plan, AddedByAI)
	if err != nil {
		t.Fatalf("CommitPlan: %v", err)
	}
	backup, err := os.ReadFile(created.Backup)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if string(backup) == missingDocumentMarker {
		t.Fatal("backup of an existing empty document carries the missing marker")
	}
	if len(backup) != 0 {
		t.Errorf("backup of an empty document = %q, want empty", backup)
	}
	restore, err := PlanRestore(dir, created.Backup)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if restore.RestoresMissing {
		t.Error("an empty backup was interpreted as 'document was missing'")
	}
}

// TestBackupFormIsEnforced: only <document>.bak-<UTC> regular files directly in
// the config directory are accepted. Symlinks, directories and look-alike names
// are refused, so rollback cannot import external content.
func TestBackupFormIsEnforced(t *testing.T) {
	dir := newRuleDir(t)
	scratch := t.TempDir()

	// A symlink that points at a real file outside the config directory.
	outside := filepath.Join(scratch, "outside.yaml")
	if err := os.WriteFile(outside, []byte("corrections:\n  - pattern: \"^evil$\"\n    tmdb_id: 1\n"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	link := filepath.Join(dir, CorrectionsFile+".bak-20260101T000000.000000000Z")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := PlanRestore(dir, link); !errors.Is(err, ErrBadBackup) {
		t.Errorf("PlanRestore(symlink) error = %v, want ErrBadBackup", err)
	}

	// A directory wearing a backup name.
	dirNamed := filepath.Join(dir, RulesFile+".bak-20260101T000001.000000000Z")
	if err := os.Mkdir(dirNamed, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := PlanRestore(dir, dirNamed); !errors.Is(err, ErrBadBackup) {
		t.Errorf("PlanRestore(directory) error = %v, want ErrBadBackup", err)
	}

	// Timestamp-ish but not the produced form.
	for _, name := range []string{
		CorrectionsFile + ".bak-20260101",
		CorrectionsFile + ".bak-2026-01-01",
		CorrectionsFile + ".bak",
		"notes.yaml.bak-20260101T000000.000000000Z",
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("corrections: []\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if _, err := PlanRestore(dir, path); !errors.Is(err, ErrBadBackup) {
			t.Errorf("PlanRestore(%q) error = %v, want ErrBadBackup", name, err)
		}
	}

	// A backup that lives outside the config directory.
	remote := filepath.Join(scratch, CorrectionsFile+".bak-20260101T000002.000000000Z")
	if err := os.WriteFile(remote, []byte("corrections: []\n"), 0o600); err != nil {
		t.Fatalf("write remote: %v", err)
	}
	if _, err := PlanRestore(dir, remote); !errors.Is(err, ErrBadBackup) {
		t.Errorf("PlanRestore(outside) error = %v, want ErrBadBackup", err)
	}
}

// TestCommitPlanReportsPublishedWhenAuditFails: the document is on disk, so the
// error must say "in effect, audit failed" and carry the backup path.
func TestCommitPlanReportsPublishedWhenAuditFails(t *testing.T) {
	dir := newRuleDir(t)
	// A directory where the history file should be makes the append fail.
	if err := os.Mkdir(filepath.Join(dir, HistoryFile), 0o700); err != nil {
		t.Fatalf("mkdir history: %v", err)
	}
	plan := planFor(t, dir, "corrections:\n  - pattern: \"^x$\"\n    tmdb_id: 1\n")

	result, err := CommitPlan(plan, AddedByAI)
	if !errors.Is(err, ErrAuditFailed) {
		t.Fatalf("CommitPlan error = %v, want ErrAuditFailed", err)
	}
	if result == nil {
		t.Fatal("CommitPlan returned no result; the caller cannot tell the rule is in effect")
	}
	if result.AuditErr == "" {
		t.Error("result.AuditErr is empty")
	}
	if result.Backup == "" {
		t.Error("result.Backup is empty; the message must name the undo path")
	}
	written, readErr := os.ReadFile(filepath.Join(dir, CorrectionsFile))
	if readErr != nil {
		t.Fatalf("read document: %v", readErr)
	}
	if string(written) != string(plan.CandidateBytes()) {
		t.Error("document was not published even though the error says 'published, audit failed'")
	}
}

// TestDocumentModesStayOwnerOnly covers gap 3: a 0600 document must not be
// widened to 0644, and new documents, backups and the history are owner-only.
func TestDocumentModesStayOwnerOnly(t *testing.T) {
	dir := newRuleDir(t)
	strict := filepath.Join(dir, CorrectionsFile)
	if err := os.Chmod(strict, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	result, err := CommitPlan(planFor(t, dir, "corrections:\n  - pattern: \"^x$\"\n    tmdb_id: 1\n"), AddedByAI)
	if err != nil {
		t.Fatalf("CommitPlan: %v", err)
	}
	if mode := fileMode(t, strict); mode != 0o600 {
		t.Errorf("replaced document mode = %o, want 600 (must not be widened)", mode)
	}
	if mode := fileMode(t, result.Backup); mode != 0o600 {
		t.Errorf("backup mode = %o, want 600", mode)
	}
	if mode := fileMode(t, filepath.Join(dir, HistoryFile)); mode != 0o600 {
		t.Errorf("history mode = %o, want 600", mode)
	}

	// A brand-new document is owner-only too.
	newDoc := filepath.Join(dir, "selection.pan.yaml")
	if err := os.Remove(newDoc); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove: %v", err)
	}
	created, err := CommitPlan(planForNamed(t, dir, "selection.pan.yaml", "selection.pan: {}\n"), AddedByAI)
	if err != nil {
		t.Fatalf("CommitPlan(create): %v", err)
	}
	if mode := fileMode(t, newDoc); mode != 0o600 {
		t.Errorf("new document mode = %o, want 600", mode)
	}
	if mode := fileMode(t, created.Backup); mode != 0o600 {
		t.Errorf("marker backup mode = %o, want 600", mode)
	}

	// An existing 0644 document keeps 0644: the rule is "never widen", not
	// "force 0600".
	wide := filepath.Join(dir, HooksFile)
	if err := os.Chmod(wide, 0o644); err != nil {
		t.Fatalf("chmod hooks: %v", err)
	}
	if _, err := CommitPlan(planFor(t, dir, "hooks: {}\n# wide\n"), AddedByAI); err != nil {
		t.Fatalf("CommitPlan(hooks): %v", err)
	}
	if mode := fileMode(t, wide); mode != 0o644 {
		t.Errorf("existing 0644 document mode = %o, want 644 unchanged", mode)
	}
}

// TestLockIsExclusiveAndReleased pins the lock primitive itself.
func TestLockIsExclusiveAndReleased(t *testing.T) {
	dir := t.TempDir()
	first, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	// A second acquisition must fail while the first is held (shortened timeout
	// so the test does not sit through the production wait).
	origWait := LockWait
	LockWait = 150 * time.Millisecond
	defer func() { LockWait = origWait }()
	if _, err := LockDir(dir); err == nil {
		t.Error("second LockDir succeeded while the first lock was held")
	} else if !errors.Is(err, ErrLocked) {
		t.Errorf("second LockDir error = %v, want ErrLocked", err)
	}
	LockWait = origWait
	if err := first.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := first.Unlock(); err != nil {
		t.Errorf("second Unlock: %v (must be idempotent)", err)
	}
	second, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir after unlock: %v", err)
	}
	if err := second.Unlock(); err != nil {
		t.Fatalf("Unlock second: %v", err)
	}
	// The lock file stays: it is the rendezvous point, not a "busy" flag. Only
	// the kernel lock on it means anything.
	if _, err := os.Stat(filepath.Join(dir, LockName)); err != nil {
		t.Errorf("lock file was removed: %v", err)
	}
}

// TestHeldLockIsNotStolenByAge is the regression for the removed mtime heuristic:
// a holder whose lock file looks arbitrarily old keeps the lock (it may be
// stopped, descheduled or blocked on I/O — age proves nothing).
func TestHeldLockIsNotStolenByAge(t *testing.T) {
	dir := t.TempDir()
	holder, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	defer func() { _ = holder.Unlock() }()

	lockPath := filepath.Join(dir, LockName)
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatalf("backdate lock file: %v", err)
	}

	origWait := LockWait
	LockWait = 200 * time.Millisecond
	defer func() { LockWait = origWait }()
	if _, err := LockDir(dir); err == nil {
		t.Fatal("a backdated lock file was stolen from a live holder")
	} else if !errors.Is(err, ErrLocked) {
		t.Errorf("error = %v, want ErrLocked", err)
	}
	// The waiter must not have touched the holder's lock file.
	info, statErr := os.Stat(lockPath)
	if statErr != nil {
		t.Fatalf("stat lock file: %v", statErr)
	}
	if !info.ModTime().Equal(old) {
		t.Errorf("waiter modified the lock file (mtime %s, want %s)", info.ModTime(), old)
	}
}

// TestStaleUnlockDoesNotReleaseNewHolder: releasing an *old* Lock value must not
// affect whoever holds the lock now. With flock a release is just closing one's
// own descriptor, so this holds by construction — the test keeps it that way.
func TestStaleUnlockDoesNotReleaseNewHolder(t *testing.T) {
	dir := t.TempDir()
	first, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir(first): %v", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatalf("Unlock(first): %v", err)
	}
	second, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir(second): %v", err)
	}
	defer func() { _ = second.Unlock() }()

	// The old Lock value is used again after the new holder acquired the lock.
	if err := first.Unlock(); err != nil {
		t.Fatalf("stale Unlock: %v", err)
	}

	origWait := LockWait
	LockWait = 200 * time.Millisecond
	defer func() { LockWait = origWait }()
	if _, err := LockDir(dir); err == nil {
		t.Fatal("a stale Unlock released the new holder's lock")
	} else if !errors.Is(err, ErrLocked) {
		t.Errorf("error = %v, want ErrLocked", err)
	}
}

// lockHelperEnv switches the test binary into "hold the lock and wait for stdin
// to close" mode, so the release-on-exit behaviour can be tested without sleeps.
const lockHelperEnv = "RK_RULES_LOCK_HELPER_DIR"

// TestLockHelperProcess is not a real test: it is the child fixture used by
// TestLockReleasedWhenHolderExits. It holds the lock until stdin closes, then
// exits (which must release the kernel lock).
func TestLockHelperProcess(t *testing.T) {
	dir := os.Getenv(lockHelperEnv)
	if dir == "" {
		t.Skip("child fixture; only runs when re-executed by TestLockReleasedWhenHolderExits")
	}
	lock, err := LockDir(dir)
	if err != nil {
		fmt.Printf("LOCK_FAILED %v\n", err)
		os.Exit(3)
	}
	fmt.Println("LOCKED")
	_, _ = io.Copy(io.Discard, os.Stdin) // hold until the parent closes the pipe
	_ = lock.Unlock()
	os.Exit(0)
}

// TestLockReleasedWhenHolderExits proves the lock belongs to the process, not to
// a file that someone has to clean up: while the child holds it the parent is
// refused; after the child exits (normally or by signal) the parent gets in.
func TestLockReleasedWhenHolderExits(t *testing.T) {
	for _, mode := range []string{"exit", "kill"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelperProcess$", "-test.timeout=60s")
			cmd.Env = append(os.Environ(), lockHelperEnv+"="+dir)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatalf("stdin pipe: %v", err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("stdout pipe: %v", err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatalf("start child: %v", err)
			}

			// Wait for the child to report that it holds the lock.
			reader := bufio.NewReader(stdout)
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				_ = cmd.Process.Kill()
				t.Fatalf("child did not report LOCKED: %v (%q)", readErr, line)
			}
			if !strings.Contains(line, "LOCKED") {
				_ = cmd.Process.Kill()
				t.Fatalf("child output = %q, want LOCKED", line)
			}

			origWait := LockWait
			LockWait = 200 * time.Millisecond
			if _, err := LockDir(dir); err == nil {
				_ = cmd.Process.Kill()
				t.Fatal("parent acquired the lock while the child held it")
			} else if !errors.Is(err, ErrLocked) {
				t.Errorf("error = %v, want ErrLocked", err)
			}
			LockWait = origWait

			if mode == "kill" {
				_ = cmd.Process.Kill()
			} else {
				_ = stdin.Close()
			}
			_ = cmd.Wait()

			// The kernel released the child's lock with its descriptor.
			after, err := LockDir(dir)
			if err != nil {
				t.Fatalf("lock was not released when the holder exited (%s): %v", mode, err)
			}
			if err := after.Unlock(); err != nil {
				t.Fatalf("Unlock after child exit: %v", err)
			}
		})
	}
}

// TestSnapshotIsWhatGetsValidated keeps the plan's digests and the staged bytes
// on one read: if the directory changes between plan and staging, the staged
// contents must still be the plan's snapshot (and the commit then refuses).
func TestSnapshotIsWhatGetsValidated(t *testing.T) {
	dir := newRuleDir(t)
	plan := planFor(t, dir, "corrections:\n  - pattern: \"^mine$\"\n    tmdb_id: 1\n")

	// Move a neighbour after the plan was computed.
	moved := "cms:\n  - key: changed\n"
	if err := os.WriteFile(filepath.Join(dir, SourcesFile), []byte(moved), 0o644); err != nil {
		t.Fatalf("write neighbour: %v", err)
	}
	staged := plan.SnapshotFiles()
	if got := string(staged[SourcesFile]); got == moved {
		t.Fatal("SnapshotFiles re-read the directory instead of returning the plan's snapshot")
	}
	if plan.AdjacentSHA256[SourcesFile] != sha256Hex(staged[SourcesFile]) {
		t.Error("the plan's adjacent digest does not describe the bytes it hands out for staging")
	}

	// And the commit refuses, because the neighbour moved since the snapshot.
	if _, err := CommitPlan(plan, AddedByAI); !errors.Is(err, ErrAdjacentChanged) {
		t.Fatalf("CommitPlan error = %v, want ErrAdjacentChanged", err)
	}
}

// fileMode returns a file's permission bits.
func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %q: %v", path, err)
	}
	return info.Mode().Perm()
}
