package rules

// Preview / apply / rollback for the rule documents. The unit of change is one
// whole document of the seven-file set; partial edits and remote pushes are
// unsupported. Every change is staged and validated before it lands (apply and
// rollback share the path, so a bad backup is refused like a bad candidate),
// runs inside one critical section (lock.go) that refuses a stale plan instead
// of overwriting, is reversible (timestamped backups; a marker restores "did
// not exist", never an empty file), and is recorded in rules-history.jsonl.
// If that audit append fails after publish, ErrAuditFailed says so — the rule
// *is* in effect; the caller must not report it as "not applied". Nothing here
// reloads `rk serve`: sources/playback are startup-consumed, may need restart.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// DocumentNames is the seven-document set `rk rules validate` covers. A
// candidate may only replace one of these: writing an arbitrary file into the
// config directory would be a different capability with different risks.
var DocumentNames = []string{
	RulesFile, CorrectionsFile, SourcesFile, HooksFile,
	"selection.cms.yaml", "selection.bt.yaml", "selection.pan.yaml",
}

// IsDocumentName reports whether name is one of DocumentNames.
func IsDocumentName(name string) bool {
	name = strings.TrimSpace(name)
	for _, known := range DocumentNames {
		if name == known {
			return true
		}
	}
	return false
}

// HistoryFile is the append-only audit trail kept next to the documents.
const HistoryFile = "rules-history.jsonl"

// missingDocumentMarker is the whole content of a backup that records "this
// document did not exist". Restoring it deletes the document. The bytes are a
// single comment line, so it can never be produced by writing a real YAML
// document; an empty file is *not* this marker and restores as empty.
const missingDocumentMarker = "# rk-rules-backup: the document did not exist\n"

// backupNamePattern is the only backup form this package produces and accepts:
// <document>.bak-<UTC 20060102T150405.000000000Z>. Anything else is refused.
var backupNamePattern = regexp.MustCompile(`^(.+\.yaml)\.bak-([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)$`)

// Errors callers branch on.
var (
	// ErrUnknownDocument means the candidate is not one of the seven documents.
	ErrUnknownDocument = errors.New("unrecognized rule file")
	// ErrStalePlan means the document changed after the plan was computed.
	ErrStalePlan = errors.New("rule file changed since preview")
	// ErrAdjacentChanged means a document that participated in validation changed.
	ErrAdjacentChanged = errors.New("another validated rule file changed since preview")
	// ErrBadBackup means the path is not a backup this package produced.
	ErrBadBackup = errors.New("invalid rule backup")
	// ErrAuditFailed wraps an audit-append failure after a successful publish.
	ErrAuditFailed = errors.New("rules updated but audit log write failed")
)

// Plan is what a change would do, computed without writing anything.
type Plan struct {
	// File is the document name (e.g. "corrections.yaml").
	File string `json:"file"`
	// Dir is the config directory the change targets.
	Dir string `json:"dir"`
	// Exists is false when the document is not there yet.
	Exists bool `json:"exists"`
	// Changed is false when the candidate is byte-identical to the current file.
	Changed bool `json:"changed"`
	// Diff is a unified diff (candidate relative to current); empty when unchanged.
	Diff           string          `json:"diff,omitempty"`
	QualityChanges []QualityChange `json:"quality_changes,omitempty"`
	// CurrentSHA256 / CandidateSHA256 identify the two versions. CurrentSHA256 is
	// the snapshot the caller validated; CommitPlan refuses to write if the file
	// no longer hashes to it.
	CurrentSHA256   string `json:"current_sha256,omitempty"`
	CandidateSHA256 string `json:"candidate_sha256"`
	// AdjacentSHA256 is the content digest of the other documents that were part
	// of the validation set. CommitPlan re-checks them under the lock.
	AdjacentSHA256 map[string]string `json:"adjacent_sha256,omitempty"`
	// snapshot holds the exact bytes the plan was computed from. The caller stages
	// validation from *this* snapshot, so "what was validated" and "what the plan
	// refuses to overwrite" are the same read — not two.
	snapshot *Snapshot
	// RestoreFrom is set when this plan restores a backup instead of applying an
	// independent candidate, and names the backup file.
	RestoreFrom string `json:"restore_from,omitempty"`
	// RestoresMissing is true when the plan's effect is "delete this document".
	RestoresMissing bool `json:"restores_missing,omitempty"`

	// candidate holds the validated bytes; never marshalled. Empty with
	// RestoresMissing true.
	candidate []byte
}

// CandidateBytes returns the bytes the plan would write.
func (p *Plan) CandidateBytes() []byte { return p.candidate }

// Result is the outcome of an applied change (apply or rollback).
type Result struct {
	File          string `json:"file"`
	Dir           string `json:"dir"`
	Action        string `json:"action"` // "apply" | "rollback"
	Backup        string `json:"backup"` // path of the backup that can undo this write
	RestoredFrom  string `json:"restored_from,omitempty"`
	PreviousSHA   string `json:"previous_sha256,omitempty"`
	WrittenSHA    string `json:"written_sha256"`
	By            string `json:"by"`
	History       string `json:"history"`
	ReplacedExist bool   `json:"replaced_existing"`
	// Removed is true when the write deleted the document (restoring "missing").
	Removed bool `json:"removed,omitempty"`
	// AuditErr is non-empty when the document was published but the audit line
	// could not be written. Published stays true in that case.
	AuditErr string `json:"audit_error,omitempty"`
}

// Backup is one `.bak-<timestamp>` file.
type Backup struct {
	File    string `json:"file"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	ModAt   int64  `json:"mod_at"`
	Missing bool   `json:"missing_document,omitempty"`
}

// Snapshot is one read of the seven rule documents.
//
// It exists to keep validation and the commit guard on the same bytes: the plan
// records digests from this read, the caller stages the candidate on top of these
// exact contents, and CommitPlan re-reads under the lock to detect movement.
type Snapshot struct {
	Dir   string
	Files map[string][]byte // only documents that exist
}

// ReadSnapshot reads every rule document once.
func ReadSnapshot(dir string) (*Snapshot, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("empty config directory")
	}
	dir = filepath.Clean(dir)
	generation, err := config.Generation(dir)
	if err != nil {
		return nil, err
	}
	snapshot, err := readSnapshot(dir)
	if err != nil {
		return nil, err
	}
	if err = config.CheckGeneration(dir, generation); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func readSnapshot(dir string) (*Snapshot, error) {
	snapshot := &Snapshot{Dir: dir, Files: make(map[string][]byte, len(DocumentNames))}
	for _, name := range DocumentNames {
		body, exists, err := readDocument(dir, name)
		if err != nil {
			return nil, err
		}
		if exists {
			snapshot.Files[name] = body
		}
	}
	return snapshot, nil
}

// Files returns a copy of the snapshot contents, for staging validation.
func (p *Plan) SnapshotFiles() map[string][]byte {
	out := make(map[string][]byte, len(DocumentNames))
	if p == nil || p.snapshot == nil {
		return out
	}
	for name, body := range p.snapshot.Files {
		copied := make([]byte, len(body))
		copy(copied, body)
		out[name] = copied
	}
	return out
}

func (s *Snapshot) digests() map[string]string {
	out := make(map[string]string, len(s.Files))
	for name, body := range s.Files {
		out[name] = sha256Hex(body)
	}
	return out
}

// PlanDocument computes what applying candidatePath to dir/<name> would change.
// It reads both sides and writes nothing; validation is the caller's job (the
// command validates a staged copy, so validation and preview cannot diverge).
func PlanDocument(dir, candidatePath string) (*Plan, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("empty config directory")
	}
	dir = filepath.Clean(dir)
	name := filepath.Base(strings.TrimSpace(candidatePath))
	if !IsDocumentName(name) || strings.TrimSpace(name) != name {
		return nil, fmt.Errorf("%w (got %q, expected one of %s)",
			ErrUnknownDocument, name, strings.Join(DocumentNames, " / "))
	}

	candidate, err := os.ReadFile(candidatePath)
	if err != nil {
		return nil, fmt.Errorf("read candidate %q: %w", candidatePath, err)
	}
	if len(strings.TrimSpace(string(candidate))) == 0 {
		// An empty document would silently disable corrections / rules; that is
		// never what "apply this candidate" should mean.
		return nil, fmt.Errorf("empty candidate %q would clear the rules", candidatePath)
	}

	// One read of the directory: the digests the commit will re-check and the
	// bytes the caller will validate come from the same snapshot.
	snapshot, err := ReadSnapshot(dir)
	if err != nil {
		return nil, err
	}
	plan := &Plan{
		File:            name,
		Dir:             dir,
		CandidateSHA256: sha256Hex(candidate),
		candidate:       candidate,
		snapshot:        snapshot,
	}
	current, exists := snapshot.Files[name]
	plan.Exists = exists
	plan.AdjacentSHA256 = snapshot.digests()
	delete(plan.AdjacentSHA256, name)
	if exists {
		plan.CurrentSHA256 = sha256Hex(current)
		if plan.CurrentSHA256 == plan.CandidateSHA256 {
			return plan, nil
		}
	}
	plan.Changed = true
	plan.Diff = UnifiedDiff(name, current, candidate)
	if name == RulesFile {
		plan.QualityChanges = previewQuality(current, candidate)
	}
	return plan, nil
}

// PlanRestore turns one backup into a plan: it reads the backup, decides whether
// it means "restore these bytes" or "restore the document's absence", and
// records the digests to re-check at commit time.
//
// It does not validate: the caller stages dir/<File> = the restored bytes (or
// removes it for a missing-marker backup) and runs the usual validator. That is
// what makes a bad backup refusable *before* anything is published.
func PlanRestore(dir, backupPath string) (*Plan, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("empty config directory")
	}
	dir = filepath.Clean(dir)
	backup, body, err := readBackup(dir, backupPath)
	if err != nil {
		return nil, err
	}
	file := backup.File

	snapshot, err := ReadSnapshot(dir)
	if err != nil {
		return nil, err
	}
	plan := &Plan{
		File:        file,
		Dir:         dir,
		RestoreFrom: backupPath,
		snapshot:    snapshot,
	}
	current, exists := snapshot.Files[file]
	plan.Exists = exists
	plan.AdjacentSHA256 = snapshot.digests()
	delete(plan.AdjacentSHA256, file)
	if exists {
		plan.CurrentSHA256 = sha256Hex(current)
	}

	if backup.Missing {
		plan.RestoresMissing = true
		plan.CandidateSHA256 = ""
		plan.Changed = exists
		if exists {
			plan.Diff = UnifiedDiff(file, current, nil)
		}
		return plan, nil
	}

	plan.CandidateSHA256 = sha256Hex(body)
	plan.candidate = body
	if exists && plan.CurrentSHA256 == plan.CandidateSHA256 {
		return plan, nil // already identical to the backup
	}
	plan.Changed = true
	plan.Diff = UnifiedDiff(file, current, body)
	if file == RulesFile {
		plan.QualityChanges = previewQuality(current, body)
	}
	return plan, nil
}

// CommitPlan publishes a plan: it takes the critical section, re-reads the
// document, refuses a stale base (ErrStalePlan) or changed neighbours
// (ErrAdjacentChanged), backs the current bytes up, writes atomically and
// records the change. It does not validate — callers must have staged and
// validated the candidate (see the package comment).
func CommitPlan(plan *Plan, by string) (*Result, error) {
	if plan == nil {
		return nil, errors.New("rules: commit: nil plan")
	}
	if !plan.Changed {
		return nil, errors.New("rules: commit: plan has no change")
	}
	var result *Result
	err := withLock(plan.Dir, func(*Lock) error {
		if err := recheckPlan(plan); err != nil {
			return err
		}
		action := "apply"
		if plan.RestoreFrom != "" {
			restored, _, err := readBackup(plan.Dir, plan.RestoreFrom)
			if err != nil {
				return err
			}
			if restored.File != plan.File || restored.Missing != plan.RestoresMissing || (!restored.Missing && restored.SHA256 != plan.CandidateSHA256) {
				return ErrBadBackup
			}
			action = "rollback"
		}
		written, err := publish(plan, action, plan.candidate, normalizeAuthor(by), plan.Exists)
		if written != nil {
			// Keep the result even when the audit append failed: the document is
			// already published and the caller must be able to say so.
			result = written
		}
		return err
	})
	if result == nil && err != nil {
		return nil, err
	}
	return result, err
}

// recheckPlan refuses to publish on top of a snapshot that moved. It runs inside
// the lock; the reads therefore cannot interleave with another locked writer.
func recheckPlan(plan *Plan) error {
	current, exists, err := readDocument(plan.Dir, plan.File)
	if err != nil {
		return err
	}
	if exists != plan.Exists {
		return fmt.Errorf("%w: %s appeared or disappeared (existed at preview: %t)",
			ErrStalePlan, plan.File, plan.Exists)
	}
	if exists {
		if got := sha256Hex(current); got != plan.CurrentSHA256 {
			return fmt.Errorf("%w: %s now has hash %s, previously %s. Preview again",
				ErrStalePlan, plan.File, shortSHA(got), shortSHA(plan.CurrentSHA256))
		}
	}
	fresh, err := ReadSnapshot(plan.Dir)
	if err != nil {
		return err
	}
	adjacent := fresh.digests()
	delete(adjacent, plan.File)
	for name, want := range plan.AdjacentSHA256 {
		if got := adjacent[name]; got != want {
			return fmt.Errorf("%w: %s changed from %s to %s. Preview again",
				ErrAdjacentChanged, name, shortSHA(want), shortSHA(got))
		}
	}
	for name := range adjacent {
		if _, known := plan.AdjacentSHA256[name]; !known {
			return fmt.Errorf("%w: %s appeared. Preview again", ErrAdjacentChanged, name)
		}
	}
	return nil
}

// publish writes one document inside an already-held lock.
func publish(plan *Plan, action string, body []byte, by string, existed bool) (*Result, error) {
	target := filepath.Join(plan.Dir, plan.File)
	previous, err := readIfExists(target)
	if err != nil {
		return nil, err
	}
	previousMode, err := existingMode(target)
	if err != nil {
		return nil, err
	}

	backupPath, err := writeBackup(target, previous, existed)
	if err != nil {
		return nil, err
	}

	return publishBacked(plan, action, body, by, existed, previous, previousMode, backupPath)
}
func publishBacked(plan *Plan, action string, body []byte, by string, existed bool, previous []byte, previousMode fs.FileMode, backupPath string) (*Result, error) {
	target := filepath.Join(plan.Dir, plan.File)
	remove := plan.RestoresMissing
	if remove {
		if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("rules: remove %q: %w", target, err)
		}
	} else if err := writeFileAtomicFor(target, body, nextDocumentMode(previousMode, existed)); err != nil {
		return nil, fmt.Errorf("rules: write %q: %w", target, err)
	}

	result := &Result{
		File:          plan.File,
		Dir:           plan.Dir,
		Action:        action,
		Backup:        backupPath,
		RestoredFrom:  plan.RestoreFrom,
		WrittenSHA:    sha256Hex(body),
		By:            by,
		History:       filepath.Join(plan.Dir, HistoryFile),
		ReplacedExist: existed,
		Removed:       remove,
	}
	if existed {
		result.PreviousSHA = sha256Hex(previous)
	}
	if !remove {
		written, err := os.ReadFile(target)
		if err != nil {
			return result, fmt.Errorf("rules: verify %q: %w", target, err)
		}
		result.WrittenSHA = sha256Hex(written)
	}

	entry := historyEntry{
		At:            time.Now().UTC().Format(time.RFC3339),
		Action:        action,
		File:          result.File,
		Backup:        result.Backup,
		RestoredFrom:  result.RestoredFrom,
		PreviousSHA:   result.PreviousSHA,
		WrittenSHA:    result.WrittenSHA,
		By:            by,
		ReplacedExist: existed,
		Removed:       remove,
	}
	if err := appendHistory(plan.Dir, entry); err != nil {
		// The document is already published: say so, keep the backup path, and
		// let the caller report "in effect, audit failed" instead of "not
		// applied".
		result.AuditErr = err.Error()
		return result, fmt.Errorf("%w: updated %s (backup %s): %v",
			ErrAuditFailed, result.File, result.Backup, err)
	}
	return result, nil
}

// ListBackups returns the `.bak-*` files of one document, newest first.
func ListBackups(dir, file string) ([]Backup, error) {
	if !IsDocumentName(file) {
		return nil, fmt.Errorf("%w (got %q)", ErrUnknownDocument, file)
	}
	backups := make([]Backup, 0)
	for _, root := range []string{dir, filepath.Join(dir, backupDir)} {
		if root != dir {
			if err := checkBackupDir(root); errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrBadBackup) {
				continue
			} else if err != nil {
				return nil, err
			}
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), file+".bak-") {
				continue
			}
			backup, _, err := readBackup(dir, filepath.Join(root, entry.Name()))
			if errors.Is(err, ErrBadBackup) {
				continue
			}
			if err != nil {
				return nil, err
			}
			backups = append(backups, backup)
		}
	}
	sort.SliceStable(backups, func(i, j int) bool { return filepath.Base(backups[i].Path) > filepath.Base(backups[j].Path) })
	return backups, nil
}

func validBackupName(match []string) bool {
	return match != nil && IsDocumentName(match[1]) && strings.TrimSpace(match[1]) == match[1]
}

func readBackup(dir, path string) (Backup, []byte, error) {
	path = filepath.Clean(path)
	root := filepath.Dir(path)
	managed := root == filepath.Join(dir, backupDir)
	match := backupNamePattern.FindStringSubmatch(filepath.Base(path))
	if !validBackupName(match) || (!managed && root != filepath.Clean(dir)) {
		return Backup{}, nil, fmt.Errorf("%w: %q", ErrBadBackup, path)
	}
	if managed {
		if err := checkBackupDir(root); err != nil {
			return Backup{}, nil, fmt.Errorf("%w: %v", ErrBadBackup, err)
		}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || (managed && info.Size() > backupLimit) {
		return Backup{}, nil, fmt.Errorf("%w: %q", ErrBadBackup, path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return Backup{}, nil, err
	}
	backup := Backup{File: match[1], Path: path, Size: info.Size(), ModAt: info.ModTime().Unix(), SHA256: sha256Hex(body), Missing: string(body) == missingDocumentMarker}
	if managed {
		proof, missing := verifiedProof(path, backup.SHA256, backup.Missing, info)
		backup.Missing = missing
		if proof == "" {
			return Backup{}, nil, fmt.Errorf("%w: cannot verify origin or contents of %q. No changes made", ErrBadBackup, path)
		}
	}
	return backup, body, nil
}

// readDocument reads one document and reports whether it exists.
func readDocument(dir, name string) ([]byte, bool, error) {
	path := filepath.Join(dir, name)
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("rules: read %q: %w", path, err)
	}
	return body, true, nil
}

// historyEntry is one line of rules-history.jsonl.
type historyEntry struct {
	At            string `json:"at"`
	Action        string `json:"action"`
	File          string `json:"file"`
	Backup        string `json:"backup,omitempty"`
	RestoredFrom  string `json:"restored_from,omitempty"`
	PreviousSHA   string `json:"previous_sha256,omitempty"`
	WrittenSHA    string `json:"written_sha256"`
	By            string `json:"by"`
	ReplacedExist bool   `json:"replaced_existing"`
	Removed       bool   `json:"removed,omitempty"`
}

// appendHistory adds one line to <dir>/rules-history.jsonl (owner-only).
func appendHistory(dir string, entry historyEntry) error {
	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("rules: marshal history entry: %w", err)
	}
	path := filepath.Join(dir, HistoryFile)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("rules: open audit log %q: %w", path, err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("rules: write audit log %q: %w", path, err)
	}
	return nil
}

// nextDocumentMode keeps a document's own permission as the upper bound and
// defaults a new one to owner-only. Widening an existing 0600 file to 0644 is
// exactly the bug this replaces.
func nextDocumentMode(existing fs.FileMode, existed bool) fs.FileMode {
	if existed {
		return existing.Perm()
	}
	return 0o600
}

// existingMode returns the mode of path, or 0 when it does not exist.
func existingMode(path string) (fs.FileMode, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("rules: stat %q: %w", path, err)
	}
	return info.Mode().Perm(), nil
}

// writeFileAtomicFor writes body to path through a temp file in the same
// directory, then renames it. The single atomic-write implementation of this
// package: AppendCorrectionFile and the apply/rollback paths all use it, so
// permissions and durability behave the same everywhere.
func writeFileAtomicFor(path string, body []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".rk-rules-*.yaml")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)

	if _, err := temp.Write(body); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}

// readIfExists returns the file body, or nil when it does not exist.
func readIfExists(path string) ([]byte, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("rules: read %q: %w", path, err)
	}
	return body, nil
}

// normalizeAuthor maps an empty author to the "human" default used by
// corrections (`added_by: human|ai`), so the history uses the same vocabulary.
func normalizeAuthor(by string) string {
	by = strings.ToLower(strings.TrimSpace(by))
	if by == "" {
		return AddedByHuman
	}
	return by
}

// sha256Hex is the lowercase hex digest used in plans, history and backups.
func sha256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// shortSHA renders the first 12 hex chars of a digest.
func shortSHA(digest string) string {
	if len(digest) <= 12 {
		return digest
	}
	return digest[:12]
}

// UnifiedDiff renders a line diff of before → after with three lines of
// context, in the usual "-" / "+" / " " form. It is deliberately small (rules
// documents are tens to hundreds of lines) and dependency-free.
func UnifiedDiff(name string, before, after []byte) string {
	if string(before) == string(after) {
		return ""
	}
	oldLines := splitLines(before)
	newLines := splitLines(after)
	ops := diffLines(oldLines, newLines)
	if len(ops) == 0 {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- %s (current)\n", name)
	fmt.Fprintf(&b, "+++ %s (candidate)\n", name)
	const context = 3
	i := 0
	for i < len(ops) {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := i - context
		if start < 0 {
			start = 0
		}
		end := i
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			next := end
			for next < len(ops) && ops[next].kind == ' ' {
				next++
			}
			if next < len(ops) && next-end <= context*2 {
				end = next
				continue
			}
			break
		}
		if end < len(ops) {
			end += context
			if end > len(ops) {
				end = len(ops)
			}
		}
		hunk := ops[start:end]
		oldCount := countOps(hunk, ' ') + countOps(hunk, '-')
		newCount := countOps(hunk, ' ') + countOps(hunk, '+')
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n",
			ops[start].oldLine+1, oldCount,
			ops[start].newLine+1, newCount)
		for _, op := range hunk {
			b.WriteByte(op.kind)
			b.WriteString(op.text)
			if !strings.HasSuffix(op.text, "\n") {
				b.WriteString("\n\\ No newline at end of file\n")
			}
		}
		i = end
	}
	return b.String()
}

type diffOp struct {
	kind    byte // ' ', '-', '+'
	text    string
	oldLine int
	newLine int
}

// countOps counts the diff lines of one kind inside a hunk.
func countOps(ops []diffOp, kind byte) int {
	n := 0
	for _, op := range ops {
		if op.kind == kind {
			n++
		}
	}
	return n
}

// Keep line endings so the diff can distinguish a missing final newline.
func splitLines(body []byte) []string {
	lines := strings.SplitAfter(string(body), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// diffLines computes an LCS-based line diff. O(n*m) memory in the worst case;
// rule documents are small enough that a simple table is the honest choice
// (no partial-match heuristics, no dependency).
func diffLines(oldLines, newLines []string) []diffOp {
	n, m := len(oldLines), len(newLines)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case oldLines[i] == newLines[j]:
			ops = append(ops, diffOp{kind: ' ', text: oldLines[i], oldLine: i, newLine: j})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			ops = append(ops, diffOp{kind: '-', text: oldLines[i], oldLine: i, newLine: j})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', text: newLines[j], oldLine: i, newLine: j})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: '-', text: oldLines[i], oldLine: i, newLine: j})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: '+', text: newLines[j], oldLine: i, newLine: j})
	}
	return ops
}
