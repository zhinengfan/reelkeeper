package store

import (
	"errors"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Sentinel errors of the persistence layer: package-level values wrapped with
// %w so callers can match them with errors.Is.
var (
	// ErrNotFound reports that the requested row does not exist.
	ErrNotFound = errors.New("not found")

	// ErrExists reports that the row already exists. CreateTitle returns it on
	// a tmdb_id conflict and WriteArtifact on a path conflict.
	ErrExists = errors.New("already exists")

	// ErrArtifactConflict means the registered path belongs to different coordinates.
	ErrArtifactConflict = errors.New("artifact path is registered to different coordinates")

	// ErrInvalidTransition reports that registry.ValidTransition rejected the
	// move, or that the target/current state is not part of the lifecycle.
	// The row is left untouched when it is returned.
	ErrInvalidTransition = errors.New("invalid state transition")

	// ErrWithdrawn means the coordinate has a persisted withdrawal marker
	// WriteArtifact returns it instead of registering a row; the
	// caller must not treat the write as materialized. Restoring the marker
	// (`rk library restore --apply`) is the only way to allow the coordinate
	// again.
	ErrWithdrawn = errors.New("coordinates are withdrawn from the library")

	// ErrVersionConflict reports an optimistic CAS failure: the row exists but
	// its version/revision no longer matches the one the caller inspected. The
	// row is left untouched.
	ErrVersionConflict = errors.New("optimistic version conflict")

	ErrRetryDenied = errors.New("download retry requires the original grant")

	ErrRegistrationDenied = errors.New("download registration requires the original grant")

	ErrSaveIntentProtected = errors.New("active save intent protects this work")

	// Only a verified sync may issue a follow_favorite intent.
	ErrSaveModeUnsupported = errors.New("save mode cannot be created directly")
)

// sqliteConstraint is the primary SQLite result code SQLITE_CONSTRAINT (19).
// The driver may report an extended code such as SQLITE_CONSTRAINT_UNIQUE
// (2067) whose low byte is the primary code.
const sqliteConstraint = 19

// isConstraintViolation reports whether err is a SQLite constraint failure.
func isConstraintViolation(err error) bool {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return sqliteErr.Code()&0xff == sqliteConstraint
	}
	return false
}

func isUniqueViolation(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}
