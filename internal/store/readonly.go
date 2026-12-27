package store

// OpenReadOnly validates the current registry format over a query-only connection.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"

	"modernc.org/sqlite"
)

// ErrSchemaIncompatible reports a schema unsupported by the requested operation.
var ErrSchemaIncompatible = errors.New("store: registry schema is not supported")

const upgradeInstructions = "Run rk db preflight, then use rk db maintenance to back up and upgrade an isolated copy"

// SchemaError names one missing piece of the schema.
type SchemaError struct {
	Table  string
	Column string // empty means the whole table is missing
}

// Error implements error.
func (e *SchemaError) Error() string {
	if e == nil {
		return ""
	}
	if e.Column == "" {
		return fmt.Sprintf("store: registry schema is incomplete: missing table %s", e.Table)
	}
	return fmt.Sprintf("store: registry schema is incomplete: missing column %s.%s", e.Table, e.Column)
}

// Unwrap lets callers use errors.Is(err, ErrSchemaIncompatible).
func (e *SchemaError) Unwrap() error { return ErrSchemaIncompatible }

// readSchema is the part of the schema the read-only preview
// reads. It is deliberately the actual query surface of `rk library reconcile`
// (title / episode / artifact / source / user_state), not the whole database:
// an unrelated missing column must not block a preview that never reads it, and
// a column this command does select must block it.
var readSchema = []struct {
	table   string
	columns []string
}{
	{"title", []string{
		"tmdb_id", "media_type", "name_zh", "name_en", "year", "origin",
		"genres", "keywords", "popularity", "state", "discovered_from",
		"discovered_at", "updated_at",
	}},
	// air_date is the on-demand basis of the variety-show date coordinate: the
	// read-only preview of `rk episode dates` reads it, and an old registry
	// missing this column must be reported as needing an explicit migration,
	// never silently patched inside a preview.
	{"episode", []string{"tmdb_id", "season", "episode", "name", "air_date", "runtime_minutes", "state"}},
	{"artifact", []string{
		"id", "tmdb_id", "season", "episode", "path", "kind", "written_at",
		"scanned", "verified_at", "task_id", "format", "bytes",
	}},
	{"source", []string{
		"id", "tmdb_id", "season", "episode", "kind", "quality", "locator",
		"alive", "priority", "checked_at",
	}},
	{"user_state", []string{"tmdb_id", "favorited", "watched_to", "last_seen"}},
	// Every preview that must know whether a coordinate is withdrawn
	// (withdraw preview, doctor, reconcile, migrate) reads this table. A missing
	// table is an old registry and is reported as "schema upgrade required"
	// instead of being read as "no markers".
	{"withdrawal", []string{
		"id", "tmdb_id", "media_type", "scope", "season", "episode", "intent_id",
		"note", "created_at", "updated_at", "restored_at",
	}},
}

// OpenReadOnly opens an existing registry without any write capability.
//
// It never creates the file, never applies pragmas that need a write, and never
// migrates. A missing file is an error (a preview must not conjure an empty
// registry); an older schema returns ErrSchemaIncompatible. Additional
// required tables are checked before the common preview schema.
func OpenReadOnly(path string, requiredTables ...string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("open read-only registry: path is empty")
	}
	if isMemoryPath(path) {
		return nil, errors.New("open read-only registry: an in-memory database has no read-only view")
	}
	absolute, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("open read-only registry %q: %w", path, err)
	}
	absolute, err = filepath.Abs(absolute)
	if err != nil {
		return nil, fmt.Errorf("open read-only registry %q: %w", path, err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return nil, fmt.Errorf("open read-only registry %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("open read-only registry %q: expected a regular file", path)
	}
	rklog.WarnDocumentPermissions("registry", info.Mode())
	db := sql.OpenDB(readOnlyRegistry{path: absolute})
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	if err := s.verifyReadSchema(requiredTables); err != nil {
		_ = db.Close()
		if errors.Is(err, ErrSchemaIncompatible) {
			return nil, fmt.Errorf("open read-only registry %q: %w. Read-only preview cannot migrate the registry. %s", path, err, upgradeInstructions)
		}
		return nil, fmt.Errorf("open read-only registry %q: %w", path, err)
	}
	return s, nil
}

type readOnlyRegistry struct {
	path        string
	versionOnly bool
}

var registrySQLiteDriver = &sqlite.Driver{}

func (r readOnlyRegistry) Driver() driver.Driver { return registrySQLiteDriver }

func (r readOnlyRegistry) Connect(context.Context) (driver.Conn, error) {
	source, err := lockReadOnlySource(r.path)
	if err != nil {
		return nil, err
	}
	wal, err := source.isWAL()
	if err != nil {
		_ = source.close()
		return nil, err
	}
	var conn sqliteConnection
	var snapshot *registrySnapshot
	if wal {
		conn, snapshot, err = openReadOnlyWAL(r.path, source, r.versionOnly)
	} else {
		conn, err = openSQLiteConnection(readOnlySQLiteURI(r.path, false))
	}
	if err != nil {
		if snapshot != nil {
			_ = snapshot.release()
		}
		_ = source.close()
		return nil, err
	}
	return &readOnlyConnection{sqliteConnection: conn, path: r.path, source: source, snapshot: snapshot}, nil
}

type sqliteConnection interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.Pinger
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
}

type readOnlyConnection struct {
	sqliteConnection
	path     string
	source   *readOnlySource
	snapshot *registrySnapshot
}

func (c *readOnlyConnection) ResetSession(ctx context.Context) error {
	if c.snapshot != nil {
		// A writer may create the sidecars or commit to a previously empty WAL.
		// Reconnect to read the live WAL or the new checkpoint.
		wal, shm, err := walSidecars(c.path)
		if err != nil || !unchangedSidecar(c.snapshot.wal, wal) || !unchangedSidecar(c.snapshot.shm, shm) {
			return driver.ErrBadConn
		}
	}
	return c.sqliteConnection.ResetSession(ctx)
}

func (c *readOnlyConnection) Close() error {
	connErr := c.sqliteConnection.Close()
	if c.snapshot != nil {
		connErr = errors.Join(connErr, c.snapshot.release())
	}
	return errors.Join(connErr, c.source.close())
}

func readOnlySQLiteURI(path string, liveWAL bool) string {
	query := "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)&_pragma=temp_store(2)"
	if liveWAL {
		query += "&readonly_shm=1"
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query}
	return uri.String()
}

func openSQLiteConnection(dsn string) (sqliteConnection, error) {
	conn, err := registrySQLiteDriver.Open(dsn)
	if err != nil {
		return nil, err
	}
	return conn.(sqliteConnection), nil
}

var extraReadColumns = map[string][]string{
	"download_job":     {"authorization", "upgrade_from"},
	"download_attempt": {"submit_count", "stall_since", "last_downloaded"},
	"library_ingest":   {"staged_bytes", "format", "cleaned_at", "scan_notified_at"},
}

// verifyReadSchema checks readSchema without changing anything.
func (s *Store) verifyReadSchema(requiredTables []string) error {
	ctx := context.Background()
	db := s.db
	tables, err := existingTables(ctx, db)
	if err != nil {
		return err
	}
	for _, table := range requiredTables {
		if _, ok := tables[table]; !ok {
			return &SchemaError{Table: table}
		}
	}
	for _, want := range readSchema {
		if _, ok := tables[want.table]; !ok {
			return &SchemaError{Table: want.table}
		}
		if err := verifyReadColumns(ctx, db, want.table, want.columns); err != nil {
			return err
		}
	}
	version, err := checkedSchemaVersion(ctx, db)
	if err != nil {
		return err
	}
	s.legacyDownload = version < 4
	for _, table := range requiredTables {
		if columns := extraReadColumns[table]; len(columns) > 0 {
			if err := verifyReadColumns(ctx, db, table, columns); err != nil {
				return err
			}
		}
	}
	return nil
}

func existingTables(ctx context.Context, db *sql.DB) (map[string]struct{}, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, fmt.Errorf("read registry schema: %w", err)
	}
	defer rows.Close()
	tables := make(map[string]struct{})
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("read registry schema: %w", err)
		}
		tables[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read registry schema: %w", err)
	}
	return tables, nil
}

func verifyReadColumns(ctx context.Context, db *sql.DB, table string, required []string) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return fmt.Errorf("read columns of %s: %w", table, err)
	}
	defer rows.Close()
	columns := make(map[string]struct{})
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("read columns of %s: %w", table, err)
		}
		columns[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read columns of %s: %w", table, err)
	}
	for _, name := range required {
		if _, ok := columns[name]; !ok {
			return &SchemaError{Table: table, Column: name}
		}
	}
	return nil
}
