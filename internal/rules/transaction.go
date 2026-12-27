package rules

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

type journal struct {
	Before  map[string]string
	Changes []documentChange
}

type documentChange struct {
	File, Backup, After string
	Mode                fs.FileMode
}

func (s *Snapshot) Revision() string {
	raw, _ := json.Marshal(s.digests())
	return sha256Hex(raw)
}

func (s *Snapshot) With(updates map[string][]byte) (*Snapshot, error) {
	next := &Snapshot{Dir: s.Dir, Files: maps.Clone(s.Files)}
	for name, body := range updates {
		if !slices.Contains(DocumentNames, name) {
			return nil, ErrUnknownDocument
		}
		next.Files[name] = bytes.Clone(body)
	}
	return next, nil
}

func (s *Snapshot) Validate(validate func(dir string) error) error {
	dir, err := os.MkdirTemp("", "rk-validate-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for name, body := range s.Files {
		if !slices.Contains(DocumentNames, name) {
			return ErrUnknownDocument
		}
		if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
			return err
		}
	}
	return validate(dir)
}

func CommitDocuments(ctx context.Context, base *Snapshot, updates map[string][]byte, by string, validate func(string) error) (string, error) {
	if base == nil || base.Dir == "" || validate == nil {
		return "", errors.New("missing baseline or validation")
	}
	next, err := base.With(updates)
	if err != nil {
		return "", err
	}
	if err = next.Validate(validate); err != nil {
		return "", err
	}
	lock, err := LockDirContext(ctx, base.Dir)
	if err != nil {
		return "", err
	}
	defer lock.Unlock()
	current, err := ReadSnapshot(base.Dir)
	if err != nil {
		return "", err
	}
	baseline := base.digests()
	actual := current.digests()
	for _, name := range DocumentNames {
		if baseline[name] != actual[name] {
			return "", fmt.Errorf("%w: %s", ErrStalePlan, name)
		}
	}
	if current.Revision() == next.Revision() {
		return current.Revision(), nil
	}
	pending, err := prepareDocuments(current, next)
	if err != nil {
		return "", err
	}
	var audit error
	for _, change := range pending.Changes {
		previous, existed := current.Files[change.File]
		plan := &Plan{File: change.File, Dir: base.Dir}
		path := filepath.Join(base.Dir, backupDir, change.Backup)
		_, err = publishBacked(plan, "apply", next.Files[change.File], normalizeAuthor(by), existed, previous, change.Mode, path)
		if errors.Is(err, ErrAuditFailed) {
			audit = errors.Join(audit, err)
			continue
		}
		if err != nil {
			return "", errors.Join(err, rollbackDocuments(base.Dir, pending))
		}
	}
	published, err := readSnapshot(base.Dir)
	if err != nil {
		return "", errors.Join(err, rollbackDocuments(base.Dir, pending))
	}
	if published.Revision() != next.Revision() {
		return "", errors.Join(ErrStalePlan, rollbackDocuments(base.Dir, pending))
	}
	if err = finishDocuments(base.Dir); err != nil {
		return "", err
	}
	return published.Revision(), audit
}

func prepareDocuments(before, after *Snapshot) (journal, error) {
	dir := before.Dir
	j := journal{Before: before.digests()}
	order := slices.DeleteFunc(slices.Clone(DocumentNames), func(name string) bool { return name == RulesFile })
	order = append(order, RulesFile)
	for _, name := range order {
		previous, existed := before.Files[name]
		body, ok := after.Files[name]
		if !ok || existed && bytes.Equal(previous, body) {
			continue
		}
		target := filepath.Join(dir, name)
		var mode fs.FileMode
		if existed {
			info, err := os.Lstat(target)
			if err != nil {
				return j, err
			}
			if !info.Mode().IsRegular() {
				return j, fmt.Errorf("unsafe configuration file %s", name)
			}
			mode = info.Mode().Perm()
		}
		path, err := writeBackup(target, previous, existed)
		if err != nil {
			return j, err
		}
		j.Changes = append(j.Changes, documentChange{File: name, Backup: filepath.Base(path), After: sha256Hex(body), Mode: mode})
	}
	if err := syncDirectory(filepath.Join(dir, backupDir)); err != nil {
		return j, err
	}
	data, err := json.Marshal(j)
	if err != nil {
		return j, err
	}
	if err = writeFileAtomicFor(filepath.Join(dir, config.GenerationFile), data, 0600); err != nil {
		return j, err
	}
	return j, syncDirectory(dir)
}

func RecoverDocuments(ctx context.Context, dir string) error {
	if _, err := config.Generation(dir); !errors.Is(err, config.ErrPending) {
		return err
	}
	lock, err := LockDirContext(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if _, err := config.Generation(dir); !errors.Is(err, config.ErrPending) {
		return err
	}
	path := filepath.Join(dir, config.GenerationFile)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return config.ErrPending
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var j journal
	if err := json.Unmarshal(raw, &j); err != nil {
		return config.ErrPending
	}
	return rollbackDocuments(dir, j)
}

func rollbackDocuments(dir string, j journal) error {
	if len(j.Changes) == 0 || j.Before == nil {
		return config.ErrPending
	}
	current, err := readSnapshot(dir)
	if err != nil {
		return err
	}
	now := current.digests()
	originals := make(map[string][]byte)
	for _, c := range j.Changes {
		if !slices.Contains(DocumentNames, c.File) || filepath.Base(c.Backup) != c.Backup || c.After == "" {
			return ErrBadBackup
		}
		if _, seen := originals[c.File]; seen {
			return ErrBadBackup
		}
		b, body, err := readBackup(dir, filepath.Join(dir, backupDir, c.Backup))
		if err != nil {
			return err
		}
		previous, existed := j.Before[c.File]
		if b.File != c.File || existed == b.Missing || existed && b.SHA256 != previous {
			return ErrBadBackup
		}
		originals[c.File] = body
		if now[c.File] == c.After {
			if existed {
				now[c.File] = previous
			} else {
				delete(now, c.File)
			}
		}
	}
	if !maps.Equal(now, j.Before) {
		return fmt.Errorf("%w: interrupted update conflicts with local edits", ErrStalePlan)
	}
	for i := len(j.Changes) - 1; i >= 0; i-- {
		c := j.Changes[i]
		body, exists := current.Files[c.File]
		if !exists || sha256Hex(body) != c.After {
			continue
		}
		path := filepath.Join(dir, c.File)
		if _, existed := j.Before[c.File]; existed {
			err = writeFileAtomicFor(path, originals[c.File], c.Mode.Perm())
		} else {
			err = os.Remove(path)
		}
		if err != nil {
			return err
		}
	}
	restored, err := readSnapshot(dir)
	if err != nil {
		return err
	}
	if !maps.Equal(restored.digests(), j.Before) {
		return ErrStalePlan
	}
	return finishDocuments(dir)
}

func finishDocuments(dir string) error {
	if err := syncDirectory(dir); err != nil {
		return err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	if err := writeFileAtomicFor(filepath.Join(dir, config.GenerationFile), []byte(hex.EncodeToString(id[:])), 0600); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
