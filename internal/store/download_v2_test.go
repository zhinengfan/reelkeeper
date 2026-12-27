package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func initLegacyTables(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range schemaStatements {
		stmt := table.statement
		if table.table == "download_job" {
			stmt = strings.Replace(stmt, "authorization   TEXT NOT NULL,",
				"authorization   TEXT NOT NULL DEFAULT 'intent', CHECK (authorization IN ('intent', 'manual')),", 1)
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	var value string
	if err := db.QueryRow(`SELECT dflt_value FROM pragma_table_info('download_job') WHERE name='authorization'`).Scan(&value); err != nil || value != "'intent'" {
		t.Fatalf("legacy default=%q err=%v", value, err)
	}
}

func checkMigratedJobs(t *testing.T, db *sql.DB) {
	t.Helper()
	const implicit = `INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,intent_id,intent_revision)
 VALUES('tv',101,1,1,'1080p','requested',1,1,1,1)`
	if _, err := db.Exec(implicit); !isConstraintViolation(err) {
		t.Fatalf("omitted authorization: %v", err)
	}
	var indexes int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_index_list('download_job') WHERE name IN
 ('ux_download_job_active','ix_download_job_state_next','ix_download_job_tmdb')`).Scan(&indexes); err != nil || indexes != 3 {
		t.Fatalf("job indexes=%d err=%v", indexes, err)
	}
}

func TestUpgradeV1PreservesJobsAndDoesNotEnableSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	initLegacyTables(t, db)
	if _, err := db.Exec(`PRAGMA user_version=1;
INSERT INTO download_job (media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
VALUES ('tv',21,1,12,'1080p','requested',1,1,'manual'),('tv',21,1,12,'720p','requested',1,1,'intent');
INSERT INTO download_torrent(downloader_kind,downloader_instance_id,infohash,ownership,created_at) VALUES ('bt','local','old','managed',1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if preview, err := OpenReadOnly(path, "download_job"); !errors.Is(err, ErrSchemaIncompatible) {
		if preview != nil {
			preview.Close()
		}
		t.Fatalf("v1 preview unexpectedly opened v2 columns: %v", err)
	}
	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := check.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatalf("preview changed user_version: %d %v", version, err)
	}
	check.Close()
	ctx := context.Background()
	if err := upgradeFixture(t, path, 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := s.ListJobs(ctx, JobFilter{ActiveOnly: true})
		if err != nil || len(jobs) != 2 || jobs[0].UpgradeFrom != nil || jobs[0].Authorization != "manual" {
			t.Fatalf("jobs after open %d: %+v %v", i, jobs, err)
		}
		if jobs[1].Authorization != "intent" || jobs[1].IntentID != nil || jobs[1].IntentRevision != nil {
			t.Fatalf("rewrote incomplete grant: %+v", jobs[1])
		}
		checkMigratedJobs(t, s.db)
		torrent, err := s.GetDownloadTorrent(ctx, 1)
		if err != nil || torrent.SelectionState != "" || torrent.SelectionHash != "" {
			t.Fatalf("adopted existing torrent: %+v %v", torrent, err)
		}
		if err := s.AppendDownloadSearch(ctx, "download.decision.21.1", map[string]int{"season": 1}, []string{"sample"}); err != nil {
			t.Fatalf("search detail after migration: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInvalidV1DoesNotPartiallyUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE download_job (id INTEGER); PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err := upgradeFixture(t, path, 1); !errors.Is(err, ErrSchemaIncompatible) {
		t.Fatalf("unknown format accepted: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('download_job')`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("partial migration %d, %v", count, err)
	}
}

func TestV2GrantMigrationAndResumeConflict(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	initLegacyTables(t, db)
	for _, stmt := range downloadV2 {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version=2;
 INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization,resume_state)
 VALUES('tv',1,1,1,'720p','waiting',1,1,'manual','requested'),('tv',1,1,1,'1080p','requested',1,1,'manual',NULL);
 UPDATE download_job SET version=7, upgrade_from=13, intent_id=5, intent_revision=8 WHERE id=2;
 INSERT INTO download_job(id,media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at)
 VALUES(99,'tv',2,1,1,'720p','failed',1,1);
 DELETE FROM download_job WHERE id=99;`); err != nil {
		t.Fatal(err)
	}
	preview, err := OpenReadOnly(path, "download_job")
	if err != nil {
		t.Fatal(err)
	}
	preview.Close()
	requireWriteRefusal(t, path, ErrSchemaIncompatible)
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("version after preview and OpenExisting=%d err=%v", version, err)
	}
	if err := upgradeFixture(t, path, 2); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkMigratedJobs(t, db)
	var id int
	if err := db.QueryRow(`SELECT id FROM download_job WHERE id=2 AND version=7 AND upgrade_from=13
 AND authorization='manual' AND intent_id=5 AND intent_revision=8 AND tmdb_id=1 AND season=1 AND episode=1`).Scan(&id); err != nil {
		t.Fatalf("lost historical job: %v", err)
	}
	if err := db.QueryRow(`INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization,intent_id,intent_revision)
 VALUES('tv',101,1,1,'1080p','requested',1,1,'intent',1,1) RETURNING id`).Scan(&id); err != nil || id != 100 {
		t.Fatalf("next job id=%d err=%v", id, err)
	}
	if _, err := s.TransitionJob(ctx, 1, 1, registry.JobRequested, registry.JobTransition{}); !errors.Is(err, ErrExists) {
		t.Fatalf("resumed into occupied episode: %v", err)
	}
	if _, err := db.Exec("UPDATE download_job SET authorization='intent',intent_id=2,intent_revision=1 WHERE id=1"); err == nil {
		t.Fatal("changed migrated grant")
	}
	if _, err := db.Exec(`INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
 VALUES('tv',2,1,1,'720p','requested',1,1,'intent')`); err == nil {
		t.Fatal("incomplete grant accepted after migration")
	}
}

func TestUnknownJobColumnRollsBackUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	initLegacyTables(t, db)
	if _, err := db.Exec(`PRAGMA user_version=1;
 ALTER TABLE download_job ADD COLUMN extra TEXT;
 INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,extra)
 VALUES('tv',1,1,1,'1080p','requested',1,1,'keep')`); err != nil {
		t.Fatal(err)
	}
	if err := upgradeFixture(t, path, 1); !errors.Is(err, ErrSchemaIncompatible) {
		t.Fatalf("unknown column: %v", err)
	}
	var intact bool
	if err := db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version)=1
 AND NOT EXISTS (SELECT 1 FROM pragma_table_info('download_job') WHERE name='upgrade_from')
 AND EXISTS (SELECT 1 FROM download_job WHERE extra='keep' AND authorization='intent')`).Scan(&intact); err != nil || !intact {
		t.Fatalf("rollback intact=%t err=%v", intact, err)
	}
}
