package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func legacySite(e *wiringEnv, key, address string) string {
	return fmt.Sprintf(`
  - key: %s
    url: %s
    apikey_env: WIRING_PROWLARR_KEY
    downloader:
      kind: qbittorrent
      url: %s
      username_env: WIRING_QB_USER
      password_env: WIRING_QB_PASS
      save_path: %s
      category: rk-tv`, key, e.prowlarr.URL, address, e.savePath)
}

func legacyBackup(t *testing.T, e *wiringEnv, sources, jobs string, args ...any) store.Maintenance {
	t.Helper()
	e.sourcesYAML(t, sources)
	path := filepath.Join(e.dir, "registry.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(jobs, args...); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(e.dir)
	m := store.Maintenance{Dir: filepath.Join(root, "backup"), MediaRoot: e.mediaRoot,
		Target: filepath.Join(root, "upgrade"), ProgramVersion: "v2.0"}
	backup, err := runMaintenance(t, e.dir, "backup", "--to", m.Dir, "--media-root", m.MediaRoot, "--program-version", m.ProgramVersion)
	if err != nil {
		t.Fatal(err)
	}
	m.MigrationID = backup.MigrationID
	return m
}

func runLegacyUpgrade(t *testing.T, m store.Maintenance) (store.MaintenanceReport, error) {
	t.Helper()
	return runMaintenance(t, m.Dir, "upgrade", "--to", m.Target, "--migration", m.MigrationID,
		"--media-root", m.MediaRoot, "--program-version", m.ProgramVersion)
}

const legacyWaitingJob = `INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,
 version,created_at,updated_at,authorization,attempt_no)
 VALUES('tv',7,1,1,'1080p','requested',7,1,2,'manual',0);`

func TestDBMaintenanceLegacyBinding(t *testing.T) {
	e := newWiringEnv(t)
	source := "# keep this setting\nbuiltin_search: true\nbt:" + legacySite(e, "original", e.qb.URL)
	m := legacyBackup(t, e, source, legacyWaitingJob)
	original := filepath.Join(e.dir, "registry.db")
	before, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	report, err := runLegacyUpgrade(t, m)
	if err != nil || report.Registry.Unbound != 0 || report.Registry.Jobs != 1 || report.MigrationID != m.MigrationID {
		t.Fatal("legacy upgrade did not bind the waiting job", err)
	}
	if !errors.Is(store.CheckDispatch(m.Target), store.ErrMaintenance) {
		t.Fatal("upgrade bypassed review")
	}
	after, err := os.ReadFile(original)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("source registry changed")
	}
	for _, dir := range []string{e.dir, m.Dir} {
		raw, err := os.ReadFile(filepath.Join(dir, rules.SourcesFile))
		if err != nil || !strings.HasPrefix(string(raw), source) {
			t.Fatal("original configuration changed")
		}
	}
	snap, err := rules.ReadSnapshot(m.Target)
	if err != nil || report.ConfigRevision != snap.Revision() {
		t.Fatal("configuration revision was not sealed", err)
	}
	raw := snap.Files[rules.SourcesFile]
	sources, err := config.ParseSources(raw)
	if err != nil || len(sources.BT) != 0 || len(sources.Downloaders) != 1 || len(sources.Indexers) != 1 ||
		sources.DefaultDownloaderID != "original" || !sources.BuiltinSearch || !bytes.Contains(raw, []byte("# keep this setting")) || containsSecret(string(raw)) {
		t.Fatal("incomplete or unsafe source conversion")
	}
	d, i := sources.Downloaders[0], sources.Indexers[0]
	if d.ID != "original" || d.Driver != "qbittorrent" || d.URL != e.qb.URL || d.SavePath != e.savePath || d.Category != "rk-tv" ||
		d.UsernameEnv != "WIRING_QB_USER" || d.PasswordEnv != "WIRING_QB_PASS" || i.ID != "original" || i.Driver != "prowlarr" ||
		i.URL != e.prowlarr.URL || i.APIKeyEnv != "WIRING_PROWLARR_KEY" {
		t.Fatal("legacy instance, target or credential references changed")
	}
	job, _ := readLegacyJob(t, m.Target, 1)
	if job.Version != 7 || job.UpdatedAt != 2 || job.AttemptNo != 0 || job.Route == "" || containsSecret(job.Route) ||
		!strings.Contains(job.Route, d.Identity()) || !strings.Contains(job.Route, e.savePath) || !strings.Contains(job.Route, "rk-tv") {
		t.Fatal("job history changed or the route is incomplete")
	}
	history, err := os.ReadFile(filepath.Join(m.Target, rules.HistoryFile))
	if err != nil || !bytes.Contains(history, []byte(m.MigrationID)) || containsSecret(string(history)) {
		t.Fatal("configuration history lacks the migration ID or contains credentials")
	}
	if _, err := runMaintenance(t, m.Target, "verify", "--migration", m.MigrationID); err != nil {
		t.Fatal(err)
	}
	if _, err := runMaintenance(t, m.Target, "reconcile", "--migration", m.MigrationID,
		"--media-root", m.MediaRoot, "--program-version", m.ProgramVersion,
		"--downloaders", "clear", "--drives", "clear", "--selections", "clear", "--files", "clear"); err != nil || store.CheckDispatch(m.Target) != nil {
		t.Fatal("review did not release the migrated job", err)
	}
	if n, calls := e.counts(); n != 0 || len(calls) != 0 {
		t.Fatal("migration contacted a service")
	}
}

func TestDBMaintenanceLegacyEnvironmentDefaults(t *testing.T) {
	e := newWiringEnv(t)
	t.Setenv("PROWLARR_API_KEY", wiringProwlarrKey)
	t.Setenv("QB_USERNAME", wiringQBUser)
	t.Setenv("QB_PASSWORD", wiringQBPass)
	site := fmt.Sprintf(`bt:
  - key: " original "
    url: %s
    downloader:
      kind: qBittorrent
      url: %s
      save_path: "%s/"
      category: " rk-tv "`, e.prowlarr.URL, e.qb.URL, e.savePath)
	m := legacyBackup(t, e, site, legacyWaitingJob+legacyAttempt, e.savePath)
	if _, err := runLegacyUpgrade(t, m); err != nil {
		t.Fatal(err)
	}
	c, err := config.LoadSources(filepath.Join(m.Target, rules.SourcesFile))
	if err != nil || len(c.Indexers) != 1 || len(c.Downloaders) != 1 ||
		c.Indexers[0].APIKeyEnv != "PROWLARR_API_KEY" || c.Downloaders[0].UsernameEnv != "QB_USERNAME" ||
		c.Downloaders[0].PasswordEnv != "QB_PASSWORD" || c.Downloaders[0].SavePath != e.savePath ||
		c.Downloaders[0].Category != "rk-tv" || c.DefaultDownloaderID != "original" {
		t.Fatal("the legacy executor's effective settings were lost")
	}
}

func readLegacyJob(t *testing.T, dir string, id int64) (registry.DownloadJob, []registry.DownloadAttempt) {
	t.Helper()
	s, err := store.OpenReadOnly(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	job, err := s.GetJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := s.ListAttempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return job, attempts
}

const legacyAttempt = `UPDATE download_job SET state='queued',attempt_no=1 WHERE id=1;
INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,save_path,category,
 submission_state,submitted_at,submit_count,external_id,created_at,updated_at)
 VALUES(1,1,'bt','original',?,'rk-tv','unknown',23,1,'legacy-hash',22,23);`

func TestDBMaintenanceLegacyAttemptRetainsOriginalDevice(t *testing.T) {
	e, first := newWiringEnv(t), newWiringEnv(t)
	sources := "bt:" + legacySite(e, "first", first.qb.URL) + legacySite(e, "original", e.qb.URL)
	m := legacyBackup(t, e, sources, legacyWaitingJob+legacyAttempt+`
 INSERT INTO download_attempt_episode(attempt_id,season,episode,state,source_file_index,updated_at)
 VALUES(1,1,1,'planned',3,23);
 INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization,route)
 VALUES('tv',7,1,2,'1080p','requested',1,2,'manual','{"kinds":["pan"]}'),
       ('tv',7,1,3,'720p','completed',1,2,'manual','');`, e.savePath)
	original, attempts := readLegacyJob(t, e.dir, 1)
	report, err := runLegacyUpgrade(t, m)
	if err != nil || report.Registry.Bindings != 1 || report.Registry.Unknown != 1 || report.Registry.Jobs != 3 ||
		len(report.Registry.ExternalWork) != 1 || report.Registry.ExternalWork[0].Instance != "original" {
		t.Fatal("unconfirmed work lost", err)
	}
	sourcesAfter, err := config.LoadSources(filepath.Join(m.Target, rules.SourcesFile))
	if err != nil || sourcesAfter.DefaultDownloaderID != "first" || len(sourcesAfter.Indexers) != 2 || len(sourcesAfter.Downloaders) != 2 {
		t.Fatal("usable pairs were dropped or reordered")
	}
	job, moved := readLegacyJob(t, m.Target, 1)
	if !strings.Contains(job.Route, `"instance":"original"`) || !strings.Contains(job.Route, sourcesAfter.Downloaders[1].Identity()) {
		t.Fatal("attempt moved to the first device")
	}
	job.Route = original.Route
	if !reflect.DeepEqual(job, original) || !reflect.DeepEqual(moved, attempts) {
		t.Fatal("upgrade rewrote the job or submitted attempts")
	}
	for _, id := range []int64{2, 3} {
		before, _ := readLegacyJob(t, m.Dir, id)
		after, _ := readLegacyJob(t, m.Target, id)
		if !reflect.DeepEqual(before, after) {
			t.Fatal("existing binding or settled history changed")
		}
	}
	m.Dir = m.Target
	if _, err := m.Reconcile(context.Background(), store.MaintenanceReview{Downloaders: "clear", Drives: "clear", Selections: "clear", Files: "clear"}); !errors.Is(err, store.ErrMaintenance) {
		t.Fatal("an unknown receipt allowed dispatch", err)
	}
}

func TestDBMaintenanceLegacyConflictsStayOffline(t *testing.T) {
	e, other := newWiringEnv(t), newWiringEnv(t)
	site := legacySite(e, "original", e.qb.URL)
	second := legacySite(e, "second", other.qb.URL)
	valid := "bt:" + site
	for _, tc := range []struct {
		name, sources, jobs, reason string
	}{
		{"missing key", "bt:" + legacySite(e, "''", e.qb.URL), "", "key"},
		{"blank key", "bt:" + legacySite(e, "'  '", e.qb.URL), "", "key"},
		{"null entry", "bt: [null]", "", "empty"},
		{"null sibling", valid + "\n  - null", "", "empty"},
		{"duplicate key", valid + legacySite(e, "original", other.qb.URL), "", "duplicate"},
		{"duplicate device", valid + legacySite(e, "second", e.qb.URL+"/"), "", "device"},
		{"bad second", valid + strings.Replace(second, "qbittorrent", "unsupported", 1), "", "bt[1]"},
		{"missing second account", valid + strings.Replace(second, "WIRING_QB_USER", "LEGACY_UNSET", 1), "", "credentials"},
		{"no account", strings.Replace(valid, "WIRING_QB_PASS", "LEGACY_UNSET", 1), "", "credentials"},
		{"missing indexer access", strings.Replace(valid, "WIRING_PROWLARR_KEY", "LEGACY_UNSET", 1), "", "credentials"},
		{"ambiguous jobs", valid + second, "", "no unique original"},
		{"mixed", valid + "\ndefault_downloader_id: second", "", "conflicts"},
		{"no old default", "builtin_search: true", "", "no unique original"},
		{"expanded variable", strings.Replace(valid, "category: rk-tv", "category: ${WIRING_QB_PASS}", 1), "", "literal"},
		{"unknown instance", valid, strings.Replace(legacyAttempt, "'original'", "'retired'", 1), "instance"},
		{"wrong category", valid, strings.Replace(legacyAttempt, "'rk-tv'", "'different'", 1), "category"},
		{"missing category", valid, strings.Replace(legacyAttempt, "'rk-tv'", "NULL", 1), "category"},
		{"wrong path", valid, strings.Replace(legacyAttempt, "?", "? || '/changed'", 1), "save path"},
		{"other channel", valid, strings.Replace(legacyAttempt, "'bt'", "'pan'", 1), "instance"},
		{"conflicting ledger", valid, legacyAttempt + `
INSERT INTO download_torrent(downloader_kind,downloader_instance_id,infohash,expected_category,created_at)
 VALUES('bt','original','legacy-hash','another',1);`, "torrent"},
		{"multiple attempts", valid + second, legacyAttempt + `
INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,save_path,category,submission_state,created_at,updated_at)
 SELECT 1,2,'bt','second',save_path,category,'pending',2,2 FROM download_attempt;`, "no unique original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LEGACY_UNSET", "")
			fixture := newWiringEnv(t)
			var args []any
			if tc.jobs != "" {
				args = append(args, e.savePath)
			}
			m := legacyBackup(t, fixture, tc.sources, legacyWaitingJob+tc.jobs, args...)
			_, err := runLegacyUpgrade(t, m)
			if !errors.Is(err, store.ErrMaintenance) || !strings.Contains(err.Error(), tc.reason) || containsSecret(err.Error()) ||
				strings.Contains(err.Error(), e.qb.URL) || strings.Contains(err.Error(), e.savePath) {
				t.Fatal("missing or unsafe explanation, wanted", tc.reason)
			}
			before, attempts := readLegacyJob(t, m.Dir, 1)
			after, moved := readLegacyJob(t, m.Target, 1)
			if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(attempts, moved) || !errors.Is(store.CheckDispatch(m.Target), store.ErrMaintenance) {
				t.Fatal("unproven job changed or was released")
			}
			raw, err := os.ReadFile(filepath.Join(m.Target, rules.SourcesFile))
			if err != nil || !strings.HasPrefix(string(raw), tc.sources) {
				t.Fatal("partial configuration replaced the legacy entries")
			}
			if _, err := runMaintenance(t, m.Target, "verify", "--migration", m.MigrationID); err == nil {
				t.Fatal("conflicted copy was sealed")
			}
		})
	}
}

func TestDBMaintenanceLegacyInterruption(t *testing.T) {
	e := newWiringEnv(t)
	source := "bt:" + legacySite(e, "original", e.qb.URL)
	m := legacyBackup(t, e, source, legacyWaitingJob)
	m.Migrate = func(ctx context.Context, dir, id string) error {
		if err := migrateLegacyBindings(m)(ctx, dir, id); err != nil {
			return err
		}
		return context.Canceled
	}
	if _, err := m.Upgrade(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !errors.Is(store.CheckDispatch(m.Target), store.ErrMaintenance) {
		t.Fatal("interruption released the upgraded copy")
	}
	if _, err := runMaintenance(t, m.Target, "verify", "--migration", m.MigrationID); err == nil {
		t.Fatal("incomplete migration was accepted")
	}
	if _, err := runLegacyUpgrade(t, m); err == nil {
		t.Fatal("retry overwrote the interrupted upgrade")
	}
	m.Target = filepath.Join(filepath.Dir(e.dir), "restored")
	if _, err := runMaintenance(t, m.Dir, "restore", "--to", m.Target, "--migration", m.MigrationID,
		"--media-root", m.MediaRoot, "--program-version", m.ProgramVersion); err != nil {
		t.Fatal(err)
	}
	job, _ := readLegacyJob(t, m.Target, 1)
	raw, err := os.ReadFile(filepath.Join(m.Target, rules.SourcesFile))
	if err != nil || !strings.HasPrefix(string(raw), source) || job.Route != "" {
		t.Fatal("restore migrated the original configuration or jobs")
	}
	m.Target = filepath.Join(filepath.Dir(e.dir), "retry")
	if report, err := runLegacyUpgrade(t, m); err != nil || report.Registry.Unbound != 0 || report.MigrationID != m.MigrationID {
		t.Fatal("retry on a new target failed", err)
	}
}
