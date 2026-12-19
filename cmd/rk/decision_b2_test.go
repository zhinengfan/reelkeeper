package main

// The legacy decision-queue shapes must be usable through the real CLI, not
// just through store.Open. `rk queue pending` is the command an operator would
// reach for first after an upgrade, and it used to exit 1 on every such
// database.
//
// The database is built in t.TempDir(): a normal migrated registry, then rows
// inserted the way an older binary writes them (no dedupe_key at all), or the
// way an intermediate version wrote keys (without the year).

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// b2CLIRegistry creates a config directory with a migrated registry.db and
// returns a raw handle that plays the older binary.
func b2CLIRegistry(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dir := writeCLIConfigDir(t)
	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("create migrated registry: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close migrated registry: %v", err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw handle: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return dir, raw
}

// b2Insert writes one decision_queue row. key=="" is the oldest INSERT shape
// (dedupe_key NULL), which is all an older binary can produce.
func b2Insert(t *testing.T, raw *sql.DB, kind, payload, key string) int64 {
	t.Helper()
	var (
		result sql.Result
		err    error
	)
	if key == "" {
		result, err = raw.Exec(`
INSERT INTO decision_queue (kind, payload, created_at) VALUES (?, ?, ?)`,
			kind, payload, int64(1700000000))
	} else {
		result, err = raw.Exec(`
INSERT INTO decision_queue (kind, payload, created_at, dedupe_key) VALUES (?, ?, ?, ?)`,
			kind, payload, int64(1700000000), key)
	}
	if err != nil {
		t.Fatalf("insert decision row: %v", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("insert decision row: last insert id: %v", err)
	}
	return id
}

func b2PendingCount(t *testing.T, raw *sql.DB) int64 {
	t.Helper()
	var pending int64
	if err := raw.QueryRow(`SELECT COUNT(*) FROM decision_queue WHERE resolved_at IS NULL`).Scan(&pending); err != nil {
		t.Fatalf("count pending rows: %v", err)
	}
	return pending
}

func TestQueuePendingSurvivesB2Shapes(t *testing.T) {
	const signal2016 = `{"normalized":"信号","media_type":"tv","year":2016}`

	cases := []struct {
		name string
		seed func(t *testing.T, raw *sql.DB)
	}{
		{
			name: "keyed row plus unkeyed duplicate",
			seed: func(t *testing.T, raw *sql.DB) {
				b2Insert(t, raw, registry.KindNoMatch, signal2016, "title=信号|media_type=tv|year=2016")
				b2Insert(t, raw, registry.KindNoMatch, signal2016, "")
			},
		},
		{
			name: "two unkeyed duplicates",
			seed: func(t *testing.T, raw *sql.DB) {
				b2Insert(t, raw, registry.KindNoMatch, signal2016, "")
				b2Insert(t, raw, registry.KindNoMatch, signal2016, "")
			},
		},
		{
			name: "task 034 keys without the year",
			seed: func(t *testing.T, raw *sql.DB) {
				b2Insert(t, raw, registry.KindNoMatch, signal2016, "title=信号|media_type=tv")
				b2Insert(t, raw, registry.KindMatchAmbiguous,
					`{"normalized":"黑暗荣耀","media_type":"tv","year":2022}`,
					"title=黑暗荣耀|media_type=tv")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, raw := b2CLIRegistry(t)
			tc.seed(t, raw)
			wantPending := b2PendingCount(t, raw)

			// Three runs: the first migrates, the next two must be no-ops. A
			// migration that re-runs and fails on the same rows would make
			// run 2 or 3 exit 1.
			for round := 1; round <= 3; round++ {
				stdout, stderr, err := runRoot(t, "queue", "pending", "--config", dir)
				if err != nil {
					t.Fatalf("round %d: rk queue pending failed: %v\nstdout=%s\nstderr=%s",
						round, err, stdout, stderr)
				}
				want := fmt.Sprintf("Pending: %d", wantPending)
				if !strings.Contains(stdout, want) {
					t.Fatalf("round %d: stdout does not contain %q:\n%s", round, want, stdout)
				}
				if got := b2PendingCount(t, raw); got != wantPending {
					t.Fatalf("round %d: pending rows = %d, want %d (the migration must not lose rows)",
						round, got, wantPending)
				}
			}
			t.Logf("rk queue pending on %s: pending=%d for three consecutive runs", tc.name, wantPending)
		})
	}
}
