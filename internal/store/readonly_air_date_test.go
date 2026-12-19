package store

// Read-only open regressions around the air_date coordinate (`store.OpenReadOnly`,
// implemented in internal/store/readonly.go; the `rk episode dates` preview
// reuses it). The preview cases themselves live in readonly_test.go; this file
// only adds the date-column boundaries and does not duplicate them. Three
// points are pinned: a read-only open reads the current schema (including
// episode.air_date); an old registry (missing air_date) opened read-only reports
// ErrSchemaIncompatible and changes **not a single byte**; a missing file does
// not create a database. The library preview cases (DeleteArtifactChecked etc.)
// live elsewhere and are not duplicated here.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// seedRegistryWithAirDate opens a writable registry, writes one dated episode and
// one title, then closes it.
func seedRegistryWithAirDate(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	name, year := "脱敏综艺甲", 2015
	state := registry.StateAvailable
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID: 5092, MediaType: "tv", NameZH: &name, Year: &year, State: state,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	episodeState := registry.State(EpisodeStateDiscovered)
	airDate := "20151010"
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 5092, Season: 1, Episode: 449, AirDate: &airDate, State: &episodeState,
	}); err != nil {
		t.Fatalf("UpsertEpisode: %v", err)
	}
}

// TestOpenReadOnlyReadsAirDate: the preview path can read the coordinate.
func TestOpenReadOnlyReadsAirDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	seedRegistryWithAirDate(t, path)

	st, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	date, err := st.EpisodeAirDate(ctx, 5092, 1, 449)
	if err != nil || date != "20151010" {
		t.Fatalf("EpisodeAirDate = (%q, %v), want (\"20151010\", nil)", date, err)
	}
	episodes, err := st.ListEpisodes(ctx, 5092, 1, 0)
	if err != nil || len(episodes) != 1 || episodes[0].AirDate == nil {
		t.Fatalf("ListEpisodes = %+v (err=%v), want one dated row", episodes, err)
	}
	ids, err := st.ListTitlesMissingAirDate(ctx, 1)
	if err != nil {
		t.Fatalf("ListTitlesMissingAirDate: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("ListTitlesMissingAirDate = %v, want none (the only episode is dated)", ids)
	}
}

// TestOpenReadOnlyReportsOldEpisodeSchemaWithoutMigrating is the boundary the
// task calls out: a preview of a pre-registry must say "this needs an explicit
// migration" and leave the file untouched.
func TestOpenReadOnlyReportsOldEpisodeSchemaWithoutMigrating(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	seedRegistryWithAirDate(t, path)

	// Simulate the pre-registry: drop the column the preview reads.
	writable, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := writable.db.Exec(`ALTER TABLE episode DROP COLUMN air_date`); err != nil {
		t.Fatalf("drop column: %v", err)
	}
	if err := writable.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before := airDateFileBytes(t, path)

	_, err = OpenReadOnly(path)
	if !errors.Is(err, ErrSchemaIncompatible) {
		t.Fatalf("OpenReadOnly error = %v, want ErrSchemaIncompatible", err)
	}
	var upgrade *SchemaError
	if !errors.As(err, &upgrade) || upgrade.Table != "episode" || upgrade.Column != "air_date" {
		t.Fatalf("schema error = %+v, want episode.air_date", upgrade)
	}
	if !strings.Contains(err.Error(), "Read-only preview") {
		t.Errorf("error text = %q, want it to explain the read-only preview", err.Error())
	}

	// The failed preview must not have migrated the file (byte-identical).
	after := airDateFileBytes(t, path)
	if string(before) != string(after) {
		t.Fatalf("the read-only open changed the registry file (%d → %d bytes)", len(before), len(after))
	}
	if airDateHasColumn(t, path, "episode", "air_date") {
		t.Fatal("OpenReadOnly added episode.air_date to the file")
	}

	if airDateHasColumn(t, path, "episode", "air_date") {
		t.Fatal("the database unexpectedly gained episode.air_date")
	}

}

// TestOpenReadOnlyRejectsMissingOrMemory: a preview never conjures a registry.
func TestOpenReadOnlyRejectsMissingOrMemory(t *testing.T) {
	if _, err := OpenReadOnly(filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("OpenReadOnly accepted a missing registry")
	}
	if _, err := OpenReadOnly("file:memdb1?mode=memory&cache=shared"); err == nil {
		t.Fatal("OpenReadOnly accepted an in-memory database")
	}
	if _, err := OpenReadOnly("  "); err == nil {
		t.Fatal("OpenReadOnly accepted an empty path")
	}
}

// fileBytes reads the whole registry file for the no-write assertion.
func airDateFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

// hasColumn reports whether table.column exists in the file at path.
func airDateHasColumn(t *testing.T, path, table, column string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw ro: %v", err)
	}
	defer db.Close()
	rows, err := db.Query(`PRAGMA table_info("` + table + `")`)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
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
		if name == column {
			return true
		}
	}
	return false
}
