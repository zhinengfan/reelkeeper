package store

import (
	"fmt"
	"io"
	"time"
	"unsafe"

	"modernc.org/libc"
	sqlite "modernc.org/sqlite/lib"
)

// readOnlySource holds SQLite's native SHARED lock before it opens a pager
// read transaction. This prevents SQLite from switching journal modes or
// unlinking WAL sidecars while we decide how to open them. Use the same VFS
// as the driver so SQLite accounts for other handles in this process, too.
type readOnlySource struct {
	tls     *libc.TLS
	db      uintptr
	file    uintptr
	methods *sqlite.Tsqlite3_io_methods
}

func lockReadOnlySource(path string) (*readOnlySource, error) {
	source := &readOnlySource{tls: libc.NewTLS()}
	err := source.open(path)
	if err != nil {
		_ = source.close()
		return nil, err
	}
	return source, nil
}

func (s *readOnlySource) open(path string) error {
	var err error
	s.db, err = openSQLiteHandle(s.tls, readOnlySQLiteURI(path, true), sqlite.SQLITE_OPEN_READONLY|sqlite.SQLITE_OPEN_URI)
	if err != nil {
		return err
	}
	result := s.tls.Alloc(int(unsafe.Sizeof(uintptr(0))))
	defer s.tls.Free(int(unsafe.Sizeof(uintptr(0))))
	if rc := sqlite.Xsqlite3_file_control(s.tls, s.db, 0, sqlite.SQLITE_FCNTL_FILE_POINTER, result); rc != sqlite.SQLITE_OK {
		return fmt.Errorf("get SQLite source file (%d)", rc)
	}
	s.file = *sqliteAddress[uintptr](result)
	s.methods = sqliteAddress[sqlite.Tsqlite3_io_methods](sqliteAddress[sqlite.Tsqlite3_file](s.file).FpMethods)

	lock := sqliteCallback[func(*libc.TLS, uintptr, int32) int32](s.methods.FxLock)
	deadline := time.Now().Add(5 * time.Second)
	for {
		rc := lock(s.tls, s.file, sqlite.SQLITE_LOCK_SHARED)
		if rc == sqlite.SQLITE_OK {
			return nil
		}
		if rc != sqlite.SQLITE_BUSY || !time.Now().Before(deadline) {
			return fmt.Errorf("lock SQLite source for reading (%d)", rc)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A checkpoint can truncate a WAL with different permissions between stat
// and SQLite's first read. Hold a shared checkpoint lock across both. A nil
// connection without an error tells the caller to retry sidecar selection.
func (s *readOnlySource) openWALWithCheckpointLock(path string) (sqliteConnection, error) {
	shmMap := sqliteCallback[func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32](s.methods.FxShmMap)
	shmUnmap := sqliteCallback[func(*libc.TLS, uintptr, int32) int32](s.methods.FxShmUnmap)
	shmLock := sqliteCallback[func(*libc.TLS, uintptr, int32, int32, int32) int32](s.methods.FxShmLock)
	result := s.tls.Alloc(int(unsafe.Sizeof(uintptr(0))))
	defer s.tls.Free(int(unsafe.Sizeof(uintptr(0))))
	defer shmUnmap(s.tls, s.file, 0)
	const regionSize = 32 * 1024
	switch rc := shmMap(s.tls, s.file, 0, regionSize, 0, result); rc {
	case sqlite.SQLITE_OK, sqlite.SQLITE_READONLY, sqlite.SQLITE_READONLY_CANTINIT:
	case sqlite.SQLITE_BUSY:
		return nil, nil
	default:
		return nil, fmt.Errorf("open read-only WAL index (%d)", rc)
	}
	switch rc := shmLock(s.tls, s.file, sqlite.WAL_CKPT_LOCK, 1, sqlite.SQLITE_SHM_LOCK|sqlite.SQLITE_SHM_SHARED); rc {
	case sqlite.SQLITE_OK:
		defer shmLock(s.tls, s.file, sqlite.WAL_CKPT_LOCK, 1, sqlite.SQLITE_SHM_UNLOCK|sqlite.SQLITE_SHM_SHARED)
	case sqlite.SQLITE_BUSY:
		return nil, nil
	default:
		return nil, fmt.Errorf("lock WAL against checkpoint (%d)", rc)
	}
	wal, err := statSidecar(path + "-wal")
	if err != nil || wal == nil || wal.Size() == 0 {
		return nil, err
	}
	// Force the pager to open the WAL before releasing the lock.
	return openSQLiteConnection(readOnlySQLiteURI(path, true) + "&_pragma=schema_version")
}

func openSQLiteHandle(tls *libc.TLS, path string, flags int32) (uintptr, error) {
	filename, err := libc.CString(path)
	if err != nil {
		return 0, err
	}
	defer libc.Xfree(tls, filename)
	result := tls.Alloc(int(unsafe.Sizeof(uintptr(0))))
	defer tls.Free(int(unsafe.Sizeof(uintptr(0))))
	*sqliteAddress[uintptr](result) = 0
	rc := sqlite.Xsqlite3_open_v2(tls, filename, result, flags, 0)
	db := *sqliteAddress[uintptr](result)
	if rc != sqlite.SQLITE_OK {
		_ = sqlite.Xsqlite3_close(tls, db)
		return 0, fmt.Errorf("SQLite open failed (%d)", rc)
	}
	return db, nil
}

func (s *readOnlySource) close() error {
	defer s.tls.Close()
	if s.db != 0 {
		if rc := sqlite.Xsqlite3_close(s.tls, s.db); rc != sqlite.SQLITE_OK {
			return fmt.Errorf("close SQLite source (%d)", rc)
		}
	}
	return nil
}

func (s *readOnlySource) isWAL() (bool, error) {
	const headerSize = 20
	address := s.tls.Alloc(headerSize)
	defer s.tls.Free(headerSize)
	read := sqliteCallback[func(*libc.TLS, uintptr, uintptr, int32, int64) int32](s.methods.FxRead)
	switch rc := read(s.tls, s.file, address, headerSize, 0); rc {
	case sqlite.SQLITE_OK:
		header := unsafe.Slice(sqliteAddress[byte](address), headerSize)
		return header[18] == 2 || header[19] == 2, nil
	case sqlite.SQLITE_IOERR_SHORT_READ:
		return false, nil
	default:
		return false, fmt.Errorf("read SQLite source header (%d)", rc)
	}
}

func (s *readOnlySource) copyTo(destination io.Writer) error {
	const chunkSize = 64 * 1024
	buffer := s.tls.Alloc(chunkSize)
	defer s.tls.Free(chunkSize)
	sizeAddress := s.tls.Alloc(8)
	defer s.tls.Free(8)
	fileSize := sqliteCallback[func(*libc.TLS, uintptr, uintptr) int32](s.methods.FxFileSize)
	read := sqliteCallback[func(*libc.TLS, uintptr, uintptr, int32, int64) int32](s.methods.FxRead)
	if rc := fileSize(s.tls, s.file, sizeAddress); rc != sqlite.SQLITE_OK {
		return fmt.Errorf("read SQLite source size (%d)", rc)
	}
	size := *sqliteAddress[int64](sizeAddress)
	bytes := unsafe.Slice(sqliteAddress[byte](buffer), chunkSize)
	for offset := int64(0); offset < size; {
		amount := min(int64(chunkSize), size-offset)
		if rc := read(s.tls, s.file, buffer, int32(amount), offset); rc != sqlite.SQLITE_OK {
			return fmt.Errorf("read SQLite source at %d (%d)", offset, rc)
		}
		if _, err := destination.Write(bytes[:amount]); err != nil {
			return err
		}
		offset += amount
	}
	return nil
}

// The generated modernc bindings carry SQLite pointers and VFS function
// values as uintptrs. These conversions are used only for those values while
// the owning native connection or TLS allocation is alive.
func sqliteAddress[T any](address uintptr) *T {
	return *(**T)(unsafe.Pointer(&address))
}

func sqliteCallback[T any](address uintptr) T {
	return *(*T)(unsafe.Pointer(&address))
}
