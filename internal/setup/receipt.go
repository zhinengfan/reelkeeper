package setup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

var ErrRequestConflict = errors.New("request ID already used with different input")
var ErrInterrupted = errors.New("request outcome is unconfirmed, check current state")

type Receipt struct {
	path        string
	fingerprint string
}

type record struct {
	Input  string          `json:"input"`
	Result json.RawMessage `json:"result,omitempty"`
}

func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func privateDir(dir string) (string, error) {
	path := filepath.Join(dir, "setup-state")
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return "", errors.New("setup state must be private")
	}
	return path, nil
}

func privateRead(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 64<<10 {
		return nil, ErrInterrupted
	}
	return os.ReadFile(path)
}

func privateWrite(path string, body []byte, exclusive bool) error {
	if len(body) > 64<<10 {
		return ErrInvalid
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(body); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if exclusive {
		err = os.Link(f.Name(), path)
	} else {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func Lookup[T any](dir, role, id string, input any) (*Receipt, *T, error) {
	if (role != "admin" && role != "agent") || strings.TrimSpace(id) == "" {
		return nil, nil, ErrInvalid
	}
	root, err := privateDir(dir)
	if err != nil {
		return nil, nil, err
	}
	body, err := json.Marshal(input)
	if err != nil {
		return nil, nil, err
	}
	rec := &Receipt{path: filepath.Join(root, role+"-"+digest([]byte(id))), fingerprint: digest(body)}
	previous, err := privateRead(rec.path)
	if errors.Is(err, fs.ErrNotExist) {
		return rec, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var data record
	if json.Unmarshal(previous, &data) != nil {
		return nil, nil, ErrInterrupted
	}
	if data.Input != rec.fingerprint {
		return nil, nil, ErrRequestConflict
	}
	var result T
	if len(data.Result) == 0 || json.Unmarshal(data.Result, &result) != nil {
		return nil, nil, ErrInterrupted
	}
	return nil, &result, nil
}

func (r *Receipt) Start() error {
	body, err := json.Marshal(record{Input: r.fingerprint})
	if err != nil {
		return err
	}
	if err := privateWrite(r.path, body, true); errors.Is(err, fs.ErrExist) {
		return ErrRequestConflict
	} else {
		return err
	}
}

func (r *Receipt) Finish(public any) error {
	response, err := json.Marshal(public)
	if err != nil {
		return err
	}
	body, err := json.Marshal(record{Input: r.fingerprint, Result: response})
	if err != nil {
		return err
	}
	return privateWrite(r.path, body, false)
}

func verifiedIdentity(d config.Downloader, vault config.Credentials) (string, error) {
	user, err := vault.Value(d.Scope(), d.Credential, "username", d.UsernameEnv)
	if err != nil {
		return "", err
	}
	pass, err := vault.Value(d.Scope(), d.Credential, "password", d.PasswordEnv)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal([]string{d.Scope(), d.Credential, user, pass, d.Category, d.SavePath})
	if err != nil {
		return "", err
	}
	return digest(raw), nil
}

func RecordVerification(d config.Downloader, vault config.Credentials, ok bool) error {
	if d.Validate() != nil || d.Drain {
		return ErrInvalid
	}
	var id string
	if ok {
		var err error
		id, err = verifiedIdentity(d, vault)
		if err != nil {
			return err
		}
	}
	dir, err := privateDir(vault.DataDir)
	if err != nil {
		return err
	}
	return privateWrite(filepath.Join(dir, "verified-"+digest([]byte(d.ID))), []byte(id), false)
}

func Verified(d config.Downloader, vault config.Credentials) bool {
	if d.Drain || d.Validate() != nil {
		return false
	}
	id, err := verifiedIdentity(d, vault)
	if err != nil {
		return false
	}
	root := filepath.Join(vault.DataDir, "setup-state")
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return false
	}
	raw, err := privateRead(filepath.Join(root, "verified-"+digest([]byte(d.ID))))
	return err == nil && string(raw) == id
}
