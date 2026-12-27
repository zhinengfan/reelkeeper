package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func backupMaintenanceDB(ctx context.Context, dir, target string) error {
	db := sql.OpenDB(readOnlyRegistry{path: filepath.Join(dir, "registry.db")})
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	path := filepath.Join(target, "registry.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	return errors.Join(backupSQLite(ctx, conn, path), file.Sync(), file.Close())
}

func backupSQLite(ctx context.Context, conn *sql.Conn, path string) error {
	dst := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=journal_mode(OFF)&_pragma=temp_store(2)"}
	return conn.Raw(func(driver any) error {
		if ro, ok := driver.(*readOnlyConnection); ok {
			driver = ro.sqliteConnection
		}
		b, err := driver.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(dst.String())
		if err != nil {
			return err
		}
		// Keep the read transaction pinned but let shutdown interrupt large copies.
		for more := true; more && err == nil; {
			if err = ctx.Err(); err != nil {
				break
			}
			more, err = b.Step(256)
		}
		return errors.Join(err, b.Finish())
	})
}

func (backup maintenanceManifest) upgradeMaintenanceDB(ctx context.Context, backupDir, dir string) error {
	path, err := backup.stagedRegistryPath(backupDir, dir)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dataSourceName(path)+"&mode=rw")
	if err != nil {
		return err
	}
	s := Store{db: db, path: "registry.db"}
	return errors.Join(s.installSchema(ctx, backup.Registry.Version), s.Close())
}

type maintenanceSnapshot struct {
	registry Preflight
	revision string
	sources  *config.Sources
}

func inspectMaintenance(ctx context.Context, dir, mediaRoot, original string, files map[string]string) (maintenanceSnapshot, error) {
	var snap maintenanceSnapshot
	path := filepath.Join(dir, "registry.db")
	db := sql.OpenDB(readOnlyRegistry{path: path})
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := integrityCheck(ctx, db); err != nil {
		return snap, err
	}
	r, err := inspectUpgrade(ctx, db, mediaRoot)
	if err != nil {
		return snap, err
	}
	if r.OutsideRoot > 0 {
		return snap, errMaintenanceRoot
	}
	for _, name := range rules.DocumentNames {
		info, err := os.Lstat(filepath.Join(dir, name))
		if !errors.Is(err, os.ErrNotExist) && (err != nil || !info.Mode().IsRegular()) {
			return snap, errMaintenanceCopy
		}
	}
	documents, err := rules.ReadSnapshot(dir)
	if err != nil {
		return snap, err
	}
	sources, err := config.ParseSources(documents.Files[rules.SourcesFile])
	if err != nil {
		return snap, errors.New("cannot read sources.yaml for recovery")
	}
	if root := strings.TrimSpace(sources.FNTv.MediaRoot); root != "" && filepath.Clean(root) != mediaRoot {
		return snap, errMaintenanceRoot
	}
	var broken bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)
 OR EXISTS(SELECT 1 FROM download_attempt a LEFT JOIN download_job j ON j.id=a.job_id WHERE j.id IS NULL)
 OR EXISTS(SELECT 1 FROM download_attempt_episode e LEFT JOIN download_attempt a ON a.id=e.attempt_id WHERE a.id IS NULL)
 OR EXISTS(SELECT 1 FROM library_ingest i LEFT JOIN download_attempt a ON a.id=i.attempt_id WHERE a.id IS NULL)`).Scan(&broken); err != nil {
		return snap, err
	}
	if broken {
		return snap, errors.New("registry contains orphaned attempts or file bindings")
	}
	if r.Version >= 3 {
		var triggers int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND tbl_name='download_job'
 AND name IN ('download_job_grant','download_job_grant_immutable') AND instr(?,sql || ';')>0`, downloadV3).Scan(&triggers); err != nil || triggers != 2 {
			return snap, errors.New("registry authorization triggers are missing or changed")
		}
	}
	if err := verifyPayloadRefs(ctx, db, r.Version, original, files); err != nil {
		return snap, err
	}
	return maintenanceSnapshot{registry: r, revision: documents.Revision(), sources: sources}, nil
}

func verifyPayloadRefs(ctx context.Context, db *sql.DB, version int, original string, files map[string]string) error {
	query := `SELECT payload_ref,payload_sha256 FROM download_attempt WHERE coalesce(payload_ref,'')!='' OR coalesce(payload_sha256,'')!=''`
	if version >= 4 {
		query += ` UNION SELECT receipt_ref,receipt_sha256 FROM download_delivery WHERE receipt_ref!='' OR receipt_sha256!=''`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ref, sum string
		if err := rows.Scan(&ref, &sum); err != nil {
			return err
		}
		name := sum + ".payload"
		if !deliveryDigest(sum) || (ref != name && ref != filepath.Join(original, "downloads", "private", name)) {
			return errors.New("invalid private payload reference")
		}
		if files != nil && files[filepath.Join("downloads", "private", name)] != sum {
			return errors.New("missing or changed private payload")
		}
	}
	return rows.Err()
}

// Only empty routes may change. Take the original column set from the backup.
func confirmUpgrade(ctx context.Context, backup, target, migrationID string, originalVersion int, snap maintenanceSnapshot) error {
	if snap.registry.Version != registrySchemaVersion {
		return ErrSchemaIncompatible
	}
	manifest, err := upgradeBackup(backup, migrationID)
	if err != nil {
		return err
	}
	s, err := manifest.openStagedUpgrade(ctx, backup, target)
	if err != nil {
		return err
	}
	defer s.Close()
	s.db.SetMaxOpenConns(1)
	uri := readOnlySQLiteURI(filepath.Join(backup, "registry.db"), false) + "&immutable=1"
	if _, err := s.db.ExecContext(ctx, "ATTACH DATABASE ? AS original", uri); err != nil {
		return err
	}
	tables := []string{"title", "artifact", "download_job", "download_attempt", "download_attempt_episode", "download_torrent", "library_ingest"}
	if originalVersion >= 4 {
		tables = append(tables, "download_delivery", "local_save_intent", "favorite_sync", "favorite_member", "artifact_retention")
	}
	for _, table := range tables {
		var columns string
		if err := s.db.QueryRowContext(ctx, `SELECT group_concat('"' || replace(name,'"','""') || '"',',')
 FROM pragma_table_info(?, 'original') WHERE name!='route'`, table).Scan(&columns); err != nil {
			return err
		}
		query := fmt.Sprintf(`SELECT (SELECT count(*) FROM original.%[1]s) != (SELECT count(*) FROM main.%[1]s)
 OR EXISTS(SELECT %[2]s FROM original.%[1]s EXCEPT SELECT %[2]s FROM main.%[1]s)`, table, columns)
		if originalVersion >= 4 && table == "download_job" {
			query += ` OR EXISTS(SELECT id,route FROM original.download_job WHERE route!=''
 EXCEPT SELECT id,route FROM main.download_job)`
		}
		var changed bool
		if err := s.db.QueryRowContext(ctx, query).Scan(&changed); err != nil {
			return err
		}
		if changed {
			return fmt.Errorf("%s history changed during upgrade", table)
		}
	}
	return s.AppendEvent(ctx, "db.maintenance.upgraded", map[string]string{"migration_id": migrationID, "config_revision": snap.revision})
}
