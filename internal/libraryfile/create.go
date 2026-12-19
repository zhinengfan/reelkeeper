package libraryfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// linkFile is os.Link, replaceable in tests to simulate a filesystem without a
// usable atomic no-overwrite publish. Production always uses os.Link.
var linkFile = os.Link
var makeDirectory = os.Mkdir

// CreateStrmResult reports whether the file was created. When Created is false,
// Reason explains the protection decision and Existing holds the classification
// of what is occupying the path.
type CreateStrmResult struct {
	Created  bool
	Reason   string
	Existing Inspection
}

// CreateStrm writes content to path with non-overwriting semantics, using a
// guard created from mediaRoot for this one call.
func CreateStrm(mediaRoot, path, content string) (CreateStrmResult, error) {
	guard, err := NewRootGuard(mediaRoot)
	if err != nil {
		return CreateStrmResult{}, err
	}
	return CreateStrmChecked(guard, path, content)
}

// CreateStrmChecked writes content to path with non-overwriting semantics. The
// guard is the identity planned by the caller and is re-checked at the start and
// immediately before publication; a replaced root or target directory returns
// ErrRootChanged with no file written in either location.
func CreateStrmChecked(guard *RootGuard, path, content string) (CreateStrmResult, error) {
	return StrmPolicy{}.Create(guard, path, content)
}

func (policy StrmPolicy) Create(guard *RootGuard, path, content string) (result CreateStrmResult, err error) {
	if guard == nil {
		return CreateStrmResult{}, fmt.Errorf("libraryfile: CreateStrmChecked requires a root guard")
	}
	if err := guard.Check(); err != nil {
		return CreateStrmResult{}, err
	}
	candidate, err := guardedDestination(guard, path)
	if err != nil {
		return CreateStrmResult{}, err
	}
	if result, occupied, err := occupiedTarget(guard, candidate); occupied || err != nil {
		return result, err
	}
	var created strmDirectories
	defer func() {
		if err != nil && len(created) > 0 {
			err = errors.Join(err, created.cleanup(guard))
		}
	}()
	realDir, dirInfo, err := walkDir(guard, filepath.Dir(candidate), &policy, &created)
	if err != nil {
		return CreateStrmResult{}, err
	}
	// The directory walk may have taken time (or another process may have
	// created the file): re-check occupancy and the planned directory identity.
	if result, occupied, err := occupiedTarget(guard, candidate); occupied || err != nil {
		return result, err
	}
	if err := guard.CheckDir(realDir, dirInfo); err != nil {
		return CreateStrmResult{}, err
	}
	return policy.publish(guard, realDir, dirInfo, candidate, content, &WriteCheck{})
}

// occupiedTarget reports whether the path itself exists (regular file, symlink,
// dangling symlink, directory …), and classifies it for the caller.
func occupiedTarget(guard *RootGuard, candidate string) (CreateStrmResult, bool, error) {
	_, lstatErr := os.Lstat(candidate)
	switch {
	case lstatErr == nil:
		inspection := Inspect(guard.Lexical(), candidate)
		reason := "occupied path, refusing to overwrite"
		if inspection.Kind == KindDanglingLink {
			reason = "dangling symlink, refusing to follow or overwrite"
		}
		return CreateStrmResult{Created: false, Reason: reason, Existing: inspection}, true, nil
	case os.IsNotExist(lstatErr):
		return CreateStrmResult{}, false, nil
	default:
		return CreateStrmResult{}, false, fmt.Errorf("libraryfile: inspect target %q: %w", candidate, lstatErr)
	}
}

// EnsureDirWithinRoot creates dir and its missing parents, refusing any symlink
// component that resolves outside the real media root. It returns the resolved
// directory and its identity for the pre-publish re-check.
func EnsureDirWithinRoot(guard *RootGuard, dir string) (string, os.FileInfo, error) {
	return walkDir(guard, dir, nil, nil)
}

func walkDir(guard *RootGuard, dir string, p *StrmPolicy, created *strmDirectories) (string, os.FileInfo, error) {
	var base string
	switch {
	case WithinRoot(guard.Lexical(), dir):
		base = guard.Lexical()
	case WithinRoot(guard.Real(), dir):
		base = guard.Real()
	default:
		return "", nil, fmt.Errorf("libraryfile: directory %q is outside media root %q", dir, guard.Lexical())
	}
	rel, err := filepath.Rel(base, dir)
	if err != nil {
		return "", nil, fmt.Errorf("libraryfile: resolve directory %q: %w", dir, err)
	}
	current, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", nil, fmt.Errorf("libraryfile: resolve media root %q: %w", base, err)
	}
	if !WithinRoot(guard.Real(), current) {
		return "", nil, fmt.Errorf("libraryfile: media root %q resolves outside itself (%q)", base, current)
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(current, part)
		resolved, err := ensureComponent(guard, next, created, p != nil && created == nil)
		if err != nil {
			return current, nil, err
		}
		if resolved == "" {
			break
		}
		current = resolved
		if p != nil {
			if err := p.checkTraversal(guard, current); err != nil {
				return current, nil, err
			}
		}
	}
	realDir, err := filepath.EvalSymlinks(current)
	if err != nil {
		return "", nil, fmt.Errorf("libraryfile: resolve directory %q: %w", current, err)
	}
	if !WithinRoot(guard.Real(), realDir) {
		return "", nil, fmt.Errorf("libraryfile: %q resolves outside media_root (%q)", dir, realDir)
	}
	info, err := os.Stat(realDir)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = fmt.Errorf("not a directory")
		}
		return "", nil, fmt.Errorf("libraryfile: target directory %q unavailable: %w", realDir, err)
	}
	return realDir, info, nil
}

// ensureComponent resolves or creates one path component, tolerating a
// concurrent creator. It returns the directory to continue from.
func ensureComponent(guard *RootGuard, next string, created *strmDirectories, readOnly bool) (string, error) {
	for attempt := 0; attempt < 3; attempt++ {
		info, err := os.Lstat(next)
		switch {
		case err == nil && info.Mode()&os.ModeSymlink != 0:
			target, evalErr := filepath.EvalSymlinks(next)
			if evalErr != nil {
				return "", fmt.Errorf("libraryfile: resolve parent symlink %q: %w", next, evalErr)
			}
			targetInfo, statErr := os.Stat(target)
			if statErr != nil || !targetInfo.IsDir() {
				if statErr == nil {
					statErr = fmt.Errorf("not a directory")
				}
				return "", fmt.Errorf("libraryfile: parent symlink %q points to a non-directory: %w", next, statErr)
			}
			if !WithinRoot(guard.Real(), target) {
				return "", fmt.Errorf("libraryfile: parent symlink %q points outside media_root (%q)", next, target)
			}
			return target, nil
		case err == nil && info.IsDir():
			return next, nil
		case err == nil:
			return "", fmt.Errorf("libraryfile: parent %q is not a directory", next)
		case os.IsNotExist(err):
			if readOnly {
				return "", nil
			}
			// Do not create a directory with a root that is already gone: the
			// caller's slow L1 check is exactly when a mount can be swapped.
			if checkErr := guard.Check(); checkErr != nil {
				return "", checkErr
			}
			mkErr := makeDirectory(next, 0o755)
			if mkErr == nil && created != nil {
				info, err := os.Lstat(next)
				if err != nil || !info.IsDir() {
					return "", strmProblemf(ErrRootChanged, "cannot identify new directory %q, check for leftovers", next)
				}
				*created = append(*created, strmDirectory{next, info})
				return next, nil
			}
			if mkErr != nil && !os.IsExist(mkErr) {
				return "", fmt.Errorf("libraryfile: create parent %q: %w", next, mkErr)
			}
			// Loop once more: a concurrent creator may have made a symlink or a
			// file where we expected a directory.
		default:
			return "", fmt.Errorf("libraryfile: inspect parent %q: %w", next, err)
		}
	}
	return "", fmt.Errorf("libraryfile: parent %q changed repeatedly", next)
}

type strmDirectory struct {
	path string
	info os.FileInfo
}

type strmDirectories []strmDirectory

func (dirs strmDirectories) cleanup(guard *RootGuard) error {
	var failures []error
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		info, err := os.Lstat(d.path)
		if os.IsNotExist(err) {
			continue
		}
		if err == nil && (!info.IsDir() || !os.SameFile(d.info, info)) {
			err = ErrRootChanged
		}
		if err == nil {
			err = guard.CheckDir(d.path, d.info)
		}
		if err == nil {
			err = syscall.Rmdir(d.path)
		}
		if err != nil {
			failures = append(failures, strmProblemf(err, "possible leftover directory %q, check manually", d.path))
		}
	}
	return errors.Join(failures...)
}

func (p StrmPolicy) Preflight(guard *RootGuard, dir string) (string, error) {
	if err := guard.Check(); err != nil {
		return "", err
	}
	parent, info, err := walkDir(guard, dir, &p, nil)
	if err != nil {
		return parent, err
	}
	return parent, guard.CheckDir(parent, info)
}

var strmDirectoryMode = func(info os.FileInfo) os.FileMode { return info.Mode() }

func (p StrmPolicy) checkTraversal(guard *RootGuard, dir string) error {
	if !WithinRoot(guard.Real(), dir) {
		return ErrRootChanged
	}
	for dir != guard.Real() {
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return ErrRootChanged
		}
		perm := strmDirectoryMode(info).Perm()
		if perm == 0 && p.authorized(guard) {
			if err := guard.CheckDir(dir, info); err != nil {
				return err
			}
			dot, err := os.Stat(dir + string(filepath.Separator) + ".")
			if err != nil || !os.SameFile(info, dot) {
				return strmProblemf(errors.Join(ErrStrmPermission, err), "cannot traverse %q (0000) as the current process", dir)
			}
		} else if perm&0o100 == 0 || perm&0o011 == 0 {
			return strmProblemf(ErrStrmPermission, "directory mode %04o lacks owner or group/other search permission at %q, check inherited permissions and ACLs", perm, dir)
		}
		dir = filepath.Dir(dir)
	}
	return nil
}

var createTempStrm = func(dir string) (*os.File, string, error) {
	for attempt := 0; attempt < 32; attempt++ {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, "", fmt.Errorf("libraryfile: generate temp name: %w", err)
		}
		name := filepath.Join(dir, ".rk-strm-"+hex.EncodeToString(suffix[:])+".tmp")
		file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return file, name, nil
		}
		if !os.IsExist(err) {
			return nil, "", fmt.Errorf("libraryfile: create temp strm in %q: %w", dir, err)
		}
	}
	return nil, "", fmt.Errorf("libraryfile: could not allocate a unique temp strm name in %q", dir)
}
