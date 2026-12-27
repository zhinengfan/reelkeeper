package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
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
						return "first", nil
					}
					return a.DownloaderInstanceID, nil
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
			if err != nil || len(jobs) != 3 || jobs[0].Route != "" || jobs[1].Route != "first" ||
				jobs[2].Route != "second" || jobs[2].Version != 1 || jobs[2].UpdatedAt != 3 {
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
	resolve := func(*registry.DownloadAttempt) (string, error) { return "bound", nil }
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
	legacyBindingSQL(t, src.Dir, "UPDATE download_job SET route='original'")
	m := src.makeBackup(t)
	m.Migrate = func(_ context.Context, dir, id string) error {
		legacyBindingSQL(t, dir, "DROP TRIGGER download_route_immutable; UPDATE download_job SET route='replaced'")
		return nil
	}
	if _, err := m.Upgrade(ctx); err == nil || !strings.Contains(err.Error(), "download_job history changed") || !errors.Is(CheckDispatch(m.Target), ErrMaintenance) {
		t.Fatal("upgrade accepted a rewritten nonempty route")
	}
	if _, err := os.Stat(filepath.Join(m.Target, maintenanceDir, manifestName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("untrusted bindings were sealed")
	}
}
