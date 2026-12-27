package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func legacyBindingSQL(t *testing.T, dir, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

const legacyBindingJobs = `INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
 VALUES('tv',7,1,1,'1080p','requested',2,3,'manual'),('tv',7,1,1,'720p','queued',2,3,'manual');
 UPDATE download_job SET attempt_no=1 WHERE id=3;
 INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,save_path,category,submission_state,created_at,updated_at)
 VALUES(3,1,'bt','second','/downloads','tv','submitted',3,4);`

func legacyTestRoute(id string) string {
	return fmt.Sprintf(`{"kinds":["bt"],"instance":%q}`, id)
}

func TestLegacyBindingVersionsAndConflicts(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			source := maintenanceFixture(t, version)
			legacyBindingSQL(t, source.Dir, legacyBindingJobs)
			m := source.makeBackup(t)
			m.Migrate = func(ctx context.Context, dir, id string) error {
				return m.FillLegacyBTRoutes(ctx, dir, id, func(a *registry.DownloadAttempt) (string, error) {
					if a == nil {
						return legacyTestRoute("first"), nil
					}
					return legacyTestRoute(a.DownloaderInstanceID), nil
				})
			}
			report, err := m.Upgrade(ctx)
			if err != nil || report.Registry.Version != 4 || report.Registry.Unbound != 0 ||
				len(report.Registry.Conflicts) != 1 || report.Registry.Unknown != 1 {
				t.Fatal("lost the conflicting episode or submission", err)
			}
			s, err := OpenReadOnly(filepath.Join(m.Target, "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			jobs, err := s.ListJobs(ctx, JobFilter{})
			s.Close()
			if err != nil || len(jobs) != 3 || jobs[0].Route != "" || jobs[1].Route != legacyTestRoute("first") ||
				jobs[2].Route != legacyTestRoute("second") || jobs[2].Version != 1 || jobs[2].UpdatedAt != 3 {
				t.Fatal("migration changed history or selected the wrong device", err)
			}
			for _, dir := range []string{source.Dir, m.Dir} {
				old, err := InspectUpgrade(ctx, filepath.Join(dir, "registry.db"), "")
				if err != nil || old.Version != version || old.Unbound != 1 || old.Jobs != 3 {
					t.Fatal("original registry changed", err)
				}
			}
			m.Dir = m.Target
			if _, err := m.Reconcile(ctx, clearReview); !errors.Is(err, ErrMaintenance) {
				t.Fatal("conflicting episode allowed dispatch", err)
			}
		})
	}
}

func TestLegacyBindingRollback(t *testing.T) {
	ctx := context.Background()
	src := maintenanceFixture(t, 3)
	legacyBindingSQL(t, src.Dir, legacyBindingJobs)
	m := src.makeBackup(t)
	m.Migrate = func(ctx context.Context, dir, id string) error {
		legacyBindingSQL(t, dir, `CREATE TRIGGER fail_second BEFORE UPDATE OF route ON download_job
 WHEN EXISTS(SELECT 1 FROM download_job WHERE route!='')
 BEGIN SELECT RAISE(FAIL,'simulated interruption'); END`)
		return m.FillLegacyBTRoutes(ctx, dir, id, func(*registry.DownloadAttempt) (string, error) { return "bound", nil })
	}
	if _, err := m.Upgrade(ctx); err == nil || !strings.Contains(err.Error(), "simulated interruption") || !errors.Is(CheckDispatch(m.Target), ErrMaintenance) {
		t.Fatal("partial route update accepted")
	}
	s, err := OpenReadOnly(filepath.Join(m.Target, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	jobs, err := s.ListJobs(ctx, JobFilter{ActiveOnly: true})
	if err != nil || len(jobs) != 2 || jobs[0].Route != "" || jobs[1].Route != "" {
		t.Fatal("the first route survived a failed batch", err)
	}
}

func TestLegacyBindingOnlyDuringUpgrade(t *testing.T) {
	ctx := context.Background()
	src := maintenanceFixture(t, 3)
	if err := upgradeFixture(t, filepath.Join(src.Dir, "registry.db"), 3); err != nil {
		t.Fatal(err)
	}
	legacyBindingSQL(t, src.Dir, legacyBindingJobs)
	original := filepath.Join(src.Dir, "registry.db")
	if err := os.Chmod(original, 0600); err != nil {
		t.Fatal(err)
	}
	m := src.makeBackup(t)
	before, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(*registry.DownloadAttempt) (string, error) { return legacyTestRoute("bound"), nil }
	refuse := func(op Maintenance, dir, id string) {
		t.Helper()
		if err := op.FillLegacyBTRoutes(ctx, dir, id, resolve); err == nil {
			t.Fatal("route update outside the active upgrade")
		}
	}
	op := m
	for _, dir := range []string{src.Dir, m.Dir} {
		op.Target = dir
		refuse(op, dir, m.MigrationID)
	}
	for _, dir := range []string{src.Dir, m.Dir} {
		alias, err := newMaintenanceTarget(filepath.Join(t.TempDir(), "alias"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(dir, "registry.db"), filepath.Join(alias, "registry.db")); err != nil {
			t.Fatal(err)
		}
		op.Target = alias
		refuse(op, alias, m.MigrationID)
	}
	if _, err := m.Verify(ctx); err != nil {
		t.Fatal("alias changed the backup", err)
	}
	after, err := os.ReadFile(original)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("alias changed the original registry", err)
	}
	if err := os.Rename(src.Dir, src.Dir+"-offline"); err != nil {
		t.Fatal(err)
	}
	m.Migrate = func(ctx context.Context, dir, id string) error {
		refuse(m, dir, "wrong")
		refuse(op, dir, id)
		if err := m.FillLegacyBTRoutes(ctx, dir, id, resolve); err != nil {
			return err
		}
		return m.FillLegacyBTRoutes(ctx, dir, id, func(*registry.DownloadAttempt) (string, error) {
			return "", errors.New("an existing binding was evaluated again")
		})
	}
	if _, err := m.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	refuse(m, m.Target, m.MigrationID)
}

func TestLegacyBindingVerifyRejectsReplacedRoute(t *testing.T) {
	ctx := context.Background()
	src := maintenanceFixture(t, 3)
	if err := upgradeFixture(t, filepath.Join(src.Dir, "registry.db"), 3); err != nil {
		t.Fatal(err)
	}
	legacyBindingSQL(t, src.Dir, "UPDATE download_job SET route='"+legacyTestRoute("original")+"'")
	m := src.makeBackup(t)
	m.Migrate = func(_ context.Context, dir, id string) error {
		db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
		if err != nil {
			return err
		}
		defer db.Close()
		var trigger string
		if err := db.QueryRow("SELECT sql FROM sqlite_schema WHERE name='download_route_immutable'").Scan(&trigger); err != nil {
			return err
		}
		_, err = db.Exec("DROP TRIGGER download_route_immutable; UPDATE download_job SET route=?; "+trigger, legacyTestRoute("replaced"))
		return err
	}
	if _, err := m.Upgrade(ctx); err == nil || !strings.Contains(err.Error(), "download_job history changed") || !errors.Is(CheckDispatch(m.Target), ErrMaintenance) {
		t.Fatal("upgrade accepted a rewritten nonempty route")
	}
	if _, err := os.Stat(filepath.Join(m.Target, maintenanceDir, manifestName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("untrusted bindings were sealed")
	}
}

func TestReconcileRestoredV3UnboundJobs(t *testing.T) {
	ctx := context.Background()
	const requested = `INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
 VALUES('tv',7,1,1,'1080p','requested',2,3,'manual');`
	for _, tc := range []struct {
		name, changes string
		allow         bool
	}{
		{"requested", "", true},
		{"searching", "UPDATE download_job SET state='searching' WHERE id=2", true},
		{"waiting for capacity", "UPDATE download_job SET state='waiting',resume_state='requested',wait_reason='capacity',next_attempt_at=30 WHERE id=2", true},
		{"waiting for search", "UPDATE download_job SET state='waiting',resume_state='searching',wait_reason='capacity_candidate',next_attempt_at=30 WHERE id=2", true},
		{"nonzero generation", "UPDATE download_job SET attempt_no=1 WHERE id=2", false},
		{"queued without attempt", "UPDATE download_job SET state='queued' WHERE id=2", false},
		{"pending receipt", "UPDATE download_job SET state='waiting',resume_state='queued',wait_reason='add_unknown',next_attempt_at=30 WHERE id=2", false},
		{"conflicting state", "UPDATE download_job SET state='waiting',resume_state='searching',wait_reason='external_conflict',next_attempt_at=30 WHERE id=2", false},
		{"other active instance", `INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization,attempt_no)
 VALUES('tv',7,1,3,'1080p','queued',2,3,'manual',1);
 INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,submission_state,created_at,updated_at)
 VALUES(3,1,'bt','retired','pending',1,2)`, false},
		{"other uncertain job", `INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,submission_state,created_at,updated_at)
 VALUES(1,1,'bt','original','unknown',1,2)`, false},
		{"mixed evidence", `INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
 VALUES('tv',7,1,3,'1080p','downloading',2,3,'manual')`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := maintenanceFixture(t, 3)
			const source = `bt:
  - key: original
    url: https://index.example
    downloader:
      kind: qbittorrent
      url: https://downloads.example
      save_path: /downloads
      category: tv
`
			if err := os.WriteFile(filepath.Join(src.Dir, rules.SourcesFile), []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			legacyBindingSQL(t, src.Dir, requested+tc.changes)
			m := src.makeBackup(t)
			if _, err := m.Restore(ctx); err != nil {
				t.Fatal(err)
			}
			before := registryDigests(t, filepath.Join(m.Dir, "registry.db"))
			m.Dir = m.Target
			if _, err := m.Reconcile(ctx, clearReview); !errors.Is(err, ErrMaintenance) {
				t.Fatal("released without a verified legacy mapping")
			}
			m.ResolveLegacyBT = func(s *rules.Snapshot) (LegacyBTResolver, error) {
				if s.Dir != m.Dir || string(s.Files[rules.SourcesFile]) != source {
					return nil, errors.New("wrong configuration")
				}
				return func(a *registry.DownloadAttempt) (string, error) {
					if a != nil && a.DownloaderInstanceID != "original" {
						return "", errors.New("wrong instance")
					}
					return "original", nil
				}, nil
			}
			pending := clearReview
			pending.Downloaders = "accepted"
			if _, err := m.Reconcile(ctx, pending); !errors.Is(err, ErrMaintenance) {
				t.Fatal("external acceptance ignored")
			}
			report, err := m.Reconcile(ctx, clearReview)
			if tc.allow {
				if err != nil || report.Registry.Unbound != 1 || report.Registry.Version != 3 || CheckDispatch(m.Dir) != nil {
					t.Fatal("unsubmitted legacy job was not released with its original history", err)
				}
			} else if !errors.Is(err, ErrMaintenance) || !errors.Is(CheckDispatch(m.Dir), ErrMaintenance) {
				t.Fatal("unproven legacy work released", err)
			}
			if !maps.Equal(before, registryDigests(t, filepath.Join(m.Dir, "registry.db"))) {
				t.Fatal("reconciliation changed the restored database")
			}
		})
	}
}
