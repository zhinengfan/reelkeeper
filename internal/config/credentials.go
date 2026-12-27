package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

type Credentials struct {
	DataDir string
	pending map[string]credentialRecord
}

type credentialRecord struct {
	Scope  string            `json:"scope"`
	Values map[string]string `json:"values"`
}

var credentialRef = regexp.MustCompile(`^[0-9a-f]{32}$`)

const maxCredentialBytes = 64 << 10

func (s Credentials) directory(create bool) (string, error) {
	if strings.TrimSpace(s.DataDir) == "" {
		return "", errors.New("missing private data directory")
	}
	dir := filepath.Join(s.DataDir, "credentials")
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("credentials must be a directory")
	}
	rklog.WarnPermissions("credentials", info.Mode())
	return dir, nil
}

func (s *Credentials) Stage(scope string, values map[string]string) (string, error) {
	if scope == "" || len(values) == 0 {
		return "", errors.New("empty credentials")
	}
	for field, value := range values {
		if !environmentName.MatchString(field) || strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\x00\n\r") {
			return "", errors.New("invalid credential field")
		}
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	ref := hex.EncodeToString(nonce[:])
	record := credentialRecord{scope, maps.Clone(values)}
	data, err := json.Marshal(record)
	if err != nil || len(data) > maxCredentialBytes {
		return "", errors.New("credential set is too large")
	}
	if s.pending == nil {
		s.pending = make(map[string]credentialRecord)
	}
	s.pending[ref] = record
	return ref, nil
}

func (s Credentials) Save(scope string, values map[string]string) (string, error) {
	vault := Credentials{DataDir: s.DataDir}
	ref, err := vault.Stage(scope, values)
	if err != nil {
		return "", err
	}
	if err = vault.Persist(); err != nil {
		return "", err
	}
	return ref, nil
}

func (s Credentials) Persist() error {
	if len(s.pending) == 0 {
		return nil
	}
	dir, err := s.directory(true)
	if err != nil {
		return err
	}
	var saved []string
	for ref, rec := range s.pending {
		if err := saveCredential(dir, ref, rec); err != nil {
			for _, r := range saved {
				_ = os.Remove(filepath.Join(dir, r))
			}
			return err
		}
		saved = append(saved, ref)
	}
	return nil
}

func (s Credentials) Discard() error {
	var result error
	disk := Credentials{DataDir: s.DataDir}
	for ref, rec := range s.pending {
		if err := disk.Forget(rec.Scope, ref); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func saveCredential(dir, ref string, record credentialRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, ref)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if info, err := f.Stat(); err == nil {
		rklog.WarnPermissions("credentials", info.Mode())
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		var parent *os.File
		if parent, err = os.Open(dir); err == nil {
			err = errors.Join(parent.Sync(), parent.Close())
		}
	}
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func (s Credentials) Value(scope, ref, field, env string) (string, error) {
	if env != "" {
		if !environmentName.MatchString(env) {
			return "", errors.New("invalid credential environment name")
		}
		if value := os.Getenv(env); strings.TrimSpace(value) != "" {
			return value, nil
		}
	}
	if ref == "" {
		return "", nil
	}
	if record, ok := s.pending[ref]; ok {
		if record.Scope != scope {
			return "", errors.New("credential does not match this account or endpoint")
		}
		return record.Values[field], nil
	}
	if !credentialRef.MatchString(ref) {
		return "", errors.New("invalid credential reference")
	}
	dir, err := s.directory(false)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, ref)
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("credential unavailable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxCredentialBytes {
		return "", errors.New("invalid credential file type or size")
	}
	rklog.WarnPermissions("credentials", info.Mode())
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return "", errors.New("credential file changed")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	if err != nil {
		return "", err
	}
	var record credentialRecord
	if len(data) > maxCredentialBytes || json.Unmarshal(data, &record) != nil || record.Scope != scope {
		return "", errors.New("credential does not match this account or endpoint; authorize it again")
	}
	return record.Values[field], nil
}

func (s Credentials) Forget(scope, ref string) error {
	if ref == "" {
		return nil
	}
	if _, err := s.Value(scope, ref, "", ""); err != nil {
		return err
	}
	return os.Remove(filepath.Join(s.DataDir, "credentials", ref))
}

// DriveHome isolates CLI-managed sessions by provider and immutable instance ID.
// Only an explicit administrator action may initialize an empty profile.
func (s Credentials) DriveHome(provider, id string, create bool) (string, error) {
	if (provider != "baidu" && provider != "quark") || !ValidServiceID(id) {
		return "", errors.New("invalid drive identity")
	}
	base, err := s.directory(create)
	if err != nil {
		return "", err
	}
	path, err := filepath.Abs(filepath.Join(base, "drive-"+provider+"-"+id))
	if err != nil {
		return "", err
	}
	if create {
		if err = os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return "", errors.New("drive account requires a profile directory")
	}
	rklog.WarnPermissions("drive_profile", info.Mode())
	return path, nil
}
