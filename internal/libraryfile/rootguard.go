package libraryfile

// RootGuard pins the identity of the media root across a slow operation:
// `rk library reconcile --rebuild` plans against one mount, then the materializer
// runs a write-time L1 verification (network) before creating the file.
// Re-reading media_root at creation time is not enough — if the path now points
// at a different directory, the write would land in the replacement. The same
// guard object is created once and handed from planner to materializer, so every
// publish re-checks the exact root and target directory that were planned.
// Both spellings are pinned: the configured path (which may be a symlink or a
// mount alias) and the directory it resolves to. Replacing either one — the
// symlink target or the resolved directory itself — makes Check fail.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrRootChanged is returned when media_root (or the directory its symlink
// resolves to) is no longer the one that was planned.
var ErrRootChanged = errors.New("libraryfile: media_root changed before publication")

// RootGuard captures the identity of one media root.
type RootGuard struct {
	lexical  string
	real     string
	lexInfo  os.FileInfo
	realInfo os.FileInfo
}

type InvalidPathError struct{ error }

func (e *InvalidPathError) Unwrap() error { return e.error }

// NewRootGuard captures the identity of mediaRoot. The path must exist and be a
// directory; both the configured spelling and its resolved target are pinned.
func NewRootGuard(mediaRoot string) (*RootGuard, error) {
	trimmed := mediaRoot
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return nil, &InvalidPathError{fmt.Errorf("libraryfile: media root %q must be an absolute path", mediaRoot)}
	}
	lexical := filepath.Clean(trimmed)
	if lexical == string(filepath.Separator) {
		return nil, &InvalidPathError{fmt.Errorf("libraryfile: media root must not be the filesystem root")}
	}
	lexInfo, err := os.Stat(lexical)
	if err != nil {
		return nil, fmt.Errorf("libraryfile: media root %q: %w", lexical, err)
	}
	if !lexInfo.IsDir() {
		return nil, fmt.Errorf("libraryfile: media root %q is not a directory", lexical)
	}
	real, err := filepath.EvalSymlinks(lexical)
	if err != nil {
		return nil, fmt.Errorf("libraryfile: resolve media root %q: %w", lexical, err)
	}
	realInfo, err := os.Stat(real)
	if err != nil {
		return nil, fmt.Errorf("libraryfile: resolved media root %q: %w", real, err)
	}
	if !realInfo.IsDir() {
		return nil, fmt.Errorf("libraryfile: resolved media root %q is not a directory", real)
	}
	return &RootGuard{lexical: lexical, real: real, lexInfo: lexInfo, realInfo: realInfo}, nil
}

// Lexical is the configured spelling of the root.
func (g *RootGuard) Lexical() string { return g.lexical }

// Real is the directory the configured path resolved to when the guard was
// created.
func (g *RootGuard) Real() string {
	if g == nil {
		return ""
	}
	return g.real
}

// Identity returns the device and inode of the resolved media root. A plan
// written by one run carries them so a later apply can refuse a root that was
// re-pointed at another directory between preview and execution. ok is false on
// platforms without inode identity (the caller then compares paths only).
func (g *RootGuard) Identity() (device, inode uint64, ok bool) {
	if g == nil || g.real == "" {
		return 0, 0, false
	}
	return rootDeviceInode(g.realInfo)
}

// Check re-reads both spellings and fails when either identity changed.
func (g *RootGuard) Check() error {
	if g == nil {
		return fmt.Errorf("%w: root guard is not initialised", ErrRootChanged)
	}
	lexInfo, err := os.Stat(g.lexical)
	if err != nil || !lexInfo.IsDir() {
		if err == nil {
			err = fmt.Errorf("not a directory")
		}
		return fmt.Errorf("%w: media_root %q unavailable: %v", ErrRootChanged, g.lexical, err)
	}
	if !os.SameFile(g.lexInfo, lexInfo) {
		return fmt.Errorf("%w: media_root %q changed inode", ErrRootChanged, g.lexical)
	}
	real, err := filepath.EvalSymlinks(g.lexical)
	if err != nil {
		return fmt.Errorf("%w: resolve media_root %q: %v", ErrRootChanged, g.lexical, err)
	}
	realInfo, err := os.Stat(real)
	if err != nil || !realInfo.IsDir() {
		if err == nil {
			err = fmt.Errorf("not a directory")
		}
		return fmt.Errorf("%w: resolved media_root %q unavailable: %v", ErrRootChanged, real, err)
	}
	if !os.SameFile(g.realInfo, realInfo) {
		return fmt.Errorf("%w: media_root %q changed from %q to %q", ErrRootChanged, g.lexical, g.real, real)
	}
	return nil
}

// CheckDir re-checks the root and the target directory identity. It is called
// immediately before publishing a file: the directory must still be the one
// created/resolved under the same root, not a swapped mount.
func (g *RootGuard) CheckDir(dir string, planned os.FileInfo) error {
	if err := g.Check(); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = fmt.Errorf("not a directory")
		}
		return fmt.Errorf("%w: target directory %q unavailable: %v", ErrRootChanged, dir, err)
	}
	if planned != nil && !os.SameFile(planned, info) {
		return fmt.Errorf("%w: target directory %q replaced before publication", ErrRootChanged, dir)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("%w: resolve target directory %q: %v", ErrRootChanged, dir, err)
	}
	if !WithinRoot(g.real, realDir) {
		return fmt.Errorf("%w: target directory %q resolves outside media_root (%q)", ErrRootChanged, dir, realDir)
	}
	return nil
}

// DirectoryIdentity returns the device/inode of an existing directory, using the
// same platform rule as RootGuard.Identity. It lets a plan bind the exact parent
// directory it previewed (a same-path directory swapped for another one is a
// different identity) without serialising an os.FileInfo. ok is false when the
// path is not a directory or the platform has no inode identity.
func DirectoryIdentity(path string) (device, inode uint64, ok bool) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return 0, 0, false
	}
	return rootDeviceInode(info)
}

func (g *RootGuard) OpenRegular(path string) (*os.File, error) {
	if err := g.Check(); err != nil {
		return nil, err
	}
	root := g.Lexical()
	if !WithinRoot(root, path) {
		root = g.Real()
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return nil, fmt.Errorf("path %q escapes media root", path)
	}
	file, err := g.openRelative(rel)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	return file, nil
}
