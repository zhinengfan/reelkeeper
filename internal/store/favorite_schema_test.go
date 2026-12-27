package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func favoriteV3Fixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, item := range schemaStatements {
		if _, err := db.Exec(item.statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range downloadV2 {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(downloadV3 + `
PRAGMA user_version=3;
INSERT INTO local_save_intent(tmdb_id,media_type,scope,mode,state,revision,created_at,updated_at)
VALUES(51,'tv','title','follow_favorite','active',7,1,1),(52,'tv','title','on','active',3,1,1);
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization,intent_id,intent_revision)
VALUES('tv',51,2,1,'1080p','requested',1,1,'intent',1,7);
INSERT INTO user_state(tmdb_id,favorited,watched_to) VALUES(51,1,2);`); err != nil {
		t.Fatal(err)
	}
	return path, db
}

func TestFavoriteUpgradeV3ReadOnlyAndLegacyGrant(t *testing.T) {
	ctx := context.Background()
	path, db := favoriteV3Fixture(t)
	ro, err := OpenReadOnly(path, "local_save_intent")
	if err != nil {
		t.Fatal(err)
	}
	old, err := ro.ListSaveIntents(ctx, 51, false)
	ro.Close()
	if err != nil || len(old) != 1 || registry.SaveIntentProtecting(&old[0]) {
		t.Fatalf("old grant=%+v %v", old, err)
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("read-only upgrade=%d %v", version, err)
	}
	if err := upgradeFixture(t, path, 3); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 4 {
			t.Fatalf("schema version=%d %v", version, err)
		}
		if state, err := s.FavoriteStatus(ctx); err != nil || state.Reason != FavoriteDisabled {
			t.Fatalf("auto-enrolled=%+v %v", state, err)
		}
		if history, err := s.GetSaveIntent(ctx, 1); err != nil || history.Revision != 8 || history.State != "canceled" || history.EndReason != "legacy_unverified" || registry.SaveIntentProtecting(&history) {
			t.Fatalf("legacy grant=%+v %v", history, err)
		}
		if manual, err := s.GetSaveIntent(ctx, 2); err != nil || manual.Revision != 3 || !registry.SaveIntentProtecting(&manual) {
			t.Fatalf("lost manual grant=%+v %v", manual, err)
		}
		if j, err := s.GetJob(ctx, 1); err != nil || *j.IntentID != 1 || *j.IntentRevision != 7 || j.State != registry.JobRequested {
			t.Fatalf("rewritten job=%+v %v", j, err)
		}
		if _, err := db.Exec("UPDATE download_job SET intent_revision=8"); !isConstraintViolation(err) {
			t.Fatalf("changed immutable grant: %v", err)
		}
		if yes, err := s.IsFavorited(ctx, 51); err != nil || !yes {
			t.Fatalf("lost favorite=%v %v", yes, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFavoriteUpgradeFailurePreservesV3(t *testing.T) {
	path, db := favoriteV3Fixture(t)
	if _, err := db.Exec("CREATE TABLE artifact_retention(unexpected TEXT)"); err != nil {
		t.Fatal(err)
	}
	if err := upgradeFixture(t, path, 3); err == nil {
		t.Fatal("opened incompatible retention schema")
	}
	var intact bool
	if err := db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version)=3
AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='favorite_sync')
AND NOT EXISTS(SELECT 1 FROM pragma_table_info('local_save_intent') WHERE name='favorite_generation')
AND EXISTS(SELECT 1 FROM local_save_intent WHERE id=1 AND revision=7 AND state='active')
AND EXISTS(SELECT 1 FROM pragma_table_info('artifact_retention') WHERE name='unexpected')`).Scan(&intact); err != nil || !intact {
		t.Fatalf("partial upgrade=%v %v", intact, err)
	}
}

func TestFavoriteProtectionBlocksIngestAndMissingProvenance(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	one, two, id := 1, 2, int64(81)
	ingest, err := s.PrepareIngest(ctx, registry.LibraryIngest{AttemptID: 1, TMDBID: id, MediaType: "tv", Season: &one, Episode: &two, StagedDev: 1, StagedIno: 2,
		StagingPath: "staging", FinalPath: "clip", StagedSHA256: "sample", Format: "mp4", StagedBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	check := func(season, episode int, want bool) {
		t.Helper()
		if got, err := s.SaveProtected(ctx, id, season, episode); err != nil || got != want {
			t.Fatalf("protected S%dE%d=%v, want %v (%v)", season, episode, got, want, err)
		}
	}
	check(0, 0, true)
	check(1, 2, true)
	check(1, 1, false)
	if _, err := s.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestRolledBack, "failed"); err != nil {
		t.Fatal(err)
	}
	check(0, 0, false)
	if _, err := s.db.Exec(`INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
VALUES ('tv',81,1,2,'1080p','canceled',1,1,'manual');
INSERT INTO download_attempt(job_id,generation,submission_state,created_at,updated_at) VALUES (1,1,'unknown',1,1)`); err != nil {
		t.Fatal(err)
	}
	check(1, 2, true)
	check(0, 0, true)
	check(1, 1, false)
	if _, err := s.db.Exec("UPDATE download_attempt SET submission_state='failed' WHERE job_id=1"); err != nil {
		t.Fatal(err)
	}
	check(0, 0, false)
	if _, err := s.db.Exec(`INSERT INTO artifact(tmdb_id,season,episode,path,kind,task_id) VALUES(81,1,2,'missing-owner','mp4',999)`); err != nil {
		t.Fatal(err)
	}
	check(1, 2, true)
	check(0, 0, true)
	if err := s.WithUnprotectedSaveCoordinate(ctx, id, 1, 2, func() error { return errors.New("unexpected cleanup") }); !errors.Is(err, ErrSaveIntentProtected) {
		t.Fatal(err)
	}
}

func TestFavoriteRetentionFollowsCommittedUpgradeOnly(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	_, err = s.db.Exec(`
INSERT INTO favorite_sync(server_id,subject_id,policy,reason,closed_at) VALUES('screen','viewer','{}','favorite_disabled',1);
INSERT INTO local_save_intent(tmdb_id,media_type,scope,mode,state,created_at,updated_at,favorite_generation,allowed_seasons)
VALUES(82,'tv','title','follow_favorite','canceled',1,1,1,'[1]');
INSERT INTO title(tmdb_id,media_type,state) VALUES(82,'tv','available');
INSERT INTO episode(tmdb_id,season,episode,state) VALUES(82,1,1,'materialized');
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,attempt_no,created_at,updated_at,authorization,intent_id,intent_revision,upgrade_from)
VALUES('tv',82,1,1,'1080p','completed',1,1,1,'intent',1,1,NULL),('tv',82,1,1,'2160p','ingesting',1,1,1,'manual',NULL,NULL,1);
INSERT INTO download_attempt(job_id,generation,created_at,updated_at,downloader_kind) VALUES(1,1,1,1,'bt'),(2,1,1,1,'bt');
INSERT INTO artifact(tmdb_id,season,episode,path,kind,task_id,format,bytes) VALUES(82,1,1,'old.mkv','mp4',1,'mkv',10);
INSERT INTO artifact_retention(artifact_id,intent_id) VALUES(1,1);
INSERT INTO download_attempt_episode(attempt_id,season,episode,state,library_path,bytes,sha256,artifact_id,updated_at,measured_quality)
VALUES(1,1,1,'registered','old.mkv',10,'old',1,1,'1080p'),(2,1,1,'published','new.mkv',20,'new',NULL,1,'2160p');
INSERT INTO library_ingest(attempt_id,media_type,tmdb_id,season,episode,state,media_root_id,staging_path,staged_dev,staged_ino,
staged_sha256,staged_bytes,format,final_path,rollback_archive_path,committed_version,created_at,updated_at)
VALUES(1,'tv',82,1,1,'committed','1:2','staging-old',1,3,'old',10,'mkv','old.mkv',NULL,3,1,1),
      (2,'tv',82,1,1,'published','1:2','staging-new',1,4,'new',20,'mkv','new.mkv','backup',NULL,1,1);
CREATE TRIGGER reject_upgrade BEFORE INSERT ON event BEGIN SELECT RAISE(ABORT,'fixture'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	assertRetained := func(path string, taskID int64) {
		t.Helper()
		a, err := s.GetArtifact(ctx, 1)
		if err != nil || *a.Path != path || *a.TaskID != taskID {
			t.Fatalf("artifact=%+v %v", a, err)
		}
		if r, err := s.FavoriteRetention(ctx, a.ID); err != nil || r.IntentID != 1 {
			t.Fatalf("lost retention=%+v %v", r, err)
		}
	}
	if _, err := s.CommitDownloadIngest(ctx, 2, 1); err == nil {
		t.Fatal("committed past a failed event")
	}
	assertRetained("old.mkv", 1)
	if _, err := s.db.Exec("DROP TRIGGER reject_upgrade"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitDownloadIngest(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	assertRetained("new.mkv", 2)
	if err := s.ReleaseFavoriteRetention(ctx, 1, 1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("released replacement with stale proof: %v", err)
	}
	if err := s.ReleaseFavoriteRetention(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
}
