package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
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

func pendingPayload(t *testing.T) (Maintenance, string, string) {
	t.Helper()
	m := maintenanceFixture(t, 3)
	if err := upgradeFixture(t, filepath.Join(m.Dir, "registry.db"), 3); err != nil {
		t.Fatal(err)
	}
	path, sum := legacyPayload(t, m.Dir, "original")
	return m, path, sum
}

func setPendingRoute(t *testing.T, m Maintenance, route string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(m.Dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE download_job SET state='requested',route=? WHERE id=1", route)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

func torrentRoute(ref, sum string) string {
	raw, _ := json.Marshal(map[string]any{
		"kinds": []string{"bt"}, "instance": "original", "category": "tv",
		"torrent": map[string]any{"ref": ref, "sha256": sum, "bytes": len("original")},
	})
	return string(raw)
}

func TestMaintenancePendingPayloads(t *testing.T) {
	for _, name := range []string{"missing", "changed", "different root", "traversal", "bad digest", "wrong size",
		"symlink", "hardlink", "malformed", "empty input", "missing handoff", "missing share", "different attempt"} {
		t.Run(name, func(t *testing.T) {
			m, path, sum := pendingPayload(t)
			route := torrentRoute(filepath.Base(path), sum)
			var err error
			switch name {
			case "missing":
				err = os.Remove(path)
			case "changed":
				err = os.WriteFile(path, []byte("replaced"), 0600)
			case "different root":
				other, _ := legacyPayload(t, t.TempDir(), "original")
				route = torrentRoute(other, sum)
			case "traversal":
				route = torrentRoute("../private/"+filepath.Base(path), sum)
			case "bad digest":
				route = torrentRoute(path, strings.Repeat("a", 64))
			case "wrong size":
				route = strings.Replace(route, `"bytes":8`, `"bytes":7`, 1)
			case "symlink":
				if err = os.Rename(path, path+".held"); err == nil {
					err = os.Symlink(path+".held", path)
				}
			case "hardlink":
				err = os.Link(path, filepath.Join(t.TempDir(), "alias"))
			case "malformed":
				route = `{"torrent":`
			case "empty input":
				route = `{"kinds":["bt"],"torrent":{}}`
			case "missing handoff":
				route = strings.Replace(route, "torrent", "handoff", 1)
				err = os.Remove(path)
			case "missing share":
				route = `{"kinds":["pan"],"share_ref":"` + sum + `"}`
				err = os.Remove(path)
			case "different attempt":
				other, digest := legacyPayload(t, m.Dir, "different")
				addLegacyPayloadAttempt(t, m.Dir, other, digest)
			}
			if err != nil {
				t.Fatal(err)
			}
			setPendingRoute(t, m, route)
			if _, err := m.Backup(t.Context()); err == nil {
				t.Fatal("backup accepted an unverifiable private input")
			}
		})
	}
}

func TestMaintenanceV4AbsoluteTorrent(t *testing.T) {
	ctx := t.Context()
	for _, withAttempt := range []bool{false, true} {
		t.Run(fmt.Sprintf("attempt=%t", withAttempt), func(t *testing.T) {
			src, path, sum := pendingPayload(t)
			setPendingRoute(t, src, torrentRoute(path, sum))
			if withAttempt {
				addLegacyPayloadAttempt(t, src.Dir, path, sum)
			}
			original := registryDigests(t, filepath.Join(src.Dir, "registry.db"))
			m := src.makeBackup(t)
			backup := registryDigests(t, filepath.Join(m.Dir, "registry.db"))
			if _, err := m.Restore(ctx); err != nil {
				t.Fatal(err)
			}
			review := m
			review.Dir = m.Target
			if _, err := review.Reconcile(ctx, clearReview); !errors.Is(err, ErrMaintenance) || !errors.Is(CheckDispatch(review.Dir), ErrMaintenance) {
				t.Fatal("released a restore still pointing at the original volume", err)
			}
			if !maps.Equal(original, registryDigests(t, filepath.Join(src.Dir, "registry.db"))) {
				t.Fatal("maintenance changed the source")
			}
			if err := os.Rename(src.Dir, src.Dir+"-offline"); err != nil {
				t.Fatal(err)
			}
			m.Target = filepath.Join(filepath.Dir(m.Dir), "upgrade")
			if _, err := m.Upgrade(ctx); err != nil {
				t.Fatal(err)
			}
			upgraded := m
			upgraded.Dir = m.Target
			if _, err := upgraded.Reconcile(ctx, clearReview); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.Join(upgraded.Dir, "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			var route string
			if err := db.QueryRow("SELECT route FROM download_job WHERE id=1").Scan(&route); err != nil || route != torrentRoute(filepath.Base(path), sum) {
				t.Fatal("upgrade changed more than the reference or kept the old path", err)
			}
			if _, err := db.Exec("UPDATE download_job SET route=''"); err == nil {
				t.Fatal("the upgraded route can be changed")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			upgraded.Target = filepath.Join(filepath.Dir(m.Dir), "second")
			second := upgraded.makeBackup(t)
			if _, err := second.Verify(ctx); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(review.Dir, src.Dir); err != nil {
				t.Fatal(err)
			}
			review.Dir = src.Dir
			if _, err := review.Reconcile(ctx, clearReview); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(backup, registryDigests(t, filepath.Join(m.Dir, "registry.db"))) ||
				!maps.Equal(backup, registryDigests(t, filepath.Join(review.Dir, "registry.db"))) {
				t.Fatal("rewrote the backup or the restored history")
			}
		})
	}
}
