// Package store is the SQLite persistence layer for the ReelKeeper registry.
//
// The tables are defined in schema.go and rows are read and
// written through the structs of internal/registry, so that the contract layer
// stays the single definition of the data model. correction_stat records how
// often each corrections.yaml pattern actually hit (the rules stay in YAML).
// The store enforces technical invariants only: uniqueness, required columns
// and the transitions accepted by registry.ValidTransition. It never decides
// whether a transition *should* happen — that is the rules engine's job.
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
	"time"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Store is a handle on one registry database.
type Store struct {
	db             *sql.DB
	path           string
	favorites      favoriteSession
	legacyDownload bool
}

// InitializationTimeout is the time allowed for a writer to initialize a registry.
const InitializationTimeout = 30 * time.Second

// Open initializes an empty registry or opens a current one for writing.
func Open(path string) (*Store, error) {
	ctx, cancel := context.WithTimeout(context.Background(), InitializationTimeout)
	defer cancel()
	if err := checkWritableRegistry(ctx, path, true); err != nil {
		return nil, err
	}
	return openWriter(ctx, path, true)
}

// OpenExisting requires an existing, current registry after read-only preflight.
func OpenExisting(ctx context.Context, path string) (*Store, error) {
	if err := checkWritableRegistry(ctx, path, true); err != nil {
		return nil, err
	}
	return openWriter(ctx, path, false)
}

func openWriter(ctx context.Context, path string, create bool) (*Store, error) {
	dsn := dataSourceName(path)
	if !create {
		dsn += "&mode=rw"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", path, err)
	}
	if isMemoryPath(path) {
		// Every pooled connection to :memory: would be a separate database.
		db.SetMaxOpenConns(1)
	}

	s := &Store{db: db, path: path}
	if err := s.prepareWriter(ctx, create); err != nil {
		db.Close()
		return nil, fmt.Errorf("open store %q: %w", path, err)
	}
	return s, nil
}

// Even a PRAGMA user_version on a writable connection can create WAL sidecars
// or checkpoint an outstanding commit on close.
func checkVersionBeforeWrite(ctx context.Context, path string) error {
	ready, err := RegistryInitialized(ctx, path)
	if err == os.ErrNotExist {
		return nil
	}
	if err == nil && !ready && filepath.Base(path) == "registry.db" {
		return checkRegistryHistory(filepath.Dir(path))
	}
	return err
}

// RegistryInitialized checks for a committed schema without creating a database.
// An empty file or SQLite header is not enough for the first scheduled backup.
func RegistryInitialized(ctx context.Context, path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, os.ErrNotExist
	}
	if err != nil || info.Size() == 0 {
		return false, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	db := sql.OpenDB(readOnlyRegistry{path: absolute, versionOnly: true})
	defer db.Close()
	version, err := writableVersion(ctx, db)
	return version != 0, err
}

var errWrongVersion = fmt.Errorf("%w for writes", ErrSchemaIncompatible)

func writableVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	if version == 0 {
		// Another opener may have initialized the file since the first read.
		// Check the version and presence of objects in the same snapshot.
		var occupied bool
		if err := db.QueryRowContext(ctx, "SELECT user_version, EXISTS(SELECT 1 FROM sqlite_schema) FROM pragma_user_version").Scan(&version, &occupied); err != nil {
			return 0, err
		}
		if version == 0 && occupied {
			return 0, ErrSchemaIncompatible
		}
	}
	if version > 0 && version < registrySchemaVersion {
		return 0, fmt.Errorf("%w (v%d). %s", errWrongVersion, version, upgradeInstructions)
	}
	if version != 0 && version != registrySchemaVersion {
		return 0, fmt.Errorf("%w (v%d). Use the matching program version", errWrongVersion, version)
	}
	return version, nil
}

func (s *Store) prepareWriter(ctx context.Context, create bool) error {
	version, err := writableVersion(ctx, s.db)
	if err != nil {
		return err
	}
	if version == 0 && !create {
		return ErrSchemaIncompatible
	}
	if err := enableWAL(ctx, s.db); err != nil {
		return fmt.Errorf("enable WAL: %w", err)
	}
	if version == 0 {
		return s.installSchema(ctx, 0)
	}
	return nil
}

// IsBusy identifies write contention, including wrapped SQLite extended busy errors.
func IsBusy(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_BUSY
}

// WAL persists in the file. Switching modes can return SQLITE_BUSY without
// invoking the busy handler when two first openers upgrade their locks.
func enableWAL(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL")
		if !IsBusy(err) || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close store %q: %w", s.path, err)
	}
	return nil
}

const registrySchemaVersion = 4

const downloadV3 = `CREATE TRIGGER download_job_grant BEFORE INSERT ON download_job
WHEN NOT ((NEW.authorization='manual' AND NEW.intent_id IS NULL AND NEW.intent_revision IS NULL)
       OR (NEW.authorization='intent' AND NEW.intent_id IS NOT NULL AND NEW.intent_revision IS NOT NULL))
BEGIN SELECT RAISE(ABORT, 'invalid download authorization'); END;
CREATE TRIGGER download_job_grant_immutable BEFORE UPDATE ON download_job
WHEN OLD.authorization IS NOT NEW.authorization OR OLD.intent_id IS NOT NEW.intent_id
  OR OLD.intent_revision IS NOT NEW.intent_revision OR OLD.upgrade_from IS NOT NEW.upgrade_from
BEGIN SELECT RAISE(ABORT, 'immutable download authorization'); END;`

const addUpgradeFrom = `ALTER TABLE download_job ADD COLUMN upgrade_from INTEGER`

var downloadV2 = []string{
	addUpgradeFrom,
	`ALTER TABLE download_attempt_episode ADD COLUMN measured_quality TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE download_torrent ADD COLUMN selection_state TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE download_torrent ADD COLUMN selection_hash TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE download_search_detail (event_id INTEGER PRIMARY KEY REFERENCES event(id), payload TEXT NOT NULL)`,
	`CREATE INDEX ix_download_decision ON event (topic, id) WHERE topic GLOB 'download.decision.*'`,
}

// CheckSchema verifies the registry format on callers' auxiliary connections.
func CheckSchema(ctx context.Context, db *sql.DB) error {
	_, err := checkedSchemaVersion(ctx, db)
	return err
}

func checkedSchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	if version < 2 || version > registrySchemaVersion {
		return 0, ErrSchemaIncompatible
	}
	return version, nil
}

func (s *Store) installSchema(ctx context.Context, from int) error {
	var version int
	if err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version == registrySchemaVersion && (from == 0 || from == version) {
			return nil
		}
		if version != from {
			return ErrSchemaIncompatible
		}
		switch version {
		case 0:
			var objects int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&objects); err != nil {
				return err
			}
			if objects != 0 {
				return ErrSchemaIncompatible
			}
			for _, schema := range schemaStatements {
				if _, err := tx.ExecContext(ctx, schema.statement); err != nil {
					return fmt.Errorf("initialize registry %s: %w", schema.table, err)
				}
			}
		case 1:
			if _, err := tx.ExecContext(ctx, `SELECT j.authorization, a.submission_state, t.infohash,
				e.source_file_index, i.staged_sha256 FROM download_job j, download_attempt a,
				download_torrent t, download_attempt_episode e, library_ingest i LIMIT 0`); err != nil {
				return fmt.Errorf("unrecognized v1 download tables: %w", ErrSchemaIncompatible)
			}
		case 2, 3:
		default:
			return ErrSchemaIncompatible
		}
		if version < 2 {
			for _, stmt := range downloadV2 {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("upgrade download records: %w", err)
				}
			}
		}
		if version == 1 || version == 2 {
			if err := rebuildDownloadJobs(ctx, tx); err != nil {
				return fmt.Errorf("upgrade download jobs: %w", err)
			}
		}
		if version < 3 {
			if _, err := tx.ExecContext(ctx, downloadV3); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, downloadV4); err != nil {
			return fmt.Errorf("upgrade download bindings: %w", err)
		}
		if err := migrateFavorites(ctx, tx); err != nil {
			return fmt.Errorf("upgrade favorites: %w", err)
		}
		if err := migrateQualityV4(ctx, tx); err != nil {
			return fmt.Errorf("upgrade download quality: %w", err)
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", registrySchemaVersion))
		return err
	}); err != nil {
		return err
	}
	if version == registrySchemaVersion {
		return nil
	}
	// Minimal observability: schema initialization is the one-time fact
	// every registry rests on, so one structured line records that it happened,
	// where, and at which version. An already-current database stays silent —
	// reopening is not an event.
	rklog.Default().Info("store.schema_initialized", map[string]any{
		"path":    s.path,
		"version": registrySchemaVersion,
		"objects": len(schemaStatements),
	})
	return nil
}

func rebuildDownloadJobs(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `ALTER TABLE download_job RENAME TO download_job_v2`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, createDownloadJob+";"+addUpgradeFrom); err != nil {
		return err
	}
	// SQLite rewrites references on rename. Reject dependencies and unknown
	// columns before copying by position or dropping the old table.
	var incompatible bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT cid, name, type, "notnull", pk, hidden FROM pragma_table_xinfo('download_job_v2')
  EXCEPT
  SELECT cid, name, type, "notnull", pk, hidden FROM pragma_table_xinfo('download_job')
) OR EXISTS (
  SELECT 1 FROM pragma_foreign_key_list('download_job_v2')
) OR EXISTS (
  SELECT 1 FROM sqlite_schema WHERE name != 'download_job_v2'
    AND (tbl_name = 'download_job_v2' OR instr(lower(sql), 'download_job_v2') > 0)
    AND NOT (type='index' AND name IN ('ux_download_job_active','ix_download_job_state_next','ix_download_job_tmdb'))
)`).Scan(&incompatible); err != nil {
		return err
	}
	if incompatible {
		return ErrSchemaIncompatible
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO sqlite_sequence(name, seq) SELECT 'download_job', seq FROM sqlite_sequence WHERE name='download_job_v2';
INSERT INTO download_job SELECT * FROM download_job_v2;
DROP TABLE download_job_v2;`); err != nil {
		return err
	}
	for _, schema := range schemaStatements {
		switch schema.table {
		case "ux_download_job_active", "ix_download_job_state_next", "ix_download_job_tmdb":
			if _, err := tx.ExecContext(ctx, schema.statement); err != nil {
				return err
			}
		}
	}
	return nil
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// withTx runs fn inside a transaction and commits it when fn returns nil. The
// connection is opened with _txlock=immediate, so BEGIN already holds the
// write lock: a read-modify-write inside fn cannot lose a race with another
// writer (under WAL that would otherwise surface as SQLITE_BUSY_SNAPSHOT).
func (s *Store) withTx(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() // No-op after a successful Commit.

	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// dataSourceName turns a filesystem path into the DSN understood by
// modernc.org/sqlite. The _pragma entries are applied on every new connection
// and _txlock=immediate makes BEGIN take the write lock up front.
func dataSourceName(path string) string {
	name, _, _ := strings.Cut(path, "?")
	if name != ":memory:" && !strings.HasPrefix(path, "file:") {
		filename := url.URL{Path: filepath.ToSlash(path)}
		path = "file:" + filename.EscapedPath()
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator +
		"_txlock=immediate" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=foreign_keys(1)" +
		"&_pragma=synchronous(NORMAL)"
}

// isMemoryPath reports whether path names an in-memory database.
func isMemoryPath(path string) bool {
	name, query, _ := strings.Cut(path, "?")
	if name == ":memory:" {
		return true
	}
	if !strings.HasPrefix(name, "file:") {
		return false
	}
	parameters, _ := url.ParseQuery(query)
	return name == "file::memory:" || parameters.Get("mode") == "memory"
}

// normalizeLimit maps the "no limit" convention of this package (limit <= 0)
// onto SQLite's LIMIT -1, which means unlimited.
func normalizeLimit(limit int) int {
	if limit <= 0 {
		return -1
	}
	return limit
}
