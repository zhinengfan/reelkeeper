package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

var (
	ErrRegistryLost    = errors.New("registry.db is missing or empty but earlier data remains. Check the config volume and recover the original registry before starting")
	ErrMaintenance     = errors.New("dispatch paused for maintenance: verify the isolated copy and reconcile external work first")
	ErrMaintenanceKeys = errors.New("missing or mismatched private credentials: supply the original private data directory")
	errMaintenanceCopy = errors.New("incomplete or changed maintenance copy: keep dispatch paused and use a fresh target")
	errMaintenanceRoot = errors.New("media root is unavailable or does not match the configuration and registry")
	programID          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$`)
)

const (
	maintenanceDir = ".rk-maintenance"
	manifestName   = "manifest.json"
	approvalName   = "reviewed"
)

type Maintenance struct {
	Dir, Target, MediaRoot, ProgramVersion, MigrationID, KeysFrom string
	// Migrate updates the staged configuration and bindings under the same
	// dispatch barrier as the schema upgrade. The source is never writable.
	Migrate func(ctx context.Context, dir, migrationID string) error
	// ResolveLegacyBT checks the sealed configuration without migrating a restored v3 copy.
	ResolveLegacyBT func(*rules.Snapshot) (LegacyBTResolver, error)
}

type MaintenanceReview struct {
	Downloaders string `json:"downloaders"`
	Drives      string `json:"drives"`
	Selections  string `json:"selections"`
	Files       string `json:"files"`
}

type MaintenanceReport struct {
	MigrationID     string            `json:"migration_id"`
	Operation       string            `json:"operation"`
	ProgramVersion  string            `json:"original_program_version"`
	CreatedAt       time.Time         `json:"backup_time"`
	ConfigRevision  string            `json:"config_revision"`
	Registry        Preflight         `json:"registry"`
	CredentialCount int               `json:"private_keys"`
	Review          MaintenanceReview `json:"external_review"`
}

type maintenanceManifest struct {
	MaintenanceReport
	MediaRoot   string            `json:"media_root"`
	MediaDevice uint64            `json:"media_device"`
	MediaInode  uint64            `json:"media_inode"`
	OriginalDir string            `json:"original_directory"`
	Files       map[string]string `json:"files"`
	Keys        map[string]string `json:"credential_digests"`
	Digest      string            `json:"sha256"`
}

// CheckDispatch is safe inside a reservation transaction. The barrier is
// created before the database. Only an explicit review links the sealed
// manifest to the approval name, so interruption never implies approval.
func CheckDispatch(dataDir string) error {
	err := CheckStartup(context.Background(), dataDir)
	if errors.Is(err, errWrongVersion) {
		// Offline maintenance also checks the barrier on legacy registries.
		return nil
	}
	return err
}

func checkDispatchBarrier(ctx context.Context, dataDir string) error {
	if strings.TrimSpace(dataDir) == "" {
		return ErrMaintenance
	}
	return checkDispatchFile(ctx, filepath.Join(dataDir, "registry.db"), true)
}

// CheckConfigWrite covers commands that can update files without opening a writer.
func CheckConfigWrite(ctx context.Context, dir string) error {
	if err := checkDispatchBarrier(ctx, dir); err != nil {
		return err
	}
	return checkVersionBeforeWrite(ctx, filepath.Join(dir, "registry.db"))
}

// CheckStartup blocks lost registries and version mismatches. Commands still
// diagnose missing columns and unreadable files, and playback can degrade.
func CheckStartup(ctx context.Context, dir string) error {
	if err := checkDispatchBarrier(ctx, dir); err != nil {
		return err
	}
	err := checkVersionBeforeWrite(ctx, filepath.Join(dir, "registry.db"))
	if errors.Is(err, errWrongVersion) || errors.Is(err, ErrRegistryLost) {
		return err
	}
	return nil
}

func checkDispatchFile(ctx context.Context, path string, beforeOpen bool) error {
	// A symlink to the database alone would leave its barrier behind.
	db, err := os.Lstat(path)
	if err == nil {
		if !db.Mode().IsRegular() {
			return ErrMaintenance
		}
		rklog.WarnDocumentPermissions("registry", db.Mode())
	} else if !beforeOpen || !errors.Is(err, os.ErrNotExist) {
		return ErrMaintenance
	}
	control := filepath.Join(filepath.Dir(path), maintenanceDir)
	info, err := os.Lstat(control)
	if errors.Is(err, os.ErrNotExist) {
		if db == nil || db.Size() == 0 {
			return checkNewRegistry(ctx, path)
		}
		return nil
	}
	if err != nil || db == nil || db.Size() == 0 || !info.IsDir() {
		return ErrMaintenance
	}
	rklog.WarnPermissions("maintenance", info.Mode())
	checked, err := os.Lstat(filepath.Join(control, approvalName))
	if err != nil || !checked.Mode().IsRegular() {
		return ErrMaintenance
	}
	rklog.WarnPermissions("maintenance", checked.Mode())
	manifest, err := os.Lstat(filepath.Join(control, manifestName))
	if err != nil || !os.SameFile(checked, manifest) {
		return ErrMaintenance
	}
	return nil
}

func checkNewRegistry(ctx context.Context, path string) error {
	if err := checkRegistryHistory(path, false); err != nil {
		return err
	}
	// Once SQLite has a first page, its sidecars can belong to an active
	// initialization. The read-only version probe sees committed WAL pages.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		db, statErr := os.Lstat(path)
		if statErr != nil || !db.Mode().IsRegular() {
			return ErrRegistryLost
		}
		if db.Size() > 0 {
			return nil
		}
		if suffix != "-journal" || err != nil || !info.Mode().IsRegular() {
			return ErrRegistryLost
		}
		return waitForFirstPage(ctx, path, db)
	}
	return nil
}

func checkRegistryHistory(path string, hasHeader bool) error {
	if filepath.Base(path) != "registry.db" {
		return nil
	}
	dir := filepath.Dir(path)
	for _, name := range []string{"db-snapshots", "downloads"} {
		root := filepath.Join(dir, name)
		info, err := os.Lstat(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		// A failed backup of a header-only database can leave an empty
		// snapshot directory. A missing or zero-byte file cannot.
		if err != nil || !info.IsDir() || name == "db-snapshots" && !hasHeader {
			return ErrRegistryLost
		}
		if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
			return ErrRegistryLost
		}
	}
	// Disabled timers and a failed first snapshot can predate the registry.
	raw, err := readPrivateRecord(filepath.Join(dir, "runtime-health", "current.json"), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var h struct {
		Snapshot      health.Times   `json:"snapshot"`
		Stages        []health.Times `json:"stages"`
		VerifiedFiles []string       `json:"verified_files"`
	}
	if err != nil || json.Unmarshal(raw, &h) != nil || h.Snapshot.LastSuccessAt > 0 ||
		h.Snapshot.LastCompleteAt > 0 || len(h.VerifiedFiles) > 0 {
		return ErrRegistryLost
	}
	for _, stage := range h.Stages {
		if stage.LastSuccessAt > 0 {
			return ErrRegistryLost
		}
	}
	return nil
}

// SQLite can create a rollback journal before committing the first page.
// A vanished journal alone never justifies recreating a missing database.
func waitForFirstPage(ctx context.Context, path string, empty os.FileInfo) error {
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
		db, err := os.Lstat(path)
		if err != nil || !os.SameFile(empty, db) {
			return ErrRegistryLost
		}
		if db.Size() > 0 {
			return nil
		}
	}
	return ErrRegistryLost
}

func (s *Store) CheckDispatch() error {
	return checkWritableRegistry(context.Background(), s.path, false)
}

func checkWritableRegistry(ctx context.Context, path string, beforeOpen bool) error {
	if isMemoryPath(path) {
		return nil
	}
	if strings.HasPrefix(path, "file:") {
		u, err := url.Parse(path)
		if err != nil || u.Host != "" && u.Host != "localhost" {
			return ErrMaintenance
		}
		path = u.Path
		if u.Opaque != "" {
			path, err = url.PathUnescape(u.Opaque)
		}
		if err != nil || path == "" {
			return ErrMaintenance
		}
	}
	if err := checkDispatchFile(ctx, path, beforeOpen); err != nil || !beforeOpen {
		return err
	}
	return checkVersionBeforeWrite(ctx, path)
}

func (m Maintenance) Backup(ctx context.Context) (MaintenanceReport, error) {
	var out MaintenanceReport
	dir, err := maintenanceSource(m.Dir, false)
	if err != nil {
		return out, err
	}
	if !programID.MatchString(m.ProgramVersion) || m.ProgramVersion == "unknown" || m.ProgramVersion == "dev" {
		return out, errors.New("provide the original program version or commit")
	}
	root, err := libraryfile.NewRootGuard(m.MediaRoot)
	if err != nil {
		return out, errMaintenanceRoot
	}
	// All writers must be stopped. Reuse an existing rules lock without
	// creating files in a directory that has only ever been read.
	if info, err := os.Lstat(filepath.Join(dir, rules.LockName)); err == nil {
		if !info.Mode().IsRegular() {
			return out, errMaintenanceCopy
		}
		lock, err := rules.LockDirContext(ctx, dir)
		if err != nil {
			return out, err
		}
		defer lock.Unlock()
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	if err := CheckDispatch(dir); err != nil {
		return out, err
	}
	manifest := maintenanceManifest{
		MaintenanceReport: MaintenanceReport{
			Operation: "backup", ProgramVersion: m.ProgramVersion, CreatedAt: time.Now().UTC(),
			Review: MaintenanceReview{"pending", "pending", "pending", "pending"},
		},
		MediaRoot: root.Lexical(), OriginalDir: dir,
	}
	before, err := maintenanceInputs(dir)
	if err != nil {
		return out, err
	}
	snap, err := manifest.inspect(ctx, dir)
	if err != nil {
		return out, err
	}
	keys, err := maintenanceKeys(ctx, dir, snap.sources, "")
	if err != nil {
		return out, err
	}
	target, err := newMaintenanceTarget(m.Target, dir, root.Real())
	if err != nil {
		return out, err
	}
	if err := backupMaintenanceDB(ctx, dir, target); err != nil {
		return out, err
	}
	files, err := maintenanceFiles(ctx, dir, target, false)
	if err != nil {
		return out, err
	}
	if err := root.Check(); err != nil {
		return out, errMaintenanceRoot
	}
	after, err := maintenanceInputs(dir)
	if err != nil || !maps.EqualFunc(before, after, unchangedSidecar) {
		return out, errors.New("registry or configuration changed during backup. Stop writers and use a fresh target")
	}
	manifest.MediaDevice, manifest.MediaInode, _ = root.Identity()
	manifest.Keys, manifest.CredentialCount = keys, len(keys)
	manifest.Files = files
	manifest.Registry, manifest.ConfigRevision = snap.registry, snap.revision
	return manifest.seal(ctx, target)
}

func (m Maintenance) Restore(ctx context.Context) (MaintenanceReport, error) {
	return m.stage(ctx, "restore")
}

func (m Maintenance) Upgrade(ctx context.Context) (MaintenanceReport, error) {
	return m.stage(ctx, "upgrade")
}

func (m Maintenance) stage(ctx context.Context, operation string) (MaintenanceReport, error) {
	var out MaintenanceReport
	dir, manifest, err := m.verified(ctx, false)
	if err != nil {
		return out, err
	}
	if manifest.Operation != "backup" {
		return out, errors.New("a verified original backup is required")
	}
	if err := m.matchTarget(manifest); err != nil {
		return out, err
	}
	if err := manifest.checkKeys(ctx, dir, m.KeysFrom, ""); err != nil {
		return out, err
	}
	target, err := newMaintenanceTarget(m.Target, dir, manifest.MediaRoot, manifest.OriginalDir, m.KeysFrom)
	if err != nil {
		return out, err
	}
	files, err := maintenanceFiles(ctx, dir, target, true)
	if err != nil {
		return out, err
	}
	if !maps.Equal(files, manifest.Files) {
		return out, errMaintenanceCopy
	}
	if err := manifest.checkKeys(ctx, dir, m.KeysFrom, target); err != nil {
		return out, err
	}
	manifest.Operation = operation
	if operation == "upgrade" {
		if err := manifest.upgradeMaintenanceDB(ctx, dir, target); err != nil {
			return out, err
		}
		if m.Migrate != nil {
			if err := m.Migrate(ctx, target, manifest.MigrationID); err != nil {
				return out, err
			}
			if _, err := maintenanceSource(target, true); err != nil {
				return out, err
			}
		}
		snap, err := manifest.inspect(ctx, target)
		if err != nil {
			return out, err
		}
		if len(snap.sources.BT) > 0 {
			return out, fmt.Errorf("%w. Map legacy bt[] entries before completing the upgrade", ErrMaintenance)
		}
		if err := confirmUpgrade(ctx, dir, target, manifest.MigrationID, manifest.Registry.Version, snap); err != nil {
			return out, err
		}
		manifest.Registry, manifest.ConfigRevision = snap.registry, snap.revision
		manifest.Files, err = maintenanceFiles(ctx, target, "", true)
		if err != nil {
			return out, err
		}
		for name, digest := range files {
			if libraryfile.WithinRoot("downloads", name) && manifest.Files[name] != digest {
				return out, errors.New("download files changed during upgrade")
			}
		}
	}
	return manifest.seal(ctx, target)
}

func (m Maintenance) matchTarget(manifest maintenanceManifest) error {
	if m.ProgramVersion != manifest.ProgramVersion {
		return errors.New("original program version does not match the backup")
	}
	root, err := libraryfile.NewRootGuard(m.MediaRoot)
	if err != nil || root.Lexical() != manifest.MediaRoot {
		return errMaintenanceRoot
	}
	device, inode, _ := root.Identity()
	if device != manifest.MediaDevice || inode != manifest.MediaInode {
		return errMaintenanceRoot
	}
	return nil
}

func (m Maintenance) Verify(ctx context.Context) (MaintenanceReport, error) {
	_, manifest, err := m.verified(ctx, false)
	if err != nil {
		return MaintenanceReport{}, err
	}
	return manifest.MaintenanceReport, nil
}

func (m Maintenance) verified(ctx context.Context, forDispatch bool) (string, maintenanceManifest, error) {
	var manifest maintenanceManifest
	dir, err := maintenanceSource(m.Dir, true)
	if err != nil {
		return "", manifest, err
	}
	body, err := readManifest(dir)
	if err != nil || json.Unmarshal(body, &manifest) != nil || manifest.Digest != manifest.digest() {
		return "", manifest, errMaintenanceCopy
	}
	if manifest.MigrationID == "" || manifest.MigrationID != m.MigrationID || manifest.Operation == "backup" && manifest.Digest != manifest.MigrationID {
		return "", manifest, errors.New("migration ID does not match the backup")
	}
	if err := manifest.verify(ctx, dir, forDispatch); err != nil {
		return "", manifest, err
	}
	if CheckDispatch(dir) == nil {
		if manifest.Operation == "backup" {
			return "", manifest, errMaintenanceCopy
		}
		manifest.Review = clearReview
	}
	return dir, manifest, nil
}

func (manifest maintenanceManifest) digest() string {
	manifest.Digest = ""
	if manifest.Operation == "backup" {
		manifest.MigrationID = ""
	}
	raw, _ := json.Marshal(manifest)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (manifest maintenanceManifest) seal(ctx context.Context, dir string) (MaintenanceReport, error) {
	var out MaintenanceReport
	if err := manifest.verify(ctx, dir, false); err != nil {
		return out, err
	}
	manifest.Digest = manifest.digest()
	if manifest.Operation == "backup" {
		manifest.MigrationID = manifest.Digest
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return out, err
	}
	path := filepath.Join(dir, maintenanceDir, manifestName)
	if err := writePrivate(path, raw); err != nil {
		return out, err
	}
	if err := libraryfile.SyncDir(filepath.Dir(path)); err != nil {
		return out, err
	}
	return manifest.MaintenanceReport, nil
}

func (manifest maintenanceManifest) verify(ctx context.Context, dir string, forDispatch bool) error {
	files, err := maintenanceFiles(ctx, dir, "", true)
	if err != nil {
		return err
	}
	if !maps.Equal(files, manifest.Files) {
		return errMaintenanceCopy
	}
	snap, err := manifest.inspect(ctx, dir)
	if err != nil {
		return err
	}
	if snap.revision != manifest.ConfigRevision || !reflect.DeepEqual(snap.registry, manifest.Registry) {
		return errMaintenanceCopy
	}
	if forDispatch && manifest.Operation == "restore" {
		if snap.relative && snap.registry.Version < 4 {
			return fmt.Errorf("%w. The original program requires absolute payload references", ErrMaintenance)
		}
		if snap.absolute && dir != manifest.OriginalDir {
			return fmt.Errorf("%w. Mount the restored private downloads at the original path before reconciliation", ErrMaintenance)
		}
	}
	for _, use := range credentialUses(snap.sources) {
		if _, ok := manifest.Keys[use.ref]; !ok {
			return ErrMaintenanceKeys
		}
	}
	if manifest.Operation == "backup" || len(manifest.Keys) == 0 {
		if _, err := os.Lstat(filepath.Join(dir, "credentials")); !errors.Is(err, os.ErrNotExist) {
			return errMaintenanceCopy
		}
		return nil
	}
	return manifest.checkKeys(ctx, dir, dir, "")
}

var clearReview = MaintenanceReview{"clear", "clear", "clear", "clear"}

func (m Maintenance) Reconcile(ctx context.Context, review MaintenanceReview) (MaintenanceReport, error) {
	var out MaintenanceReport
	dir, manifest, err := m.verified(ctx, true)
	if err != nil {
		return out, err
	}
	if manifest.Operation != "restore" && manifest.Operation != "upgrade" {
		return out, errors.New("only a restored or upgraded copy can be reconciled")
	}
	if err := m.matchTarget(manifest); err != nil {
		return out, err
	}
	if review != clearReview {
		return out, fmt.Errorf("%w. Check the original downloaders, drives, file selections and published files, including work after the backup", ErrMaintenance)
	}
	r := manifest.Registry
	if r.Unknown > 0 || r.Unidentified > 0 || r.PendingDeliveries > 0 || r.PendingSelections > 0 ||
		r.OpenIngests > 0 || r.SharedHashes > 0 || len(r.Conflicts) > 0 {
		return out, fmt.Errorf("%w. Resolve outstanding instance, job and file conflicts before dispatch", ErrMaintenance)
	}
	if r.Unbound > 0 {
		if err := m.checkUnboundJobs(ctx, dir, manifest); err != nil {
			return out, err
		}
	}
	if manifest.Review == clearReview {
		return manifest.MaintenanceReport, nil
	}
	control := filepath.Join(dir, maintenanceDir)
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := os.Link(filepath.Join(control, manifestName), filepath.Join(control, approvalName)); err != nil {
		return out, err
	}
	if err := libraryfile.SyncDir(control); err != nil {
		return out, err
	}
	manifest.Review = review
	return manifest.MaintenanceReport, CheckDispatch(dir)
}
