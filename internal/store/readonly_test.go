package store

// The preview must open the registry without any write
// capability and without migrating it.

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestOpenReadOnlyReadsCurrentSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	writable, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	title := "/media/tv/剧 (2020)/剧 S01E01.strm"
	kind := "strm"
	artifact := registryArtifactForReadTest(title, kind)
	if err := writable.WriteArtifact(ctx, &artifact); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}
	if err := writable.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	readOnly, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer readOnly.Close()
	artifacts, err := readOnly.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("ListArtifacts = %d (err=%v), want 1", len(artifacts), err)
	}
	if _, err := readOnly.AuditEpisodes(ctx, 0); err != nil {
		t.Fatalf("AuditEpisodes: %v", err)
	}
	// The connection has no write capability at all.
	if _, err := readOnly.DeleteArtifactChecked(ctx, artifacts[0]); err == nil {
		t.Fatal("read-only store accepted a DELETE")
	}
	if err := readOnly.WriteArtifact(ctx, &artifact); err == nil {
		t.Fatal("read-only store accepted an INSERT")
	}
}

func TestOpenReadOnlyReportsOldSchemaWithoutMigrating(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	writable, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Simulate a registry written by a build that predates artifact.verified_at.
	if _, err := writable.db.Exec(`ALTER TABLE artifact DROP COLUMN verified_at`); err != nil {
		t.Fatalf("drop column: %v", err)
	}
	if err := writable.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	_, err = OpenReadOnly(path)
	if !errors.Is(err, ErrSchemaIncompatible) {
		t.Fatalf("OpenReadOnly error = %v, want ErrSchemaIncompatible", err)
	}
	var upgrade *SchemaError
	if !errors.As(err, &upgrade) || upgrade.Table != "artifact" || upgrade.Column != "verified_at" {
		t.Fatalf("schema error = %+v, want artifact.verified_at", upgrade)
	}
	if !strings.Contains(err.Error(), "Read-only preview") {
		t.Fatalf("error text does not explain the read-only preview: %v", err)
	}

	// The failed preview must not have migrated the file: the column is still
	// gone when checked through a plain read-only connection.
	db, err := sql.Open("sqlite", path+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw ro: %v", err)
	}
	defer db.Close()
	hasColumn := false
	rows, err := db.Query(`PRAGMA table_info("artifact")`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name       string
			ctype      string
			notNull    int
			defaultV   any
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &defaultV, &primaryKey); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		if name == "verified_at" {
			hasColumn = true
		}
	}
	if hasColumn {
		t.Fatal("OpenReadOnly migrated artifact.verified_at into the file")
	}
}

func registryArtifactForReadTest(path, kind string) registry.Artifact {
	tmdb, season, episode, written := int64(1), 1, 1, int64(1)
	return registry.Artifact{
		TMDBID: &tmdb, Season: &season, Episode: &episode,
		Path: &path, Kind: &kind, WrittenAt: &written,
	}
}

func TestOpenReadOnlyRequiresExistingFile(t *testing.T) {
	if _, err := OpenReadOnly(filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("OpenReadOnly created or accepted a missing registry")
	}
}

func TestReadOnlyPreviewRequiresMigratedColumns(t *testing.T) {
	for _, tc := range []struct {
		table, column string
		extra         bool
	}{
		{"episode", "runtime_minutes", false},
		{"artifact", "format", false},
		{"artifact", "bytes", false},
		{"artifact", "task_id", false},
		{"download_job", "authorization", true},
		{"download_attempt", "submit_count", true},
		{"download_attempt", "stall_since", true},
		{"download_attempt", "last_downloaded", true},
		{"library_ingest", "staged_bytes", true},
		{"library_ingest", "format", true},
		{"library_ingest", "cleaned_at", true},
		{"library_ingest", "scan_notified_at", true},
	} {
		t.Run(tc.table+"."+tc.column, func(t *testing.T) {
			st := openEpisodeStore(t)
			if _, err := st.db.Exec("ALTER TABLE " + tc.table + " RENAME COLUMN " + tc.column + " TO legacy_column"); err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			var extra []string
			if tc.extra {
				common, err := OpenReadOnly(st.path)
				if err != nil {
					t.Fatalf("unrelated table blocked preview: %v", err)
				}
				common.Close()
				extra = []string{tc.table}
			}
			ro, err := OpenReadOnly(st.path, extra...)
			if ro != nil {
				ro.Close()
			}
			var upgrade *SchemaError
			if !errors.As(err, &upgrade) || upgrade.Table != tc.table || upgrade.Column != tc.column {
				t.Errorf("open returned %v; want schema upgrade for %s.%s", err, tc.table, tc.column)
			}
		})
	}
}

func TestRegistryFilenameRoundTrip(t *testing.T) {
	for _, filename := range []string{"archive?2026.db", "archive-mode=memory.db"} {
		t.Run(filename, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), filename)
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.AppendEvent(context.Background(), "fixture", nil); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			ro, err := OpenReadOnly(path)
			if err != nil {
				t.Fatal(err)
			}
			defer ro.Close()
			got, err := ro.CountEventsByTopic(context.Background(), "fixture")
			if err != nil || got != 1 {
				t.Fatalf("events = %d, %v; want 1", got, err)
			}
		})
	}
}
