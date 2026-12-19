package libraryfile

// Non-overwriting creation of one plain file. `rk library cleanup --plan-out`
// writes the operator's apply plan; it must never truncate an existing file —
// a typo pointing at registry.db, an existing strm, or a symlink to either would
// silently destroy library or registry data before the operator sees the plan.
// CreateFileExclusive is the same "create only if absent" rule the strm
// publisher uses, without the media-root assumptions (a plan file may live in
// the data directory or /tmp): it reuses the O_EXCL branch of publishExclusive
// (create, write, fsync, close; a failed write removes the partial file). There
// is no overwrite option.

import (
	"errors"
	"fmt"
	"os"
)

// ErrFileExists marks a CreateFileExclusive call whose target already exists
// (regular file, directory, or symlink — including a dangling one).
var ErrFileExists = errors.New("libraryfile: target already exists; refusing to overwrite")

// CreateFileExclusive creates path with content, failing if anything already
// occupies the path. It never follows or replaces a symlink and never truncates.
func CreateFileExclusive(path string, content []byte) error {
	return CreateFileExclusiveMode(path, content, 0o644)
}

// CreateFileExclusiveMode is CreateFileExclusive with an explicit permission
// request. Migration plans carry the exact bytes of existing files (a strm's URL
// can hold signed query parameters), so they are created 0600 instead of 0644.
func CreateFileExclusiveMode(path string, content []byte, perm os.FileMode) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w: %s", ErrFileExists, path)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("libraryfile: inspect %q: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if os.IsExist(err) {
			// A concurrent creator won the race; the same rule applies.
			return fmt.Errorf("%w: %s", ErrFileExists, path)
		}
		return fmt.Errorf("libraryfile: create %q: %w", path, err)
	}
	op := "write"
	if _, err = file.Write(content); err == nil {
		op, err = "sync", file.Sync()
	}
	created, statErr := file.Stat()
	if closeErr := file.Close(); err == nil {
		op, err = "close", closeErr
	}
	if err == nil {
		return nil
	}
	// The directory entry may have been replaced while we wrote the file.
	if current, lookupErr := os.Lstat(path); lookupErr == nil && statErr == nil && os.SameFile(created, current) {
		_ = os.Remove(path)
	}
	return fmt.Errorf("libraryfile: %s %q: %w", op, path, err)
}
