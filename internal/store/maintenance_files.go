package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func maintenanceInputs(dir string) (map[string]os.FileInfo, error) {
	entries := make(map[string]os.FileInfo)
	for _, name := range append(slices.Clone(rules.DocumentNames), "registry.db", "registry.db-wal", "registry.db-journal", rules.LockName, config.GenerationFile) {
		info, err := statSidecar(filepath.Join(dir, name))
		if err != nil {
			return nil, errMaintenanceCopy
		}
		entries[name] = info
	}
	return entries, nil
}

func maintenanceSource(dir string, sealed bool) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("specify an existing data directory")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errMaintenanceCopy
	}
	rklog.WarnPermissions("maintenance", info.Mode())
	db, err := os.Lstat(filepath.Join(dir, "registry.db"))
	if err != nil {
		return "", err
	}
	if !db.Mode().IsRegular() || db.Size() < 100 {
		return "", errMaintenanceCopy
	}
	if sealed {
		rklog.WarnPermissions("backup", db.Mode())
	} else {
		rklog.WarnDocumentPermissions("registry", db.Mode())
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		info, err := os.Lstat(filepath.Join(dir, "registry.db"+suffix))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || sealed || !info.Mode().IsRegular() {
			return "", errMaintenanceCopy
		}
	}
	return dir, nil
}

func newMaintenanceTarget(target string, protected ...string) (string, error) {
	if strings.TrimSpace(target) == "" {
		return "", errors.New("specify a new, isolated directory")
	}
	target, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	target = filepath.Join(parent, filepath.Base(target))
	for _, dir := range protected {
		if dir == "" {
			continue
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		real, err := filepath.EvalSymlinks(abs)
		if errors.Is(err, os.ErrNotExist) {
			// The original data volume may no longer be mounted.
			real = abs
		} else if err != nil {
			return "", err
		}
		if libraryfile.WithinRoot(real, target) {
			return "", errors.New("target must be outside the source and media directories")
		}
	}
	if err := os.Mkdir(target, 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(target, maintenanceDir), 0700); err != nil {
		return "", err
	}
	if err := libraryfile.SyncDir(target); err != nil {
		return "", err
	}
	return target, libraryfile.SyncDir(parent)
}

func readManifest(dir string) ([]byte, error) {
	return readPrivateRecord(filepath.Join(dir, maintenanceDir, manifestName), 0)
}

func readPrivateRecord(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errMaintenanceCopy
	}
	rklog.WarnPermissions("maintenance", info.Mode())
	info, err = os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || maxBytes > 0 && info.Size() > maxBytes {
		return nil, errMaintenanceCopy
	}
	rklog.WarnPermissions("maintenance", info.Mode())
	return os.ReadFile(path)
}

func writePrivate(path string, body []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(body)
	return errors.Join(err, file.Sync(), file.Close())
}

func maintenanceFile(ctx context.Context, guard *libraryfile.RootGuard, rel, target string) (string, error) {
	path := filepath.Join(guard.Lexical(), rel)
	f, err := guard.OpenRegular(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	var w io.Writer = h
	var dst *os.File
	if target != "" {
		dst, err = os.OpenFile(filepath.Join(target, rel), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "", err
		}
		w = io.MultiWriter(h, dst)
	}
	n, err := libraryfile.CopyContext(ctx, w, f)
	if dst != nil {
		err = errors.Join(err, dst.Sync(), dst.Close())
	}
	if err != nil {
		return "", err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || n != before.Size() || n != after.Size() || before.ModTime() != after.ModTime() {
		return "", errMaintenanceCopy
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func maintenanceEntry(name string) bool {
	return name == config.GenerationFile || name == rules.HistoryFile || name == "downloads" || name == ".rules-backups" ||
		strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml") || strings.Contains(name, ".yaml.bak-")
}

// Always enumerate the tree independently of the manifest. No path from a
// supplied manifest is used as a copy instruction.
func maintenanceFiles(ctx context.Context, dir, target string, sealed bool) (map[string]string, error) {
	guard, err := libraryfile.NewRootGuard(dir)
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	var dirs []string
	backups := map[string]os.FileInfo{}
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if filepath.Dir(rel) == "." {
			if (rel == "downloads" || rel == ".rules-backups") && !entry.IsDir() {
				return errMaintenanceCopy
			}
			if !maintenanceEntry(rel) && !(sealed && rel == "registry.db") {
				if sealed && rel != maintenanceDir && rel != "credentials" && rel != rules.LockName {
					return errMaintenanceCopy
				}
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.IsDir() && rel != "downloads" && rel != ".rules-backups" {
				return errMaintenanceCopy
			}
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		payload := libraryfile.WithinRoot(filepath.Join("downloads", "private"), rel)
		if sealed && !payload && rel != "registry.db" {
			rklog.WarnPermissions("backup", info.Mode())
		}
		if entry.IsDir() {
			if payload {
				rklog.WarnPermissions("downloads", info.Mode())
			}
			files[rel] = "directory"
			if target != "" {
				dest := filepath.Join(target, rel)
				if err := os.Mkdir(dest, 0700); err != nil {
					return err
				}
				dirs = append(dirs, dest)
			}
			return nil
		}
		if !info.Mode().IsRegular() || payload && !PrivatePayloadFile(info) {
			return errMaintenanceCopy
		}
		// Rule backups and their proof files must remain hard links.
		if filepath.Dir(rel) == ".rules-backups" {
			for other, first := range backups {
				if os.SameFile(first, info) {
					files[rel] = "link:" + other
					if target != "" {
						return os.Link(filepath.Join(target, other), filepath.Join(target, rel))
					}
					return nil
				}
			}
			backups[rel] = info
		}
		files[rel], err = maintenanceFile(ctx, guard, rel, target)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !sealed {
		copyGuard, err := libraryfile.NewRootGuard(target)
		if err != nil {
			return nil, err
		}
		files["registry.db"], err = maintenanceFile(ctx, copyGuard, "registry.db", "")
		if err != nil {
			return nil, err
		}
	}
	if target != "" {
		for i := len(dirs) - 1; i >= 0; i-- {
			if err := libraryfile.SyncDir(dirs[i]); err != nil {
				return nil, err
			}
		}
		if err := libraryfile.SyncDir(target); err != nil {
			return nil, err
		}
	}
	return files, guard.Check()
}

type credentialUse struct {
	ref, scope string
}

func credentialUses(s *config.Sources) []credentialUse {
	library, _ := s.FNTv.Deployed()
	refs := []credentialUse{{s.TMDBCredential, "tmdb"}, {library.Credential, library.Scope()}}
	for _, d := range s.Downloaders {
		refs = append(refs, credentialUse{d.Credential, d.Scope()})
	}
	for _, i := range s.Indexers {
		refs = append(refs, credentialUse{i.Credential, i.Scope()})
	}
	if ref := s.Automation.FavoriteRef; ref != "off" {
		refs = append(refs, credentialUse{ref, "favorite-enrollment"})
	}
	return slices.DeleteFunc(refs, func(item credentialUse) bool { return item.ref == "" })
}

func maintenanceKeys(ctx context.Context, dir string, sources *config.Sources, target string) (map[string]string, error) {
	keys := map[string]string{}
	refs := credentialUses(sources)
	if len(refs) == 0 {
		return keys, nil
	}
	guard, err := libraryfile.NewRootGuard(dir)
	if err != nil {
		return nil, ErrMaintenanceKeys
	}
	vault := config.Credentials{DataDir: dir}
	if target != "" {
		if err := os.Mkdir(filepath.Join(target, "credentials"), 0700); err != nil {
			return nil, err
		}
	}
	for _, item := range refs {
		if _, err := vault.Value(item.scope, item.ref, "", ""); err != nil {
			return nil, ErrMaintenanceKeys
		}
		if _, ok := keys[item.ref]; ok {
			continue
		}
		digest, err := maintenanceFile(ctx, guard, filepath.Join("credentials", item.ref), target)
		if err != nil {
			return nil, ErrMaintenanceKeys
		}
		keys[item.ref] = digest
	}
	if target != "" {
		if err := libraryfile.SyncDir(filepath.Join(target, "credentials")); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func (manifest maintenanceManifest) checkKeys(ctx context.Context, configDir, dir, target string) error {
	if len(manifest.Keys) == 0 {
		return nil
	}
	if strings.TrimSpace(dir) == "" {
		return ErrMaintenanceKeys
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return ErrMaintenanceKeys
	}
	sources, err := config.LoadSources(filepath.Join(configDir, rules.SourcesFile))
	if err != nil {
		return ErrMaintenanceKeys
	}
	keys, err := maintenanceKeys(ctx, dir, sources, target)
	if err != nil || !maps.Equal(manifest.Keys, keys) {
		return ErrMaintenanceKeys
	}
	return nil
}
