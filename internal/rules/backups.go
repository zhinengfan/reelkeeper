package rules

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	backupDir   = ".rules-backups"
	backupLimit = 64 << 20
	backupStamp = "20060102T150405.000000000Z"
)

func checkBackupDir(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s must be a regular directory", ErrBadBackup, root)
	}
	return nil
}

func proofPath(path, digest string, missing bool) string {
	return filepath.Join(filepath.Dir(path), fmt.Sprintf(".rk-%s-%t-%s", filepath.Base(path), missing, digest))
}

func sameRegular(path string, info fs.FileInfo) bool {
	other, err := os.Lstat(path)
	return err == nil && other.Mode().IsRegular() && os.SameFile(info, other)
}

func verifiedProof(path, digest string, marker bool, info fs.FileInfo) (string, bool) {
	if marker {
		proof := proofPath(path, digest, true)
		if sameRegular(proof, info) {
			return proof, true
		}
	}
	proof := proofPath(path, digest, false)
	if sameRegular(proof, info) {
		return proof, false
	}
	return "", false
}

type savedVersion struct {
	Backup
	info    fs.FileInfo
	created time.Time
	proof   string
}

var errBackupQuota = errors.New("cannot retain protected backups within the 64 MiB limit. No changes made")

func scanBackups(root string) ([]savedVersion, int64, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, 0, err
	}
	var used int64
	var versions []savedVersion
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, 0, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.Size() > backupLimit {
			return nil, 0, errBackupQuota
		}
		used += info.Size()
		name := entry.Name()
		pending := strings.HasPrefix(name, ".tmp-")
		base := strings.TrimPrefix(name, ".tmp-")
		match := backupNamePattern.FindStringSubmatch(base)
		if !validBackupName(match) {
			continue
		}
		stamp, err := time.Parse(backupStamp, match[2])
		if err != nil {
			continue
		}
		path := filepath.Join(root, base)
		if pending {
			tmp := filepath.Join(root, name)
			body, err := os.ReadFile(tmp)
			if err != nil {
				return nil, 0, err
			}
			proof, _ := verifiedProof(path, sha256Hex(body), string(body) == missingDocumentMarker, info)
			if proof == "" {
				continue
			}
			if !sameRegular(path, info) {
				if err := os.Remove(proof); err != nil {
					return nil, 0, err
				}
				used -= info.Size()
			}
			if err := os.Remove(tmp); err != nil {
				return nil, 0, err
			}
			used -= info.Size()
			continue
		}
		backup, _, err := readBackup(filepath.Dir(root), path)
		if errors.Is(err, ErrBadBackup) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		used -= info.Size()
		versions = append(versions, savedVersion{backup, info, stamp, proofPath(path, backup.SHA256, backup.Missing)})
	}
	return versions, used, nil
}

func reserveBackup(root, file string, size int64, now time.Time) error {
	versions, used, err := scanBackups(root)
	if err != nil {
		return err
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].created.After(versions[j].created) })
	counts := make(map[string]int)
	var expired, extra []savedVersion
	for _, v := range versions {
		counts[v.File]++
		if counts[v.File] == 1 || now.Sub(v.created) < 2*time.Hour {
			continue
		}
		keep := 5
		if v.File == file {
			keep--
		}
		if counts[v.File] > keep {
			expired = append(expired, v)
			used -= v.Size
		} else {
			extra = append(extra, v)
		}
	}
	for i := len(extra) - 1; i >= 0 && used > backupLimit-size; i-- {
		expired = append(expired, extra[i])
		used -= extra[i].Size
	}
	if used > backupLimit-size {
		return errBackupQuota
	}
	for _, v := range expired {
		if !sameRegular(v.Path, v.info) || !sameRegular(v.proof, v.info) {
			return ErrBadBackup
		}
		if err := os.Remove(v.Path); err != nil {
			return err
		}
		if err := os.Remove(v.proof); err != nil {
			return err
		}
	}
	return nil
}

func writeBackup(target string, previous []byte, existed bool) (string, error) {
	root := filepath.Join(filepath.Dir(target), backupDir)
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	if err := checkBackupDir(root); err != nil {
		return "", err
	}
	if !existed {
		previous = []byte(missingDocumentMarker)
	}
	return saveVersion(root, filepath.Base(target), previous, !existed, time.Now().UTC())
}

func saveVersion(root, file string, previous []byte, missing bool, now time.Time) (string, error) {
	if err := reserveBackup(root, file, int64(len(previous)), now); err != nil {
		return "", err
	}
	path := filepath.Join(root, file+".bak-"+now.Format(backupStamp))
	tmp := filepath.Join(root, ".tmp-"+filepath.Base(path))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return "", err
	}
	defer func() {
		if sameRegular(tmp, info) {
			os.Remove(tmp)
		}
	}()
	if _, err = f.Write(previous); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	proof := proofPath(path, sha256Hex(previous), missing)
	if !sameRegular(tmp, info) {
		return "", ErrBadBackup
	}
	if err := os.Link(tmp, proof); err != nil {
		return "", err
	}
	if err := os.Link(tmp, path); err != nil {
		if sameRegular(proof, info) {
			os.Remove(proof)
		}
		return "", err
	}
	return path, nil
}
