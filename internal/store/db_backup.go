//go:build linux || darwin

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"modernc.org/sqlite"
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
	dst := url.URL{Scheme: "file", Path: tmp, RawQuery: "mode=rw&_pragma=journal_mode(OFF)&_pragma=temp_store(2)"}
	err = conn.Raw(func(driver any) error {
		b, err := driver.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(dst.String())
		if err != nil {
			return err
		}
		// Keep the read transaction pinned but let shutdown interrupt large copies.
		for more := true; more && err == nil; {
			if err = ctx.Err(); err != nil {
				break
			}
			more, err = b.Step(256)
		}
		return errors.Join(err, b.Finish())
	})
	if err != nil {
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
