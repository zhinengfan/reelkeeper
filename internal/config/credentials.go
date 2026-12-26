package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Credentials struct {
	DataDir string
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
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return "", errors.New("credentials must be a private directory with mode 0700")
	}
	return dir, nil
}

func (s Credentials) Save(scope string, values map[string]string) (string, error) {
	if scope == "" || len(values) == 0 {
		return "", errors.New("empty credentials")
	}
	for field, value := range values {
		if !environmentName.MatchString(field) || strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\x00\n\r") {
			return "", errors.New("invalid credential field")
		}
	}
	dir, err := s.directory(true)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(credentialRecord{scope, values})
	if err != nil || len(data) > maxCredentialBytes {
		return "", errors.New("credential set is too large")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	ref := hex.EncodeToString(nonce[:])
	path := filepath.Join(dir, ref)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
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
		return "", err
	}
	return ref, nil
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
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > maxCredentialBytes {
		return "", errors.New("credential must be a regular private file with mode 0600")
	}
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
