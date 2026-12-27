package store

import (
	"context"
	"errors"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestCommitUpgradeRechecksOwnershipAndIsAtomic(t *testing.T) {
	for _, tc := range []struct{ name, before string }{
		{"committed", ""},
		{"original unmanaged", "UPDATE artifact SET task_id=NULL"},
		{"original already retired", "UPDATE download_attempt_episode SET state='retired' WHERE attempt_id=1"},
		{"original digest changed", "UPDATE download_attempt_episode SET sha256='other' WHERE attempt_id=1"},
		{"unknown baseline", "UPDATE download_attempt_episode SET measured_quality='' WHERE attempt_id=1"},
		{"goal already reached", "UPDATE download_attempt_episode SET measured_quality='2160p' WHERE attempt_id=1"},
		{"probe below target", "UPDATE download_attempt_episode SET measured_quality='1080p' WHERE attempt_id=2"},
		{"missing archive", "UPDATE library_ingest SET rollback_archive_path=NULL WHERE id=2"},
		{"other registration", "INSERT INTO artifact(tmdb_id,season,episode,path,kind) VALUES(101,1,1,'/owner.mp4','mp4')"},
		{"occupied destination", "INSERT INTO artifact(tmdb_id,season,episode,path,kind) VALUES(102,1,1,'/new.mkv','mp4')"},
		{"canceled", "UPDATE download_job SET state='canceled' WHERE id=2"},
		{"excluded", "INSERT INTO local_save_exclusion(tmdb_id,created_at) VALUES(101,1)"},
		{"withdrawn", "INSERT INTO withdrawal(tmdb_id,scope,created_at,updated_at) VALUES(101,'title',1,1)"},
		{"event failure", "CREATE TRIGGER stop_commit BEFORE INSERT ON event BEGIN SELECT RAISE(ABORT,'test'); END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx := context.Background()
			_, err = s.db.ExecContext(ctx, `
INSERT INTO title(tmdb_id,media_type,state) VALUES(101,'tv','available');
INSERT INTO episode(tmdb_id,season,episode,state) VALUES(101,1,1,'materialized');
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,attempt_no,created_at,updated_at,authorization,upgrade_from)
VALUES('tv',101,1,1,'1080p','completed',1,1,1,'manual',NULL),('tv',101,1,1,'2160p','ingesting',1,1,1,'manual',1);
INSERT INTO download_attempt(job_id,generation,created_at,updated_at,downloader_kind) VALUES(1,1,1,1,'bt'),(2,1,1,1,'bt');
INSERT INTO artifact(tmdb_id,season,episode,path,kind,task_id,format,bytes) VALUES(101,1,1,'/old.mkv','mp4',1,'mkv',10);
INSERT INTO download_attempt_episode(attempt_id,season,episode,state,library_path,bytes,sha256,artifact_id,updated_at,measured_quality)
VALUES(1,1,1,'registered','/old.mkv',10,'old',1,1,'1080p'),(2,1,1,'published','/new.mkv',20,'new',NULL,1,'2160p');
INSERT INTO library_ingest(attempt_id,media_type,tmdb_id,season,episode,state,media_root_id,staging_path,staged_dev,staged_ino,
staged_sha256,staged_bytes,format,final_path,rollback_archive_path,committed_version,created_at,updated_at)
VALUES(1,'tv',101,1,1,'committed','1:2','/stage/old',1,3,'old',10,'mkv','/old.mkv',NULL,3,1,1),
      (2,'tv',101,1,1,'published','1:2','/stage/new',1,4,'new',20,'mkv','/new.mkv','/stage/backup',NULL,1,1);
`+tc.before)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.CommitDownloadIngest(ctx, 2, 1)
			want := ErrArtifactConflict
			if tc.name == "canceled" || tc.name == "excluded" || tc.name == "withdrawn" {
				want = ErrRegistrationDenied
			}
			if tc.before == "" && err != nil || tc.before != "" && err == nil ||
				tc.before != "" && tc.name != "event failure" && !errors.Is(err, want) {
				t.Fatalf("commit = %v", err)
			}
			a, err := s.GetArtifact(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			old, err := s.ListAttemptEpisodes(ctx, 1)
			if err != nil || len(old) != 1 {
				t.Fatalf("old ledger = %+v, err = %v", old, err)
			}
			next, err := s.ListAttemptEpisodes(ctx, 2)
			if err != nil || len(next) != 1 {
				t.Fatalf("new ledger = %+v, err = %v", next, err)
			}
			if tc.before == "" {
				if *a.Path != "/new.mkv" || *a.TaskID != 2 || old[0].State != registry.AttemptEpisodeRetired ||
					old[0].ArtifactID != nil || next[0].State != registry.AttemptEpisodeRegistered || *next[0].ArtifactID != a.ID {
					t.Fatalf("ownership was not transferred: %+v %+v %+v", a, old, next)
				}
			} else if *a.Path != "/old.mkv" || old[0].ArtifactID == nil || next[0].State != registry.AttemptEpisodePublished || next[0].ArtifactID != nil {
				t.Fatalf("rejected upgrade changed ownership: %+v %+v %+v", a, old, next)
			}
		})
	}
}
