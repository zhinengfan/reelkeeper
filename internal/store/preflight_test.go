package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPreflightV3AndAtomicUpgrade(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	if _, err := InspectUpgrade(ctx, path, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range schemaStatements {
		if _, err := db.Exec(table.statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range append(downloadV2, downloadV3) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Exec(`PRAGMA user_version=3;
 INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
 VALUES('tv',9,2,1,'1080p','queued',1,1,'manual'),('tv',9,2,1,'2160p','searching',1,1,'manual');
 INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,submission_state,created_at,updated_at)
 VALUES(1,1,'bt','original','unknown',1,1);
 INSERT INTO download_torrent(downloader_kind,downloader_instance_id,infohash,created_at)
 VALUES('bt','a','same',1),('bt','b','same',1);
 CREATE INDEX ix_download_hash ON download_attempt(job_id);`); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	report, err := InspectUpgrade(ctx, path, "")
	if err != nil || report.Version != 3 || report.Target != 4 || report.Jobs != 2 || report.Unbound != 1 || len(report.Conflicts) != 1 || report.Unknown != 1 || report.SharedHashes != 1 || len(report.Instances) != 1 {
		t.Fatalf("%+v %v", report, err)
	}
	if err := upgradeFixture(t, path, 3); err == nil {
		t.Fatal("migration with a conflicting index succeeded")
	}
	var version, fields int
	if err := db.QueryRow("SELECT (SELECT user_version FROM pragma_user_version), count(*) FROM pragma_table_info('download_job') WHERE name='route'").Scan(&version, &fields); err != nil || version != 3 || fields != 0 {
		t.Fatalf("partial migration v%d columns=%d %v", version, fields, err)
	}
	if _, err := db.Exec("DROP INDEX ix_download_hash"); err != nil {
		t.Fatal(err)
	}
	if err := upgradeFixture(t, path, 3); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if jobs, err := s.ListJobs(ctx, JobFilter{}); err != nil || len(jobs) != 2 || jobs[0].ID != 1 || jobs[1].ID != 2 || jobs[0].Route != "" {
		t.Fatalf("%+v %v", jobs, err)
	}
}
