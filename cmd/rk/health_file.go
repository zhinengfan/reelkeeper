package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

const (
	maxHealthStages = 512
	maxHealthBytes  = 1 << 20
)

type healthHistory struct {
	Stages        []health.Stage         `json:"stages"`
	Snapshot      health.SnapshotAttempt `json:"snapshot"`
	VerifiedFiles []string               `json:"verified_files,omitempty"`
}

var errHealthHistory = errors.New("cannot read or save private health status")

func healthDirectory(dir string) string {
	return filepath.Join(dir, "runtime-health")
}

func loadHealth(dir string) (healthHistory, error) {
	var h healthHistory
	root := healthDirectory(dir)
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return h, errHealthHistory
	}
	path := filepath.Join(root, "current.json")
	info, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > maxHealthBytes {
		return h, errHealthHistory
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &h) != nil || len(h.Stages) > maxHealthStages {
		return healthHistory{}, errHealthHistory
	}
	for _, row := range h.Stages {
		if !row.Valid() {
			return healthHistory{}, errHealthHistory
		}
	}
	if h.Snapshot.Reason != "" && !health.ValidCode(h.Snapshot.Reason) {
		return healthHistory{}, errHealthHistory
	}
	return h, nil
}

// A manual snapshot and service rounds can finish in different processes.
// Only the short status update is serialized, never a probe or backup.
func updateHealth(dir string, change func(*healthHistory)) error {
	root := healthDirectory(dir)
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return errHealthHistory
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errHealthHistory
	}
	lock, err := rules.LockDir(root)
	if err != nil {
		return errHealthHistory
	}
	defer lock.Unlock()
	h, err := loadHealth(dir)
	if err != nil {
		return err
	}
	change(&h)
	raw, err := json.Marshal(h)
	if err != nil || len(raw) > maxHealthBytes {
		return errHealthHistory
	}
	f, err := os.CreateTemp(root, ".health-*")
	if err != nil {
		return errHealthHistory
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if errors.Join(err, f.Close()) != nil || os.Rename(f.Name(), filepath.Join(root, "current.json")) != nil {
		return errHealthHistory
	}
	parent, err := os.Open(root)
	if err != nil {
		return errHealthHistory
	}
	defer parent.Close()
	if parent.Sync() != nil {
		return errHealthHistory
	}
	return nil
}
