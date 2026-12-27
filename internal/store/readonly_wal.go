package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type registrySnapshot struct {
	open     func() (sqliteConnection, error)
	release  func() error
	wal, shm os.FileInfo
}

func openReadOnlyWAL(path string, source *readOnlySource, versionOnly bool) (sqliteConnection, *registrySnapshot, error) {
	// A writer can start while the shared lock is held. It may create sidecars
	// and write through them, but cannot remove them without an exclusive
	// database lock. Discard the copy if either sidecar changes.
	for retry := 0; retry < 3; retry++ {
		wal, shm, err := walSidecars(path)
		if err != nil {
			return nil, nil, err
		}
		if shm != nil && wal == nil {
			return nil, nil, errors.New("registry has a WAL index but no WAL file")
		}
		// A one-shot version probe needs no full copy of a checkpointed
		// database. The writer rechecks the version on its own connection.
		if versionOnly && (wal == nil || wal.Size() == 0) {
			conn, err := openSQLiteConnection(readOnlySQLiteURI(path, false) + "&immutable=1")
			return conn, nil, err
		}
		if shm != nil {
			// SQLite's Unix VFS can chmod an empty sidecar to match the
			// database even with mode=ro and readonly_shm=1.
			main, err := os.Stat(path)
			if err != nil {
				return nil, nil, err
			}
			mode := main.Mode().Perm()
			indexSafe := shm.Size() > 0 || shm.Mode().Perm() == mode
			if indexSafe && wal.Mode().Perm() == mode {
				conn, err := openSQLiteConnection(readOnlySQLiteURI(path, true))
				return conn, nil, err
			}
			if indexSafe && wal.Size() > 0 {
				conn, err := source.openWALWithCheckpointLock(path)
				if conn == nil && err == nil {
					continue
				}
				return conn, nil, err
			}
		}
		snapshot, copyErr := copyReadOnlyWAL(path, source, wal != nil && wal.Size() > 0)
		endWAL, endSHM, err := walSidecars(path)
		if err == nil && unchangedSidecar(wal, endWAL) && unchangedSidecar(shm, endSHM) {
			if copyErr != nil {
				return nil, nil, copyErr
			}
			snapshot.wal, snapshot.shm = wal, shm
			conn, err := snapshot.open()
			return conn, snapshot, err
		}
		if snapshot != nil {
			_ = snapshot.release()
		}
		if err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, errors.New("registry WAL changed during read-only snapshot")
}

func copyReadOnlyWAL(path string, source *readOnlySource, includeWAL bool) (*registrySnapshot, error) {
	snapshot, err := copyReadOnlyWALToDisk(path, source, includeWAL)
	if err == nil {
		return snapshot, nil
	}
	if includeWAL {
		return nil, err
	}
	// The entire container filesystem can be read-only. A private main-only
	// copy can also be served from memory once the caller rules out a live WAL.
	snapshot, memoryErr := copyReadOnlyMainToMemory(source)
	if memoryErr != nil {
		return nil, errors.Join(err, memoryErr)
	}
	return snapshot, nil
}

func copyReadOnlyWALToDisk(path string, source *readOnlySource, includeWAL bool) (*registrySnapshot, error) {
	tempRoot, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return nil, err
	}
	tempRoot, err = filepath.Abs(tempRoot)
	if err != nil {
		return nil, err
	}
	if tempRoot == filepath.Dir(path) {
		return nil, errors.New("read-only registry snapshot needs a TMPDIR outside the registry directory")
	}
	dir, err := os.MkdirTemp(tempRoot, "rk-registry-read-")
	if err != nil {
		return nil, err
	}
	mainPath := filepath.Join(dir, "registry.db")
	err = writeReadOnlyCopy(mainPath, source.copyTo)
	if err == nil && includeWAL {
		err = writeReadOnlyCopy(filepath.Join(dir, "registry.db-wal"), func(destination io.Writer) error {
			file, err := os.Open(path + "-wal")
			if err != nil {
				return err
			}
			defer file.Close()
			_, err = io.Copy(destination, file)
			return err
		})
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &registrySnapshot{
		open:    func() (sqliteConnection, error) { return openSQLiteConnection(readOnlySQLiteURI(mainPath, false)) },
		release: func() error { return os.RemoveAll(dir) },
	}, nil
}

func copyReadOnlyMainToMemory(source *readOnlySource) (*registrySnapshot, error) {
	var data bytes.Buffer
	if err := source.copyTo(&data); err != nil {
		return nil, err
	}
	return &registrySnapshot{
		open:    func() (sqliteConnection, error) { return openReadOnlyMemory(data.Bytes()) },
		release: func() error { return nil },
	}, nil
}

func writeReadOnlyCopy(path string, copy func(io.Writer) error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	copyErr := copy(file)
	return errors.Join(copyErr, file.Close())
}

func walSidecars(path string) (wal, shm os.FileInfo, err error) {
	wal, err = statSidecar(path + "-wal")
	if err == nil {
		shm, err = statSidecar(path + "-shm")
	}
	return wal, shm, err
}

func statSidecar(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("registry sidecar %q is not a regular file", path)
	}
	return info, nil
}

func unchangedSidecar(before, after os.FileInfo) bool {
	if before == nil || after == nil {
		return before == nil && after == nil
	}
	return os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime() == after.ModTime()
}
