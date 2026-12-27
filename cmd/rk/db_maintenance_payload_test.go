package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/download"
)

func TestDBMaintenancePortablePayloads(t *testing.T) {
	e := newWiringEnv(t)
	ctx := context.Background()
	// A downloads directory without a registry signals a lost database.
	createEmptyRegistry(t, e.dir)
	payloads := func(dir string) *download.FilePayloadStore {
		t.Helper()
		p, err := download.NewFilePayloadStore(filepath.Join(dir, "downloads", "private"))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	data := []byte("fictional torrent")
	stored, err := payloads(e.dir).Put(ctx, "episode", data)
	if err != nil {
		t.Fatal(err)
	}
	legacyRef := filepath.Join(e.dir, "downloads", "private", stored.SHA256+".payload")
	m := legacyBackup(t, e, "bt:"+legacySite(e, "original", e.qb.URL), legacyWaitingJob+`
UPDATE download_job SET state='queued',attempt_no=1;
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization,attempt_no)
 VALUES('tv',7,1,2,'1080p','completed',1,2,'manual',1);
INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,save_path,category,
 payload_ref,payload_sha256,submission_state,created_at,updated_at)
 SELECT id,1,'bt','original',?,'rk-tv',?,?,CASE WHEN state='queued' THEN 'pending' ELSE 'confirmed' END,1,2 FROM download_job;`,
		e.savePath, legacyRef, stored.SHA256)
	if err := os.Rename(e.dir, e.dir+"-offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := runLegacyUpgrade(t, m); err != nil {
		t.Fatal(err)
	}
	if _, err := runMaintenance(t, m.Target, "verify", "--migration", m.MigrationID); err != nil {
		t.Fatal(err)
	}
	if _, err := runMaintenance(t, m.Target, "reconcile", "--migration", m.MigrationID,
		"--media-root", m.MediaRoot, "--program-version", m.ProgramVersion,
		"--downloaders", "clear", "--drives", "clear", "--selections", "clear", "--files", "clear"); err != nil {
		t.Fatal(err)
	}
	checkPortable := func(dir string, id int64) {
		t.Helper()
		_, attempts := readLegacyJob(t, dir, id)
		if len(attempts) != 1 || attempts[0].PayloadRef == nil || attempts[0].PayloadSHA256 == nil ||
			*attempts[0].PayloadRef != stored.SHA256+".payload" || *attempts[0].PayloadSHA256 != stored.SHA256 {
			t.Fatalf("job %d lost its portable payload binding", id)
		}
		body, err := payloads(dir).Read(ctx, *attempts[0].PayloadRef, *attempts[0].PayloadSHA256)
		if err != nil || !bytes.Equal(data, body) {
			t.Fatal("payload unreadable without the original mount", err)
		}
	}
	for _, id := range []int64{1, 2} {
		_, before := readLegacyJob(t, m.Dir, id)
		if len(before) != 1 || before[0].PayloadRef == nil || *before[0].PayloadRef != legacyRef {
			t.Fatalf("job %d lost its original payload binding", id)
		}
		checkPortable(m.Target, id)
	}
	second := filepath.Join(filepath.Dir(m.Target), "second")
	report, err := runMaintenance(t, m.Target, "backup", "--to", second, "--media-root", m.MediaRoot, "--program-version", "v3.0")
	if err != nil || report.Registry.Attempts != 2 {
		t.Fatal("cannot back up upgraded database", err)
	}
	restored := filepath.Join(filepath.Dir(m.Target), "restored")
	if _, err := runMaintenance(t, second, "restore", "--to", restored, "--migration", report.MigrationID,
		"--media-root", m.MediaRoot, "--program-version", "v3.0"); err != nil {
		t.Fatal(err)
	}
	checkPortable(restored, 1)
	checkPortable(restored, 2)
}
