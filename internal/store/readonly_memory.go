package store

import (
	"errors"
	"fmt"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	sqlite "modernc.org/sqlite/lib"
)

var memorySnapshotSequence atomic.Uint64

func openReadOnlyMemory(data []byte) (sqliteConnection, error) {
	if len(data) < 100 {
		return nil, errors.New("truncated SQLite database header")
	}
	// Memory databases cannot use WAL mode. Only the private checkpointed
	// copy reaches this path, with no WAL to replay.
	data[18], data[19] = 1, 1
	name := fmt.Sprintf("file:/rk-registry-preview-%d?vfs=memdb", memorySnapshotSequence.Add(1))
	conn, err := openSQLiteConnection(name + "&_pragma=query_only(1)&_pragma=temp_store(2)")
	if err != nil {
		return nil, err
	}
	if err := loadMemorySnapshot(name, data); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func loadMemorySnapshot(name string, data []byte) error {
	tls := libc.NewTLS()
	defer tls.Close()
	const readWrite = sqlite.SQLITE_OPEN_READWRITE | sqlite.SQLITE_OPEN_CREATE | sqlite.SQLITE_OPEN_URI
	source, err := openSQLiteHandle(tls, ":memory:", readWrite)
	if err != nil {
		return err
	}
	defer sqlite.Xsqlite3_close(tls, source)
	destination, err := openSQLiteHandle(tls, name, readWrite)
	if err != nil {
		return err
	}
	defer sqlite.Xsqlite3_close(tls, destination)

	schema := sqlite.Xsqlite3_db_name(tls, source, 0)
	size := int64(len(data))
	// SQLite owns this allocation after deserialize, including on failure.
	// The pinned driver's Deserialize allocates from TLS's stack instead.
	buffer := sqlite.Xsqlite3_malloc64(tls, uint64(size))
	if buffer == 0 {
		return errors.New("allocate SQLite memory snapshot")
	}
	copy(unsafe.Slice(sqliteAddress[byte](buffer), len(data)), data)
	if rc := sqlite.Xsqlite3_deserialize(tls, source, schema, buffer, size, size,
		sqlite.SQLITE_DESERIALIZE_READONLY|sqlite.SQLITE_DESERIALIZE_FREEONCLOSE); rc != sqlite.SQLITE_OK {
		return fmt.Errorf("deserialize SQLite memory snapshot (%d)", rc)
	}

	backup := sqlite.Xsqlite3_backup_init(tls, destination, schema, source, schema)
	if backup == 0 {
		return fmt.Errorf("initialize SQLite memory backup (%d)", sqlite.Xsqlite3_errcode(tls, destination))
	}
	rc := sqlite.Xsqlite3_backup_step(tls, backup, -1)
	finish := sqlite.Xsqlite3_backup_finish(tls, backup)
	if rc != sqlite.SQLITE_DONE || finish != sqlite.SQLITE_OK {
		return fmt.Errorf("load SQLite memory backup (step %d, finish %d)", rc, finish)
	}
	return nil
}
