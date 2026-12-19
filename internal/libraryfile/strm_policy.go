package libraryfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

var ErrStrmPermission = errors.New("insufficient media file or directory permissions")

type strmProblem struct {
	detail string
	cause  error
}

func (p *strmProblem) Error() string { return p.detail }
func (p *strmProblem) Unwrap() error { return p.cause }

func strmProblemf(cause error, format string, args ...any) error {
	return &strmProblem{detail: rklog.Redact(fmt.Sprintf(format, args...)), cause: cause}
}

func StrmDiagnostics(err error) string {
	var details []string
	var visit func(error)
	visit = func(err error) {
		switch e := err.(type) {
		case *strmProblem:
			details = append(details, e.detail)
		case interface{ Unwrap() []error }:
			for _, cause := range e.Unwrap() {
				visit(cause)
			}
		case interface{ Unwrap() error }:
			visit(e.Unwrap())
		}
	}
	visit(err)
	return strings.Join(details, ". ")
}

type StrmPolicy struct {
	ZeroModeRoot string
}

type WriteCheck struct {
	Path          string `json:"path"`
	DirectoryMode string `json:"directory_mode"`
	RootFallback  bool   `json:"root_fallback"`
	Stage         string `json:"stage"`
	Initial       string `json:"initial_mode"`
	Final         string `json:"final_mode"`
	Cleanup       string `json:"cleanup"`
}

var readUmask = func() (os.FileMode, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	return parseUmask(string(data))
}

func parseUmask(status string) (os.FileMode, bool) {
	for _, line := range strings.Split(status, "\n") {
		if value, ok := strings.CutPrefix(line, "Umask:"); ok {
			value = strings.TrimSpace(value)
			n, err := strconv.ParseUint(value, 8, 9)
			return os.FileMode(n), err == nil && len(value) == 4 && value[0] == '0'
		}
	}
	return 0, false
}

func (p StrmPolicy) CheckWrite(root, subdir string) (report WriteCheck, err error) {
	report.Stage = "check media root"
	report.Cleanup = "not needed"
	guard, err := NewRootGuard(root)
	if err != nil {
		return report, err
	}
	report.Stage = "check directory"
	if subdir == "" {
		subdir = "tv"
		if _, e := os.Lstat(filepath.Join(guard.Lexical(), subdir)); os.IsNotExist(e) {
			subdir = "."
			report.RootFallback = true
		}
	}
	if !filepath.IsLocal(subdir) || filepath.Clean(subdir) == "." && !report.RootFallback || slices.Contains(strings.Split(subdir, string(filepath.Separator)), "..") {
		return report, &InvalidPathError{errors.New("--subdir must name an existing relative directory below the media root")}
	}
	report.Path = filepath.Join(guard.Lexical(), subdir)
	info, err := os.Stat(report.Path)
	if err != nil {
		return report, err
	}
	if err = guard.CheckDir(report.Path, info); err != nil {
		return report, err
	}
	report.DirectoryMode = fmt.Sprintf("%04o", info.Mode().Perm())
	dir, err := p.Preflight(guard, report.Path)
	if err != nil {
		return report, err
	}
	if dir == guard.Real() && !report.RootFallback {
		return report, errors.New("subdirectory resolves to the media root")
	}
	_, err = p.publish(guard, dir, info, "", "rk write check\n", &report)
	if err == nil {
		report.Stage = "done"
	}
	return report, err
}

func (p StrmPolicy) authorized(guard *RootGuard) bool {
	return p.ZeroModeRoot == guard.Lexical() && guard.Real() != string(filepath.Separator)
}

func (p StrmPolicy) repair(guard *RootGuard, f *os.File, check func(string) (os.FileMode, error)) error {
	if !p.authorized(guard) {
		return strmProblemf(ErrStrmPermission, "temporary file mode 0000, repair disabled for this root, check ACL mapping")
	}
	mask, known := readUmask()
	if !known || mask&0644 != 0 {
		return strmProblemf(ErrStrmPermission, "temporary file mode 0000, cannot confirm Linux umask permits 0644")
	}
	mode, err := check(f.Name())
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if mode != 0 || info.Mode() != 0 || !singleLink(info) {
		return strmProblemf(ErrStrmPermission, "temporary file mode or link count changed")
	}
	if err := f.Chmod(0644); err != nil {
		return strmProblemf(errors.Join(ErrStrmPermission, err), "cannot repair temporary file mode")
	}
	return nil
}

func (p StrmPolicy) publish(guard *RootGuard, dir string, parent os.FileInfo, candidate, content string, report *WriteCheck) (result CreateStrmResult, err error) {
	probe := candidate == ""
	report.Stage = "create temporary file"
	if err = guard.CheckDir(dir, parent); err != nil {
		return
	}
	if probe {
		if err = guard.CheckDir(report.Path, parent); err != nil {
			return
		}
	}
	if err = p.checkTraversal(guard, dir); err != nil {
		return
	}
	f, tmp, err := createTempStrm(dir)
	if err != nil {
		return result, err
	}
	if probe {
		candidate = filepath.Join(report.Path, filepath.Base(tmp)+".link")
	}
	dest := filepath.Join(dir, filepath.Base(candidate))
	identity, err := f.Stat()
	linked := false
	report.Cleanup = "cleaned"
	defer func() {
		remove := func(path string) {
			if e := removeOwned(guard, dir, parent, path, identity); e != nil {
				report.Cleanup = "possible leftovers"
				err = errors.Join(err, strmProblemf(e, "possible leftover %q, check manually", path))
			}
		}
		remove(tmp)
		if e := f.Close(); e != nil {
			err = errors.Join(err, e)
		}
		if linked && (probe || err != nil) {
			remove(dest)
		}
		if err != nil {
			result.Created = false
		}
	}()
	if err != nil {
		return
	}
	check := func(path string) (os.FileMode, error) {
		if e := guard.CheckDir(filepath.Dir(candidate), parent); e != nil {
			return 0, e
		}
		if e := guard.CheckDir(dir, parent); e != nil {
			return 0, e
		}
		if e := p.checkTraversal(guard, dir); e != nil {
			return 0, e
		}
		info, e := os.Lstat(path)
		if e != nil {
			return 0, e
		}
		if !info.Mode().IsRegular() || !os.SameFile(identity, info) {
			return 0, fmt.Errorf("file %q replaced", path)
		}
		report.Final = fmt.Sprintf("%04o", info.Mode().Perm())
		return info.Mode(), nil
	}
	report.Stage = "check initial mode"
	report.Initial = fmt.Sprintf("%04o", identity.Mode().Perm())
	mode, err := check(tmp)
	if err != nil {
		return
	}
	if mode != identity.Mode() {
		return result, strmProblemf(ErrStrmPermission, "temporary file mode changed")
	}
	if mode == 0 {
		report.Stage = "repair mode"
		if err = p.repair(guard, f, check); err != nil {
			return
		}
		mode, err = check(tmp)
		if err != nil {
			return
		}
		if mode != 0644 {
			return result, strmProblemf(ErrStrmPermission, "repaired temporary file mode %s, expected 0644", report.Final)
		}
	}
	if mode.Perm()&0044 == 0 {
		return result, strmProblemf(ErrStrmPermission, "private temporary file mode %s lacks group/other read permission, check ACLs and process permissions", report.Final)
	}
	report.Stage = "write temporary file"
	if _, err = f.WriteString(content); err != nil {
		return
	}
	if err = f.Sync(); err != nil {
		return
	}
	verify := func(path string) error {
		actual, e := check(path)
		if e != nil {
			return e
		}
		if actual != mode {
			return strmProblemf(ErrStrmPermission, "file mode changed from %04o to %s", mode.Perm(), report.Final)
		}
		return nil
	}
	report.Stage = "publish hard link"
	if err = verify(tmp); err != nil {
		return
	}
	if e := linkFile(tmp, dest); e != nil {
		if !probe && os.IsExist(e) {
			return CreateStrmResult{Reason: "path created concurrently, refusing to overwrite", Existing: Inspect(guard.Lexical(), candidate)}, nil
		}
		return result, fmt.Errorf("exclusive publication failed (hard links may be unsupported): %w", e)
	}
	linked = true
	report.Stage = "verify publication"
	if err = verify(dest); err != nil {
		return
	}
	report.Stage = "clean up"
	return CreateStrmResult{Created: true}, nil
}

func removeOwned(guard *RootGuard, dir string, parent os.FileInfo, path string, identity os.FileInfo) error {
	if err := guard.CheckDir(dir, parent); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if identity == nil || !info.Mode().IsRegular() || !os.SameFile(identity, info) {
		return errors.New("identity unknown, left in place")
	}
	return os.Remove(path)
}
