package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func legacyPayload(t *testing.T, dir, data string) (string, string) {
	t.Helper()
	root := filepath.Join(dir, "downloads", "private")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	path := filepath.Join(root, sum+".payload")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path, sum
}

func addLegacyPayloadAttempt(t *testing.T, dir, ref, digest string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO download_attempt(job_id,generation,payload_ref,payload_sha256,downloader_kind,downloader_instance_id,submission_state,created_at,updated_at)
 VALUES(1,1,?,?,'bt','original','confirmed',1,2)`, ref, digest)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceV3PayloadHistory(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	path, digest := legacyPayload(t, source.Dir, "original")
	other, replacement := legacyPayload(t, source.Dir, "another")
	addLegacyPayloadAttempt(t, source.Dir, path, digest)
	m := source.makeBackup(t)
	original := registryDigests(t, filepath.Join(source.Dir, "registry.db"))
	backup := registryDigests(t, filepath.Join(m.Dir, "registry.db"))
	if _, err := m.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := OpenReadOnly(filepath.Join(m.Target, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAttempt(ctx, 1)
	if err = errors.Join(err, s.Close()); err != nil || a.PayloadRef == nil || *a.PayloadRef != digest+".payload" {
		t.Fatal("old payload reference is not portable", err)
	}
	for name, change := range map[string]string{
		"replaced": "UPDATE download_attempt SET payload_ref='" + filepath.Base(other) + "',payload_sha256='" + replacement + "'",
		"removed":  "UPDATE download_attempt SET payload_ref=NULL,payload_sha256=NULL",
		"changed":  "UPDATE download_attempt SET updated_at=3",
	} {
		t.Run(name, func(t *testing.T) {
			candidate := m
			candidate.Target = filepath.Join(filepath.Dir(m.Dir), name)
			candidate.Migrate = func(_ context.Context, dir, id string) error {
				legacyBindingSQL(t, dir, change)
				return nil
			}
			if _, err := candidate.Upgrade(ctx); err == nil || !strings.Contains(err.Error(), "download_attempt history changed") ||
				!errors.Is(CheckDispatch(candidate.Target), ErrMaintenance) {
				t.Fatal("history check did not reject a changed attempt", err)
			}
		})
	}
	m.Target = filepath.Join(filepath.Dir(m.Dir), "restored")
	if _, err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	review := m
	review.Dir = m.Target
	if _, err := review.Reconcile(ctx, clearReview); !errors.Is(err, ErrMaintenance) || !errors.Is(CheckDispatch(m.Target), ErrMaintenance) {
		t.Fatal("original payload mount still points at a different copy")
	}
	if !maps.Equal(original, registryDigests(t, filepath.Join(source.Dir, "registry.db"))) ||
		!maps.Equal(backup, registryDigests(t, filepath.Join(m.Dir, "registry.db"))) {
		t.Fatal("maintenance changed the source or backup")
	}
	if err := os.Rename(source.Dir, source.Dir+"-offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := review.Reconcile(ctx, clearReview); !errors.Is(err, ErrMaintenance) {
		t.Fatal("missing original mount released dispatch")
	}
	if err := os.Rename(m.Target, source.Dir); err != nil {
		t.Fatal(err)
	}
	review.Dir = source.Dir
	if _, err := review.Reconcile(ctx, clearReview); err != nil {
		t.Fatal("restored copy at original mount was refused", err)
	}
	if !maps.Equal(backup, registryDigests(t, filepath.Join(review.Dir, "registry.db"))) {
		t.Fatal("restore rewrote v3 history")
	}
}

func TestMaintenanceV3RestoreRequiresAbsolutePayloads(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	_, digest := legacyPayload(t, source.Dir, "relative")
	addLegacyPayloadAttempt(t, source.Dir, digest+".payload", digest)
	m := source.makeBackup(t)
	if _, err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	m.Dir = m.Target
	if _, err := m.Reconcile(ctx, clearReview); !errors.Is(err, ErrMaintenance) || !errors.Is(CheckDispatch(m.Dir), ErrMaintenance) {
		t.Fatal("released a payload the v3 reader cannot open", err)
	}
}
