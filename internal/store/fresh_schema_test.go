package store_test

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

var saveDownloadTables = []string{
	"local_save_intent",
	"local_save_exclusion",
	"download_job",
	"download_attempt",
	"download_torrent",
	"download_attempt_episode",
	"library_ingest",
}

var legacyTables = []string{
	"title",
	"episode",
	"source",
	"artifact",
	"withdrawal",
	"user_state",
	"decision_queue",
	"event",
	"alias",
	"correction_stat",
}

const preProvenanceArtifactDDL = `
CREATE TABLE artifact (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  tmdb_id     INTEGER, season INTEGER, episode INTEGER,
  path        TEXT,
  kind        TEXT,
  written_at  INTEGER,
  scanned     INTEGER DEFAULT 0,
  verified_at INTEGER,
  UNIQUE(path)
)`

func artifactHasColumn(t *testing.T, db *sql.DB, column string) bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info('artifact')`)
	if err != nil {
		t.Fatalf("inspect artifact columns: %v", err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan artifact column: %v", err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read artifact columns: %v", err)
	}
	return found
}

func TestFreshDatabaseCreatesSaveDownloadTablesEmpty(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw handle: %v", err)
	}
	defer raw.Close()

	for _, table := range saveDownloadTables {
		if got := countRowsIn(t, raw, table); got != 0 {
			t.Errorf("new table %s = %d rows, want 0", table, got)
		}
	}
	for _, index := range []string{
		"ux_local_save_intent_active", "ux_local_save_exclusion_active",
		"ux_download_job_active", "ux_download_attempt_generation",
		"ux_download_torrent_identity", "ux_library_ingest_open",
	} {
		var n int64
		if err := raw.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`,
			index).Scan(&n); err != nil || n == 0 {
			t.Errorf("index %s missing after Open (n=%d err=%v)", index, n, err)
		}
	}
	for _, column := range []string{"task_id", "format", "bytes"} {
		if !artifactHasColumn(t, raw, column) {
			t.Errorf("artifact.%s missing on a fresh database", column)
		}
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(8801, "title", nil, nil)); err != nil {
		t.Fatalf("CreateSaveIntent: %v", err)
	}
}

func countRowsIn(t *testing.T, db *sql.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}
