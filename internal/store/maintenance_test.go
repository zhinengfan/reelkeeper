package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func maintenanceFixture(t *testing.T, version int) Maintenance {
	t.Helper()
	root := t.TempDir()
	m := Maintenance{
		Dir: filepath.Join(root, "source"), Target: filepath.Join(root, "backup"),
		MediaRoot: filepath.Join(root, "media"), ProgramVersion: "v1.2.3",
	}
	for _, dir := range []string{m.Dir, m.MediaRoot} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(m.Dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if version < 3 {
		initLegacyTables(t, db)
	} else {
		for _, table := range schemaStatements {
			if _, err := db.Exec(table.statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	if version >= 2 {
		for _, stmt := range downloadV2 {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	if version >= 3 {
		if _, err := db.Exec(downloadV3); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO title(tmdb_id,media_type,state) VALUES(7,'tv','watching');
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
VALUES ('tv',7,1,2,'1080p','completed',1,1,'manual')`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.Dir, "sources.yaml"), []byte("fntv:\n  media_root: "+m.MediaRoot+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m Maintenance) makeBackup(t *testing.T) Maintenance {
	t.Helper()
	report, err := m.Backup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.MigrationID == "" || report.ProgramVersion != m.ProgramVersion || report.Registry.Titles != 1 || report.Registry.Jobs == 0 || report.ConfigRevision == "" {
		t.Fatalf("incomplete backup: %+v", report)
	}
	m.MigrationID = report.MigrationID
	m.Dir, m.Target = m.Target, filepath.Join(filepath.Dir(m.Dir), "isolated")
	if !errors.Is(CheckDispatch(m.Dir), ErrMaintenance) {
		t.Fatal("backup allows dispatch")
	}
	return m
}

func TestMaintenanceIsolatedRecovery(t *testing.T) {
	ctx := context.Background()
	for _, v := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			source := maintenanceFixture(t, v)
			m := source.makeBackup(t)
			restored, err := m.Restore(ctx)
			if err != nil || restored.Registry.Version != v || restored.MigrationID != m.MigrationID {
				t.Fatalf("restore: %+v %v", restored, err)
			}
			if _, err := m.Restore(ctx); !errors.Is(err, os.ErrExist) {
				t.Fatalf("existing recovery overwritten: %v", err)
			}
			review := m
			review.Dir = m.Target
			if !errors.Is(CheckDispatch(review.Dir), ErrMaintenance) {
				t.Fatal("external work may have started since backup")
			}
			path := filepath.Join(review.Dir, "registry.db")
			requireWriteRefusal(t, path, ErrMaintenance)
			clear := MaintenanceReview{Downloaders: "clear", Drives: "clear", Selections: "clear", Files: "clear"}
			pending := clear
			pending.Downloaders = "accepted"
			if _, err := review.Reconcile(ctx, pending); !errors.Is(err, ErrMaintenance) {
				t.Fatalf("accepted external task released: %v", err)
			}
			if !errors.Is(CheckDispatch(review.Dir), ErrMaintenance) {
				t.Fatal("dispatch allowed after unresolved review")
			}
			if _, err := review.Reconcile(ctx, clear); err != nil || CheckDispatch(review.Dir) != nil {
				t.Fatalf("explicit resolution failed: %v", err)
			}
			requireWriteRefusal(t, path, ErrSchemaIncompatible)
			m.Target = filepath.Join(filepath.Dir(m.Target), "upgraded")
			upgraded, err := m.Upgrade(ctx)
			if err != nil || upgraded.Registry.Version != 4 || upgraded.Registry.Jobs != 1 || upgraded.Registry.Titles != 1 {
				t.Fatalf("upgrade: %+v %v", upgraded, err)
			}
			requireWriteRefusal(t, filepath.Join(m.Target, "registry.db"), ErrMaintenance)
			events, err := OpenReadOnly(filepath.Join(m.Target, "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			history, err := events.EventsSince(ctx, 0, 1)
			events.Close()
			if err != nil || len(history) != 1 || history[0].Payload == nil || !strings.Contains(*history[0].Payload, m.MigrationID) || !strings.Contains(*history[0].Payload, upgraded.ConfigRevision) {
				t.Fatal("upgraded registry is missing its configuration revision or migration ID")
			}
			for _, dir := range []string{source.Dir, m.Dir} {
				report, err := InspectUpgrade(ctx, filepath.Join(dir, "registry.db"), "")
				if err != nil || report.Version != v {
					t.Fatalf("original schema changed: %+v %v", report, err)
				}
			}
			if err := CheckDispatch(source.Dir); err != nil {
				t.Fatalf("source changed: %v", err)
			}
		})
	}
}

func TestMaintenancePrivateRecords(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	ref, err := (config.Credentials{DataDir: source.Dir}).Save("tmdb", map[string]string{"api_key": "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.Dir, "sources.yaml"), []byte("tmdb_credential: "+ref+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	data := []byte("fictional payload")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	file := filepath.Join("downloads", "private", digest+".payload")
	if err := os.MkdirAll(filepath.Join(source.Dir, filepath.Dir(file)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.Dir, file), data, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(source.Dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;
INSERT INTO download_attempt(job_id,generation,payload_ref,payload_sha256,downloader_kind,downloader_instance_id,submission_state,created_at,updated_at)
VALUES(1,1,?,?,'bt','original','confirmed',1,1)`, filepath.Join(source.Dir, file), digest); err != nil {
		t.Fatal(err)
	}
	m := source.makeBackup(t)
	if _, err := os.Lstat(filepath.Join(m.Dir, "credentials", ref)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private key copied into backup")
	}
	if _, err := m.Restore(ctx); !errors.Is(err, ErrMaintenanceKeys) {
		t.Fatalf("missing key accepted: %v", err)
	}
	m.KeysFrom = t.TempDir()
	if err := os.Rename(filepath.Join(source.Dir, "credentials"), filepath.Join(m.KeysFrom, "credentials")); err != nil {
		t.Fatal(err)
	}
	report, err := m.Restore(ctx)
	if err != nil || report.Registry.Attempts != 1 {
		t.Fatalf("missing WAL commit: %+v %v", report, err)
	}
	if key, err := (config.Credentials{DataDir: m.Target}).Value("tmdb", ref, "api_key", ""); err != nil || key != "fixture-only" {
		t.Fatal("private key not restored")
	}
	if err := os.WriteFile(filepath.Join(m.Target, file), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	m.Dir = m.Target
	if _, err := m.Verify(ctx); err == nil {
		t.Fatal("damaged payload accepted")
	}
}

func TestMaintenanceNeverApprovesAnInterruptedUpgrade(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	m := source.makeBackup(t)
	m.Migrate = func(ctx context.Context, dir, id string) error {
		if id != m.MigrationID || !errors.Is(CheckDispatch(dir), ErrMaintenance) {
			t.Fatal("configuration migration was not isolated")
		}
		if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte("partial: true\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return context.Canceled
	}
	if _, err := m.Upgrade(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("interruption ignored: %v", err)
	}
	failed := m
	failed.Dir = m.Target
	if _, err := failed.Reconcile(ctx, MaintenanceReview{"clear", "clear", "clear", "clear"}); err == nil {
		t.Fatal("partially upgraded target accepted")
	}
	if !errors.Is(CheckDispatch(failed.Dir), ErrMaintenance) {
		t.Fatal("interrupted migration unblocked")
	}
	requireWriteRefusal(t, filepath.Join(failed.Dir, "registry.db"), ErrMaintenance)
	m.Target = filepath.Join(filepath.Dir(m.Dir), "recovered")
	report, err := m.Restore(ctx)
	if err != nil || report.Registry.Version != 3 {
		t.Fatal(report, err)
	}
	for _, dir := range []string{source.Dir, m.Dir, m.Target} {
		body, err := os.ReadFile(filepath.Join(dir, "sources.yaml"))
		if err != nil || !strings.Contains(string(body), "media_root:") {
			t.Fatal("old configuration lost")
		}
	}
}

func TestMaintenanceSealsStagedConfiguration(t *testing.T) {
	ctx := context.Background()
	m := maintenanceFixture(t, 3).makeBackup(t)
	var revision string
	m.Migrate = func(ctx context.Context, dir, id string) error {
		base, err := rules.ReadSnapshot(dir)
		if err != nil {
			return err
		}
		updates := map[string][]byte{rules.RulesFile: []byte("routing: []\n")}
		revision, err = rules.CommitDocuments(ctx, base, updates, id, func(candidate string) error {
			_, err := rules.ReadSnapshot(candidate)
			return err
		})
		return err
	}
	report, err := m.Upgrade(ctx)
	if err != nil || revision == "" || report.ConfigRevision != revision || report.MigrationID != m.MigrationID {
		t.Fatal("upgrade did not seal the published rule revision", err)
	}
	if _, err := os.Lstat(filepath.Join(m.Dir, rules.RulesFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staging changed the original backup")
	}
	m.Dir = m.Target
	if _, err := m.Verify(ctx); err != nil || !errors.Is(CheckDispatch(m.Dir), ErrMaintenance) {
		t.Fatal("configuration commit bypassed reconciliation", err)
	}
}

func TestMaintenanceRequiresLegacyMappingBeforeSeal(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	legacy := []byte("fntv:\n  media_root: " + source.MediaRoot + "\nbt:\n  - key: ''\n  - key: duplicate\n  - key: duplicate\n")
	if err := os.WriteFile(filepath.Join(source.Dir, "sources.yaml"), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	m := source.makeBackup(t)
	if _, err := m.Upgrade(ctx); !errors.Is(err, ErrMaintenance) || !errors.Is(CheckDispatch(m.Target), ErrMaintenance) {
		t.Fatal("unmapped legacy configuration was activated")
	}
	m.Target = filepath.Join(filepath.Dir(m.Dir), "revert")
	if _, err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(m.Target, "sources.yaml")); err != nil || string(body) != string(legacy) {
		t.Fatal("recovery discarded the original legacy entries")
	}
}

func TestMaintenanceRejectsWrongTargetAndTampering(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	m := source.makeBackup(t)
	for _, change := range []func(*Maintenance){
		func(v *Maintenance) { v.MigrationID = "wrong" },
		func(v *Maintenance) { v.ProgramVersion = "v2.0" },
		func(v *Maintenance) { v.MediaRoot = t.TempDir() },
		func(v *Maintenance) { v.Target = filepath.Join(v.Dir, "nested") },
		func(v *Maintenance) { v.Target = filepath.Join(source.Dir, "nested") },
		func(v *Maintenance) { v.Target = filepath.Join(v.MediaRoot, "nested") },
	} {
		wrong := m
		change(&wrong)
		if _, err := wrong.Restore(ctx); err == nil {
			t.Errorf("accepted wrong target or version")
		}
		if _, err := os.Lstat(wrong.Target); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("created a refused target")
		}
	}
	if err := os.WriteFile(filepath.Join(m.Dir, "new.yaml"), []byte("unexpected"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Restore(ctx); err == nil {
		t.Fatal("unexpected configuration accepted")
	}
}

func TestMaintenanceRetainsConflictsAndProofs(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	db, err := sql.Open("sqlite", filepath.Join(source.Dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
 VALUES('tv',7,1,1,'720p','queued',1,1,'manual'),('tv',7,1,1,'1080p','queued',1,1,'manual');
 INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,submission_state,external_id,created_at,updated_at)
 VALUES(2,1,'bt','','unknown','shared',1,1),(3,1,'bt','other','submitted','shared',1,1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(candidate, []byte("rules: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := rules.PlanDocument(source.Dir, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rules.CommitPlan(plan, "test"); err != nil {
		t.Fatal(err)
	}
	m := source.makeBackup(t)
	r, err := m.Upgrade(ctx)
	if err != nil || len(r.Registry.Conflicts) != 1 || r.Registry.Unidentified != 1 || r.Registry.Unknown != 2 || r.Registry.Jobs != 3 || r.Registry.SharedHashes != 1 ||
		len(r.Registry.ExternalWork) != 2 || r.Registry.ExternalWork[1].JobID != 3 || r.Registry.ExternalWork[1].Instance != "other" {
		t.Fatalf("lost history: %+v %v", r, err)
	}
	m.Dir = m.Target
	if _, err := m.Reconcile(ctx, MaintenanceReview{"clear", "clear", "clear", "clear"}); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("conflicts released: %v", err)
	}
	if backups, err := rules.ListBackups(m.Dir, rules.RulesFile); err != nil || len(backups) != 1 || !backups[0].Missing {
		t.Fatalf("lost rule backup proof: %+v %v", backups, err)
	}
}

func TestMaintenanceInvalidSources(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"wrong-root", "outside-file", "symlink", "trigger", "orphan", "payload", "missing-key", "unsupported"} {
		t.Run(name, func(t *testing.T) {
			m := maintenanceFixture(t, 3)
			db, err := sql.Open("sqlite", filepath.Join(m.Dir, "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			switch name {
			case "wrong-root":
				m.MediaRoot = t.TempDir()
			case "outside-file":
				_, err = db.Exec("INSERT INTO artifact(kind,path) VALUES('mp4',?)", filepath.Join(t.TempDir(), "outside.mp4"))
			case "symlink":
				err = os.Symlink(m.MediaRoot, filepath.Join(m.Dir, "downloads"))
			case "trigger":
				_, err = db.Exec("DROP TRIGGER download_job_grant; CREATE TRIGGER download_job_grant BEFORE INSERT ON download_job BEGIN SELECT 1; END")
			case "orphan":
				_, err = db.Exec("INSERT INTO download_attempt_episode(attempt_id,season,episode,state,updated_at) VALUES(88,1,2,'planned',1)")
			case "payload":
				digest := strings.Repeat("0", 64)
				private := filepath.Join(m.Dir, "downloads", "private")
				if err := os.MkdirAll(private, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(private, digest+".payload"), []byte("wrong"), 0600); err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec(`INSERT INTO download_attempt(job_id,generation,payload_ref,payload_sha256,created_at,updated_at)
 VALUES(1,1,?,?,1,1)`, digest+".payload", digest)
			case "missing-key":
				err = os.WriteFile(filepath.Join(m.Dir, "sources.yaml"), []byte("tmdb_credential: "+strings.Repeat("a", 32)+"\n"), 0600)
			case "unsupported":
				_, err = db.Exec("PRAGMA user_version=5")
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Backup(ctx); err == nil {
				t.Fatal("invalid source accepted")
			}
			if _, err := os.Stat(m.Target); err == nil && !errors.Is(CheckDispatch(m.Target), ErrMaintenance) {
				t.Fatal("partial copy is dispatchable")
			}
		})
	}
}

func TestMaintenanceRejectsAlteredUpgradeHistory(t *testing.T) {
	m := maintenanceFixture(t, 3).makeBackup(t)
	m.Migrate = func(ctx context.Context, dir, id string) error {
		db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
		if err != nil {
			return err
		}
		defer db.Close()
		_, err = db.ExecContext(ctx, "UPDATE download_job SET episode=3 WHERE id=1")
		return err
	}
	if _, err := m.Upgrade(context.Background()); err == nil || !errors.Is(CheckDispatch(m.Target), ErrMaintenance) {
		t.Fatal("replaced episode authorized by unchanged row counts")
	}
}

func TestMaintenanceSharedCopy(t *testing.T) {
	ctx := context.Background()
	m := maintenanceFixture(t, 3).makeBackup(t)
	for _, rel := range []string{".", "registry.db", "sources.yaml", maintenanceDir, filepath.Join(maintenanceDir, manifestName)} {
		if err := os.Chmod(filepath.Join(m.Dir, rel), 0777); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	m.Dir = m.Target
	if err := os.Chmod(filepath.Join(m.Dir, maintenanceDir), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(m.Dir, maintenanceDir, manifestName), 0700); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(CheckDispatch(m.Dir), ErrMaintenance) {
		t.Fatal("sharing released maintenance barrier")
	}
	clear := MaintenanceReview{Downloaders: "clear", Drives: "clear", Selections: "clear", Files: "clear"}
	if _, err := m.Reconcile(ctx, clear); err != nil {
		t.Fatal(err)
	}
	if err := CheckDispatch(m.Dir); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceSealedCopy(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"config", "marker", "sidecar", "root-replaced", "symlink", "swap-id"} {
		t.Run(name, func(t *testing.T) {
			m := maintenanceFixture(t, 3).makeBackup(t)
			var err error
			switch name {
			case "config":
				err = os.WriteFile(filepath.Join(m.Dir, "sources.yaml"), []byte("# changed"), 0600)
			case "marker":
				err = os.Truncate(filepath.Join(m.Dir, ".rk-maintenance", "manifest.json"), 0)
			case "sidecar":
				err = os.WriteFile(filepath.Join(m.Dir, "registry.db-wal"), []byte("untrusted"), 0600)
			case "root-replaced":
				if err := os.Rename(m.MediaRoot, m.MediaRoot+".original"); err != nil {
					t.Fatal(err)
				}
				err = os.Mkdir(m.MediaRoot, 0700)
			case "symlink":
				db := filepath.Join(m.Dir, "registry.db")
				if err := os.Rename(db, db+".original"); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(db+".original", db)
			case "swap-id":
				file := filepath.Join(m.Dir, ".rk-maintenance", "manifest.json")
				raw, readErr := os.ReadFile(file)
				if readErr != nil {
					t.Fatal(readErr)
				}
				newID := strings.Repeat("b", 64)
				err = os.WriteFile(file, []byte(strings.Replace(string(raw), m.MigrationID, newID, 1)), 0600)
				m.MigrationID = newID
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Restore(ctx); err == nil {
				t.Fatal("tampered backup accepted")
			}
			if _, err := os.Lstat(m.Target); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("target created before verification")
			}
		})
	}
}

func TestMaintenanceOneWriterPerTarget(t *testing.T) {
	ctx := context.Background()
	m := maintenanceFixture(t, 3).makeBackup(t)
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { _, err := m.Restore(ctx); results <- err }()
	}
	a, b := <-results, <-results
	if !(a == nil && errors.Is(b, os.ErrExist) || b == nil && errors.Is(a, os.ErrExist)) {
		t.Fatalf("competing restores: %v, %v", a, b)
	}
	m.Dir = m.Target
	if _, err := m.Verify(ctx); err != nil || !errors.Is(CheckDispatch(m.Dir), ErrMaintenance) {
		t.Fatal("conflicting restore changed the winning copy or its barrier", err)
	}
}

func TestMaintenanceDispatchRejectsRegistryAlias(t *testing.T) {
	m := maintenanceFixture(t, 3).makeBackup(t)
	alias := t.TempDir()
	if err := os.Symlink(filepath.Join(m.Dir, "registry.db"), filepath.Join(alias, "registry.db")); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(CheckDispatch(alias), ErrMaintenance) {
		t.Fatal("an alias bypassed the dispatch barrier")
	}
}

func TestMaintenanceUnknownDriveReceipt(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	if err := upgradeFixture(t, filepath.Join(source.Dir, "registry.db"), 3); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(source.Dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	receipt := []byte("simulated transfer receipt")
	digest := fmt.Sprintf("%x", sha256.Sum256(receipt))
	private := filepath.Join(source.Dir, "downloads", "private")
	if err := os.MkdirAll(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, digest+".payload"), receipt, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,submission_state,created_at,updated_at)
 VALUES(1,1,'pan','drive','confirmed',1,1);
 INSERT INTO download_delivery(attempt_id,phase,state,receipt_ref,receipt_sha256,updated_at)
 VALUES(1,'transfer','unknown',?,?,1)`, digest+".payload", digest); err != nil {
		t.Fatal(err)
	}
	m := source.makeBackup(t)
	report, err := m.Restore(ctx)
	if err != nil || report.Registry.PendingDeliveries != 1 || len(report.Registry.ExternalWork) != 1 {
		t.Fatal("open drive transfer missing from the recovery checklist", err)
	}
	upgrade := m
	upgrade.Target = filepath.Join(filepath.Dir(m.Target), "upgrade")
	upgrade.Migrate = func(ctx context.Context, dir, id string) error {
		staged, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
		if err != nil {
			return err
		}
		defer staged.Close()
		_, err = staged.ExecContext(ctx, "UPDATE download_delivery SET state='confirmed'")
		return err
	}
	if _, err := upgrade.Upgrade(ctx); err == nil || !errors.Is(CheckDispatch(upgrade.Target), ErrMaintenance) {
		t.Fatal("upgrade accepted a rewritten transfer receipt")
	}
	m.Dir = m.Target
	if _, err := m.Reconcile(ctx, MaintenanceReview{"clear", "clear", "clear", "clear"}); !errors.Is(err, ErrMaintenance) {
		t.Fatal("unconfirmed transfer released")
	}
}

func TestLostRegistryStopsNewWrites(t *testing.T) {
	for _, name := range []string{"registry.db-wal", "registry.db-shm", "registry.db-journal", "db-snapshots", "downloads", maintenanceDir} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "registry.db")
			remnant := filepath.Join(dir, name)
			want := ErrRegistryLost
			if name == maintenanceDir {
				want = ErrMaintenance
			}
			if strings.HasPrefix(name, "registry.db-") {
				if err := os.WriteFile(remnant, []byte("untouched"), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(remnant, 0700); err != nil {
				t.Fatal(err)
			}
			if name == "downloads" {
				if err := CheckDispatch(dir); err != nil {
					t.Fatal("empty download directory blocked first setup", err)
				}
				if err := os.Mkdir(filepath.Join(remnant, "private"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := CheckDispatch(dir); !errors.Is(err, want) {
				t.Errorf("dispatch without original registry: %v", err)
			}
			if st, err := Open(path); err == nil {
				st.Close()
				t.Fatal("created a replacement registry")
			}
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("database created during check")
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != name {
				t.Fatal("changed original files")
			}
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := CheckDispatch(dir); !errors.Is(err, want) {
				t.Errorf("empty registry with old data: %v", err)
			}
		})
	}
}

func TestMaintenanceUsesDeployedLibraryAddress(t *testing.T) {
	ctx := context.Background()
	source := maintenanceFixture(t, 3)
	const endpoint = "https://screen.example/library"
	vault := config.Credentials{DataDir: source.Dir}
	scope := config.FNTVConfig{Base: endpoint}.Scope()
	ref, err := vault.Save(scope, map[string]string{"token": "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := "fntv:\n  credential_ref: " + ref + "\n"
	if err := os.WriteFile(filepath.Join(source.Dir, rules.SourcesFile), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FNTV_BASE", "https://SCREEN.example/library/")
	m := source.makeBackup(t)
	m.KeysFrom = source.Dir
	for _, wrong := range []string{"", "https://elsewhere.example/library", endpoint + "/other"} {
		t.Setenv("FNTV_BASE", wrong)
		if _, err := m.Restore(ctx); !errors.Is(err, ErrMaintenanceKeys) {
			t.Fatal("restored credentials to a different endpoint", err)
		}
		if _, err := os.Stat(m.Target); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("created a target before checking library credentials")
		}
	}
	t.Setenv("FNTV_BASE", endpoint)
	if _, err := m.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	m.Dir = m.Target
	if _, err := m.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FNTV_BASE", "https://elsewhere.example")
	if _, err := m.Verify(ctx); !errors.Is(err, ErrMaintenanceKeys) {
		t.Fatal("approved a copy with the wrong library endpoint", err)
	}
}
