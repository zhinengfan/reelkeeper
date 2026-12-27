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

func TestQualityMigrationPreservesV3GrantsAndHistory(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, schema := range schemaStatements {
		if _, err := db.Exec(schema.statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range append(downloadV2, downloadV3) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version=3;
INSERT INTO local_save_intent(tmdb_id,media_type,scope,mode,target_quality,state,created_at,updated_at)
 VALUES(101,'tv','title','on','2160p','active',1,1);
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,version,created_at,updated_at,authorization,intent_id,intent_revision,upgrade_from)
 VALUES('tv',101,1,1,'2160p','queued',5,1,1,'intent',1,1,8);
INSERT INTO download_attempt_episode(attempt_id,season,episode,state,measured_quality,updated_at)
 VALUES(7,1,1,'registered','1080p',1);`); err != nil {
		t.Fatal(err)
	}
	check := func(s *Store) {
		t.Helper()
		jobs, err := s.ListJobs(ctx, JobFilter{})
		if err != nil || len(jobs) != 1 || jobs[0].MinQuality != "2160p" || !jobs[0].LegacyQuality || jobs[0].QualityUpgrade != "auto" {
			t.Fatalf("job migration = %+v, %v", jobs, err)
		}
		j, err := s.GetJob(ctx, 1)
		if err != nil || j.State != registry.JobQueued || j.TargetQuality != "2160p" || j.MinQuality != "2160p" || j.Version != 5 || !j.ValidGrant() || j.UpgradeFrom == nil || *j.UpgradeFrom != 8 {
			t.Fatalf("job changed = %+v, %v", j, err)
		}
		intents, err := s.ListSaveIntents(ctx, 101, true)
		if err != nil || len(intents) != 1 || intents[0].TargetQuality != "2160p" || intents[0].MinQuality != "" {
			t.Fatalf("intent migration = %+v, %v", intents, err)
		}
		if _, err := s.GetAttempt(ctx, 7); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		if _, err := s.ListAttempts(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UnresolvedSubmissions(ctx, false); err != nil {
			t.Fatal(err)
		}
		episodes, err := s.ListAttemptEpisodes(ctx, 7)
		if err != nil || len(episodes) != 1 || episodes[0].MeasuredQuality != "1080p" || episodes[0].MeasuredWidth != 0 {
			t.Fatalf("old evidence = %+v, %v", episodes, err)
		}
	}
	preview, err := OpenReadOnly(path, "download_job")
	if err != nil {
		t.Fatal(err)
	}
	check(preview)
	if err := preview.WithUnprotectedSaveCoordinate(ctx, 101, 1, 1, func() error {
		t.Fatal("lost save protection")
		return nil
	}); !errors.Is(err, ErrSaveIntentProtected) {
		t.Fatalf("v3 coordinate protection: %v", err)
	}
	preview.Close()
	requireWriteRefusal(t, path, ErrSchemaIncompatible)
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("preview migrated database: %d, %v", version, err)
	}
	if err := upgradeFixture(t, path, 3); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		check(s)
		s.Close()
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 4 {
		t.Fatalf("version=%d, %v", version, err)
	}
	for _, change := range []string{"min_quality='720p'", "target_quality='1080p'", "quality_revision='changed'", "quality_upgrade='manual'", "intent_revision=2"} {
		if _, err := db.Exec("UPDATE download_job SET " + change + " WHERE id=1"); !isConstraintViolation(err) {
			t.Fatalf("mutable snapshot %q: %v", change, err)
		}
	}
}

func TestQualitySnapshotRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	i := registry.LocalSaveIntent{MediaType: "tv", TMDBID: 101, Scope: "title", Mode: "on", TargetQuality: "4K", MinQuality: "1080p"}
	intent, err := s.CreateSaveIntent(ctx, i)
	if err != nil || intent.MinQuality != "1080p" {
		t.Fatal(intent, err)
	}
	i.TMDBID, i.TargetQuality = 102, "720p"
	if _, err := s.CreateSaveIntent(ctx, i); err == nil {
		t.Fatal("accepted a preference below the minimum")
	}
	one := 1
	j, err := s.CreateJob(ctx, registry.DownloadJob{MediaType: "tv", TMDBID: 101, Season: &one, Episode: &one, TargetQuality: "4K", MinQuality: "1080p", QualityUpgrade: "manual", QualityRevision: "policy-a", MinWidth: 2000, MinHeight: 1080, Authorization: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionJob(ctx, j.ID, j.Version, registry.JobSearching, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.ListJobs(ctx, JobFilter{})
	if err != nil || len(jobs) != 1 || jobs[0].MinQuality != "1080p" || jobs[0].QualityRevision != "policy-a" || jobs[0].QualityUpgrade != "manual" || jobs[0].MinWidth != 2000 || jobs[0].MinHeight != 1080 || jobs[0].LegacyQuality {
		t.Fatalf("quality snapshot = %+v, %v", jobs, err)
	}
}

func TestQualityMigrationKeepsMalformedV2GrantInert(t *testing.T) {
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
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,version,created_at,updated_at,authorization,intent_id,intent_revision)
VALUES('tv',42,1,1,'2160p','failed',7,1,1,'manual',7,1)`); err != nil {
		t.Fatal(err)
	}
	if err := upgradeFixture(t, path, 2); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.TransitionJob(ctx, 1, 7, registry.JobRequested, registry.JobTransition{}); err == nil || !strings.Contains(err.Error(), "invalid authorization") {
		t.Fatalf("retry error = %v", err)
	}
	j, err := s.GetJob(ctx, 1)
	if err != nil || j.ValidGrant() || j.State != registry.JobFailed || j.Version != 7 || !j.LegacyQuality || j.MinQuality != "2160p" {
		t.Fatal(j, err)
	}
	if _, err := s.CreateJob(ctx, registry.DownloadJob{TMDBID: 42, MediaType: "tv", Season: j.Season, Episode: j.Episode, TargetQuality: j.TargetQuality, Authorization: registry.JobAuthorizationManual}); err != nil {
		t.Fatalf("corrected grant: %v", err)
	}
}
