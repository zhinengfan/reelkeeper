package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
)

// FilePayloadStore keeps exact magnet/.torrent bytes private. Files are 0600,
// directories 0700, writes are exclusive and fsynced, and an existing digest is
// accepted only after its bytes are re-read and verified.
type FilePayloadStore struct{ dir string }

func NewFilePayloadStore(dir string) (*FilePayloadStore, error) {
	if strings.TrimSpace(dir) == "" || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("download: private payload directory must be absolute")
	}
	return &FilePayloadStore{dir: filepath.Clean(dir)}, nil
}

func (s *FilePayloadStore) Put(ctx context.Context, key string, payload []byte) (StoredPayload, error) {
	if err := ctx.Err(); err != nil {
		return StoredPayload{}, err
	}
	if len(payload) == 0 {
		return StoredPayload{}, errors.New("download: empty payload")
	}
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	name := digest + ".payload"
	path := filepath.Join(s.dir, name)
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return StoredPayload{}, err
	}
	if err := os.Chmod(s.dir, 0o700); err != nil {
		return StoredPayload{}, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		if _, err := file.Write(payload); err == nil {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			err = libraryfile.SyncDir(s.dir)
		}
		if err != nil {
			_ = os.Remove(path)
			return StoredPayload{}, fmt.Errorf("download: persist payload: %w", err)
		}
	} else if !os.IsExist(err) {
		return StoredPayload{}, fmt.Errorf("download: create payload: %w", err)
	} else {
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return StoredPayload{}, errors.New("download: existing payload is not a private 0600 regular file")
		}
	}
	stored, err := s.Read(ctx, path, digest)
	if err != nil {
		return StoredPayload{}, err
	}
	if string(stored) != string(payload) {
		return StoredPayload{}, errors.New("download: payload digest collision or changed file")
	}
	_ = key // key is diagnostic only; content identity prevents duplicate files.
	return StoredPayload{Ref: path, SHA256: digest, Bytes: int64(len(payload))}, nil
}

func (s *FilePayloadStore) Read(ctx context.Context, ref, expectedSHA256 string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(expectedSHA256) == sha256.Size*2 && ref == expectedSHA256+".payload" && filepath.Base(ref) == ref {
		ref = filepath.Join(s.dir, ref)
	}
	if !filepath.IsAbs(ref) {
		return nil, errors.New("download: payload ref must be absolute")
	}
	clean := filepath.Clean(ref)
	root, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return nil, fmt.Errorf("download: resolve payload directory: %w", err)
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return nil, fmt.Errorf("download: resolve payload ref: %w", err)
	}
	if !libraryfile.WithinRoot(root, real) {
		return nil, errors.New("download: payload ref escapes private directory")
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, errors.New("download: payload is not a private 0600 regular file")
	}
	data, err := os.ReadFile(clean)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(expectedSHA256)) {
		return nil, errors.New("download: payload sha256 mismatch")
	}
	return data, nil
}

func (s *FilePayloadStore) Remove(ctx context.Context, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(ref) {
		return errors.New("download: payload ref must be absolute")
	}
	root, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(ref)
	if err != nil {
		return err
	}
	if !libraryfile.WithinRoot(root, real) {
		return errors.New("download: payload ref escapes private directory")
	}
	return os.Remove(ref)
}
