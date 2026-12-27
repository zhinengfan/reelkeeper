package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/store"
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

func (s *FilePayloadStore) checkDir() error {
	for _, dir := range []string{filepath.Dir(s.dir), s.dir} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return errors.New("download: invalid private payload directory")
		}
	}
	return nil
}

func (s *FilePayloadStore) Put(ctx context.Context, _ string, payload []byte) (StoredPayload, error) {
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
	if err := s.checkDir(); err != nil {
		return StoredPayload{}, err
	}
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
	}
	stored, err := s.Read(ctx, name, digest)
	if err != nil {
		return StoredPayload{}, err
	}
	if string(stored) != string(payload) {
		return StoredPayload{}, errors.New("download: payload digest collision or changed file")
	}
	return StoredPayload{Ref: name, SHA256: digest, Bytes: int64(len(payload))}, nil
}

func (s *FilePayloadStore) Read(ctx context.Context, ref, expectedSHA256 string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !store.ValidPayloadRef(ref, expectedSHA256, s.dir) {
		return nil, errors.New("download: invalid private payload reference")
	}
	if err := s.checkDir(); err != nil {
		return nil, err
	}
	root, err := libraryfile.NewRootGuard(s.dir)
	if err != nil {
		return nil, err
	}
	file, err := root.OpenRegular(filepath.Join(s.dir, expectedSHA256+".payload"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !store.PrivatePayloadFile(info) {
		return nil, errors.New("download: payload is not a private 0600 regular file")
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != expectedSHA256 {
		return nil, errors.New("download: payload sha256 mismatch")
	}
	return data, nil
}

func (s *FilePayloadStore) Remove(ctx context.Context, ref string) error {
	sum := strings.TrimSuffix(filepath.Base(ref), ".payload")
	if _, err := s.Read(ctx, ref, sum); err != nil {
		return err
	}
	return os.Remove(filepath.Join(s.dir, sum+".payload"))
}
