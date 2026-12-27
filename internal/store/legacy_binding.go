package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// LegacyBTResolver checks the recorded target or the original default for a job without attempts.
type LegacyBTResolver func(*registry.DownloadAttempt) (string, error)

// v3 reserved an attempt and advanced attempt_no together before entering queued.
const beforeLegacySubmission = `j.attempt_no=0 AND j.finished_at IS NULL AND (
 (j.state IN ('requested','searching') AND j.resume_state IS NULL AND j.wait_reason IS NULL)
 OR (j.state='waiting' AND j.next_attempt_at IS NOT NULL AND (
     (j.resume_state='requested' AND j.wait_reason='capacity')
     OR (j.resume_state='searching' AND j.wait_reason IN ('capacity_candidate','episode_conflict')))))`

func (m Maintenance) checkUnboundJobs(ctx context.Context, dir string, manifest maintenanceManifest) error {
	if manifest.Operation != "restore" || manifest.Registry.Version != 3 || m.ResolveLegacyBT == nil {
		return fmt.Errorf("%w. No verified original downloader for unbound jobs", ErrMaintenance)
	}
	base, err := rules.ReadSnapshot(dir)
	if err != nil || base.Revision() != manifest.ConfigRevision {
		return errMaintenanceCopy
	}
	resolve, err := m.ResolveLegacyBT(base)
	if err != nil {
		return fmt.Errorf("%w. %w", ErrMaintenance, err)
	}
	db := sql.OpenDB(readOnlyRegistry{path: filepath.Join(dir, "registry.db")})
	defer db.Close()
	_, err = legacyBTRoutes(ctx, db, manifest.Registry.Version, resolve)
	return err
}

// FillLegacyBTRoutes is restricted to the unsealed target of this upgrade.
func (m Maintenance) FillLegacyBTRoutes(ctx context.Context, dir, migrationID string, resolve LegacyBTResolver) error {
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
		routes, err := legacyBTRoutes(ctx, tx, registrySchemaVersion, resolve)
		if err != nil {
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
	})
	return errors.Join(err, s.Close())
}

func legacyBTRoutes(ctx context.Context, db queryer, version int, resolve LegacyBTResolver) (map[int64]string, error) {
	unbound := ""
	if version >= 4 {
		unbound = "j.route='' AND "
	}
	rows, err := db.QueryContext(ctx, `SELECT j.id, a.id IS NOT NULL, coalesce(a.downloader_kind,''),
 coalesce(a.downloader_instance_id,''), a.save_path, a.category, coalesce(`+beforeLegacySubmission+`,0),
 (t.expected_save_path IS NOT NULL AND t.expected_save_path IS NOT a.save_path)
 OR (t.expected_category IS NOT NULL AND t.expected_category IS NOT a.category)
 FROM download_job j LEFT JOIN download_attempt a ON a.job_id=j.id
 LEFT JOIN download_torrent t ON t.downloader_kind=a.downloader_kind
 AND t.downloader_instance_id=a.downloader_instance_id AND t.infohash=a.external_id
 WHERE `+unbound+`(j.state NOT IN ('completed','failed','canceled') OR `+unsettledAttempt+`)
 ORDER BY j.id,a.generation`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	routes := map[int64]string{}
	for rows.Next() {
		var jobID int64
		var a registry.DownloadAttempt
		var attempted, unsent, conflict bool
		if err := rows.Scan(&jobID, &attempted, &a.DownloaderKind, &a.DownloaderInstanceID,
			&a.SavePath, &a.Category, &unsent, &conflict); err != nil {
			return nil, err
		}
		if conflict {
			return nil, fmt.Errorf("%w. Job %d has conflicting torrent and attempt targets", ErrMaintenance, jobID)
		}
		var target *registry.DownloadAttempt
		if attempted {
			target = &a
		} else if !unsent {
			return nil, fmt.Errorf("%w. Cannot prove that job %d was unsent", ErrMaintenance, jobID)
		}
		route, err := resolve(target)
		if err != nil {
			return nil, fmt.Errorf("%w. Job %d: %w", ErrMaintenance, jobID, err)
		}
		if prior, ok := routes[jobID]; route == "" || ok && prior != route {
			return nil, fmt.Errorf("%w. Job %d has no unique original downloader", ErrMaintenance, jobID)
		}
		routes[jobID] = route
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return routes, nil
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
	if err != nil || !info.IsDir() {
		return "", errMaintenanceCopy
	}
	rklog.WarnPermissions("maintenance", info.Mode())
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
