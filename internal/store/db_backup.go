//go:build linux || darwin

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"
)

func (r *SnapshotReport) create(ctx context.Context, path string, dirFD int) error {
	db, err := sql.Open("sqlite", readOnlySQLiteURI(path, false))
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSnapshotRegistry, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	size, err := snapshotSize(ctx, tx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSnapshotRegistry, err)
	}
	old, err := r.planRotation(size, time.Now())
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(r.Directory, ".pending-")
	if err != nil {
		return err
	}
	defer file.Close()
	tmp := file.Name()
	defer os.Remove(tmp)
	if err = markSnapshot(file); err != nil {
		return err
	}
	if err = backupSQLite(ctx, conn, tmp); err != nil {
		return err
	}
	if err = tx.Rollback(); err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != size {
		return fmt.Errorf("%w: size differs from read transaction", ErrSnapshotVerification)
	}
	copyDB, err := sql.Open("sqlite", readOnlySQLiteURI(tmp, false)+"&immutable=1")
	if err != nil {
		return err
	}
	err = integrityCheck(ctx, copyDB)
	if err = errors.Join(err, copyDB.Close()); err != nil {
		return fmt.Errorf("%w: %w", ErrSnapshotVerification, err)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return r.publish(ctx, file, size, old, dirFD)
}
