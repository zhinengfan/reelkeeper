package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

func registryFile(path string) (string, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() < 100 {
		return "", errors.New("existing nonempty SQLite database required")
	}
	rklog.WarnDocumentPermissions("registry", info.Mode())
	return path, nil
}

func CheckRegistry(ctx context.Context, path string) error {
	path, err := registryFile(path)
	if err != nil {
		return err
	}
	db := sql.OpenDB(readOnlyRegistry{path: path})
	defer db.Close()
	return integrityCheck(ctx, db)
}

func integrityCheck(ctx context.Context, db *sql.DB) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("integrity check failed: %s", result)
	}
	return nil
}
