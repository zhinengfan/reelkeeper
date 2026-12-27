package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// FillLegacyBTRoutes is restricted to the unsealed target of this upgrade.
// resolve receives only the recorded target fields, or nil for a job without attempts.
func (m Maintenance) FillLegacyBTRoutes(ctx context.Context, dir, migrationID string, resolve func(*registry.DownloadAttempt) (string, error)) error {
	if migrationID != m.MigrationID {
		return errMaintenanceCopy
	}
	backup, err := upgradeBackup(m.Dir, migrationID)
	if err != nil {
		return err
	}
	if err := m.matchTarget(backup); err != nil {
		return err
	}
	expected, err := os.Lstat(m.Target)
	if err != nil || !expected.IsDir() {
		return errMaintenanceCopy
	}
	actual, err := os.Lstat(dir)
	if err != nil || !os.SameFile(expected, actual) {
		return errMaintenanceCopy
	}
	s, err := backup.openStagedUpgrade(ctx, m.Dir, dir)
	if err != nil {
		return err
	}
	err = s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return fillLegacyBTRoutes(ctx, tx, resolve)
	})
	return errors.Join(err, s.Close())
}

func fillLegacyBTRoutes(ctx context.Context, tx *sql.Tx, resolve func(*registry.DownloadAttempt) (string, error)) error {
	rows, err := tx.QueryContext(ctx, `SELECT j.id, a.id IS NOT NULL, coalesce(a.downloader_kind,''),
 coalesce(a.downloader_instance_id,''), a.save_path, a.category,
 (t.expected_save_path IS NOT NULL AND t.expected_save_path IS NOT a.save_path)
 OR (t.expected_category IS NOT NULL AND t.expected_category IS NOT a.category)
 FROM download_job j LEFT JOIN download_attempt a ON a.job_id=j.id
 LEFT JOIN download_torrent t ON t.downloader_kind=a.downloader_kind
 AND t.downloader_instance_id=a.downloader_instance_id AND t.infohash=a.external_id
 WHERE j.route='' AND (j.state NOT IN ('completed','failed','canceled') OR `+unsettledAttempt+`)
 ORDER BY j.id,a.generation`)
	if err != nil {
		return err
	}
	defer rows.Close()
	routes := map[int64]string{}
	for rows.Next() {
		var jobID int64
		var a registry.DownloadAttempt
		var attempted, conflict bool
		if err := rows.Scan(&jobID, &attempted, &a.DownloaderKind, &a.DownloaderInstanceID,
			&a.SavePath, &a.Category, &conflict); err != nil {
			return err
		}
		if conflict {
			return fmt.Errorf("%w. Job %d has conflicting torrent and attempt targets", ErrMaintenance, jobID)
		}
		var target *registry.DownloadAttempt
		if attempted {
			target = &a
		}
		route, err := resolve(target)
		if err != nil {
			return fmt.Errorf("%w. Job %d: %w", ErrMaintenance, jobID, err)
		}
		if prior, ok := routes[jobID]; route == "" || ok && prior != route {
			return fmt.Errorf("%w. Job %d has no unique original downloader", ErrMaintenance, jobID)
		}
		routes[jobID] = route
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, route := range routes {
		result, err := tx.ExecContext(ctx, "UPDATE download_job SET route=? WHERE id=? AND route=''", route, id)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errMaintenanceCopy
		}
	}
	return nil
}

func upgradeBackup(dir, migrationID string) (maintenanceManifest, error) {
	var backup maintenanceManifest
	raw, err := readManifest(dir)
	if err != nil || json.Unmarshal(raw, &backup) != nil || backup.Operation != "backup" ||
		backup.MigrationID != migrationID || backup.Digest != migrationID || backup.digest() != migrationID {
		return maintenanceManifest{}, errMaintenanceCopy
	}
	return backup, nil
}

func (backup maintenanceManifest) stagedRegistryPath(backupDir, dir string) (string, error) {
	dir, err := maintenanceSource(dir, true)
	if err != nil {
		return "", err
	}
	control := filepath.Join(dir, maintenanceDir)
	info, err := os.Lstat(control)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return "", errMaintenanceCopy
	}
	entries, err := os.ReadDir(control)
	if err != nil || len(entries) != 0 {
		return "", errMaintenanceCopy
	}
	path := filepath.Join(dir, "registry.db")
	saved, err := os.Lstat(filepath.Join(backupDir, "registry.db"))
	if err != nil {
		return "", errMaintenanceCopy
	}
	staged, err := os.Lstat(path)
	if err != nil || os.SameFile(saved, staged) {
		return "", errMaintenanceCopy
	}
	// The original volume may be offline, but its database must never
	// become writable through a hard link in the staged directory.
	original, err := os.Stat(filepath.Join(backup.OriginalDir, "registry.db"))
	if !errors.Is(err, os.ErrNotExist) && (err != nil || os.SameFile(original, staged)) {
		return "", errMaintenanceCopy
	}
	return path, nil
}

func (backup maintenanceManifest) openStagedUpgrade(ctx context.Context, backupDir, dir string) (*Store, error) {
	path, err := backup.stagedRegistryPath(backupDir, dir)
	if err != nil {
		return nil, err
	}
	return openWriter(ctx, path, false)
}
