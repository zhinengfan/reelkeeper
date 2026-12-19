package store_test

import (
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func jobAuthorizationRow(t *testing.T, path string, id int64) string {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var value string
	if err := raw.QueryRow(`SELECT authorization FROM download_job WHERE id = ?`, id).Scan(&value); err != nil {
		t.Fatalf("read authorization: %v", err)
	}
	return value
}

func TestJobAuthorizationFreshManualAndInvalid(t *testing.T) {
	s, ctx, path := newStoreAt(t)

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_, err = raw.Exec(`
INSERT INTO download_job (idem_key, media_type, tmdb_id, season, episode,
  target_quality, state, version, created_at, updated_at)
VALUES ('legacy-shaped', 'tv', 7701, 1, 1, '1080p', 'requested', 1, 100, 100)`)
	if err == nil {
		t.Fatal("implicit grant accepted")
	}
	for _, grant := range []string{"'manual',1,2", "'intent',NULL,NULL", "'intent',1,NULL", "'',1,2"} {
		if _, err := raw.Exec("INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization,intent_id,intent_revision) VALUES ('tv',1,1,1,'1080p','requested',1,1," + grant + ")"); err == nil {
			t.Fatalf("accepted %s", grant)
		}
	}
	if _, err := raw.Exec(`
INSERT INTO download_job (idem_key, media_type, tmdb_id, season, episode,
  target_quality, state, version, authorization, created_at, updated_at)
VALUES ('bogus', 'tv', 7702, 1, 1, '1080p', 'requested', 1, 'unknown', 100, 100)`); err == nil {
		t.Fatal("fresh schema accepted an unknown authorization value")
	}

	manual, err := s.CreateJob(ctx, registry.DownloadJob{
		TMDBID: 7703, MediaType: "tv", Season: p(1), Episode: p(1),
		TargetQuality: "1080p", Authorization: registry.JobAuthorizationManual,
	})
	if err != nil {
		t.Fatalf("CreateJob manual: %v", err)
	}
	if manual.Authorization != registry.JobAuthorizationManual || manual.IntentID != nil {
		t.Fatalf("manual job = %+v, want authorization=manual and no intent", manual)
	}
	if got := jobAuthorizationRow(t, path, manual.ID); got != "manual" {
		t.Fatalf("persisted authorization = %q, want manual", got)
	}
	if _, err := raw.Exec("UPDATE download_job SET authorization='intent',intent_id=1,intent_revision=2 WHERE id=?", manual.ID); err == nil {
		t.Fatal("grant changed")
	}
	_, err = s.CreateJob(ctx, registry.DownloadJob{
		TMDBID: 7704, MediaType: "tv", Season: p(1), Episode: p(1),
		TargetQuality: "1080p", Authorization: registry.JobAuthorization("unknown"),
	})
	if err == nil || !strings.Contains(err.Error(), "authorization") {
		t.Fatalf("CreateJob invalid authorization err = %v", err)
	}
}
