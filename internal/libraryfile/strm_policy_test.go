package libraryfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStrmModePolicy(t *testing.T) {
	create, mask := createTempStrm, readUmask
	defer func() { createTempStrm, readUmask = create, mask }()
	for _, tc := range []struct {
		name           string
		mode, mask     os.FileMode
		known, success bool
	}{
		{"允许", 0, 0022, true, true}, {"未知", 0, 0, false, false}, {"严格", 0, 0027, true, false}, {"未启用", 0, 0, true, false}, {"另一根", 0, 0, true, false}, {"私有", 0600, 0, true, false}, {"普通", 0644, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			policy := StrmPolicy{ZeroModeRoot: root}
			switch tc.name {
			case "未启用":
				policy.ZeroModeRoot = ""
			case "另一根":
				policy.ZeroModeRoot = t.TempDir()
			}
			createTempStrm = func(dir string) (*os.File, string, error) {
				f, path, err := create(dir)
				if err == nil {
					err = f.Chmod(tc.mode)
				}
				return f, path, err
			}
			readUmask = func() (os.FileMode, bool) { return tc.mask, tc.known }
			report, err := policy.CheckWrite(root, "")
			if (err == nil) != tc.success || err != nil && !errors.Is(err, ErrStrmPermission) || report.Cleanup != "cleaned" {
				t.Fatalf("%+v %v", report, err)
			}
			if tc.success && report.Final != "0644" {
				t.Fatal(report)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatal(entries, err)
			}
			guard, err := NewRootGuard(root)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "tv", "新剧", "01.strm")
			result, err := policy.Create(guard, path, "test")
			if result.Created != tc.success || (err == nil) != tc.success {
				t.Fatal(result, err)
			}
			if tc.success {
				info, err := os.Stat(path)
				if err != nil || info.Mode().Perm() != 0644 {
					t.Fatal(info, err)
				}
			} else {
				assertNoFile(t, path)
				want := "repair disabled"
				switch tc.name {
				case "未知", "严格":
					want = "cannot confirm Linux umask"
				case "私有":
					want = "private temporary file mode 0600"
				}
				detail := StrmDiagnostics(fmt.Errorf("https://user:password@example.test/?token=hidden: %w", err))
				if !strings.Contains(detail, fmt.Sprintf("%04o", tc.mode)) || !strings.Contains(detail, want) || strings.Contains(detail, "example.test") {
					t.Fatal(detail)
				}
			}
		})
	}
}

func TestStrmPostLinkChecks(t *testing.T) {
	original := linkFile
	defer func() { linkFile = original }()
	for _, replace := range []bool{true, false} {
		root := t.TempDir()
		path := filepath.Join(root, "01.strm")
		linkFile = func(tmp, dest string) error {
			if err := os.Link(tmp, dest); err != nil {
				return err
			}
			if !replace {
				return os.Chmod(dest, 0600)
			}
			if err := os.Remove(dest); err != nil {
				return err
			}
			return os.WriteFile(dest, []byte("user"), 0600)
		}
		_, err := CreateStrm(root, path, "test")
		if replace {
			data, readErr := os.ReadFile(path)
			if err == nil || !strings.Contains(StrmDiagnostics(err), path) || !strings.Contains(err.Error(), "possible leftover") || readErr != nil || string(data) != "user" {
				t.Fatal(string(data), err, readErr)
			}
		} else {
			if !errors.Is(err, ErrStrmPermission) {
				t.Fatal(err)
			}
			assertNoFile(t, path)
		}
	}
}

func TestParseUmask(t *testing.T) {
	if n, ok := parseUmask("Name:\trk\nUmask:\t0022\n"); !ok || n != 0022 {
		t.Fatal(n, ok)
	}
	for _, bad := range []string{"", "Umask:", "Umask: 0008", "Umask: 000", "Umask: 0022 x"} {
		if _, ok := parseUmask(bad); ok {
			t.Fatal(bad)
		}
	}
}

func TestNewShowWithoutTraversal(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "tv")
	if err := os.Mkdir(tv, 0755); err != nil {
		t.Fatal(err)
	}
	old := makeDirectory
	defer func() { makeDirectory = old }()
	makeDirectory = func(path string, _ os.FileMode) error { return os.Mkdir(path, 0700) }
	path := filepath.Join(tv, "新剧", "01.strm")
	for attempt := 0; attempt < 2; attempt++ {
		_, err := CreateStrm(root, path, "test")
		if !errors.Is(err, ErrStrmPermission) || !strings.Contains(err.Error(), "search permission") {
			t.Fatal(err)
		}
		assertNoFile(t, path)
		assertNoFile(t, filepath.Dir(path))
	}
	if info, err := os.Stat(tv); err != nil || !info.IsDir() {
		t.Fatal(info, err)
	}
}

func TestZeroModeReplacementBeforeRepair(t *testing.T) {
	root := t.TempDir()
	create, mask := createTempStrm, readUmask
	defer func() { createTempStrm, readUmask = create, mask }()
	var path string
	createTempStrm = func(dir string) (*os.File, string, error) {
		f, tmp, err := create(dir)
		if err != nil {
			t.Fatal(err)
		}
		path = tmp
		return f, tmp, f.Chmod(0)
	}
	readUmask = func() (os.FileMode, bool) {
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("user"), 0600); err != nil {
			t.Fatal(err)
		}
		return 0022, true
	}
	report, err := (StrmPolicy{ZeroModeRoot: root}).CheckWrite(root, "")
	if err == nil || report.Cleanup != "possible leftovers" {
		t.Fatal(report, err)
	}
	for name, perm := range map[string]os.FileMode{path: 0600, path + ".old": 0} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != perm {
			t.Fatal(info, err)
		}
	}
}

func TestStrmPrivateSubdirectories(t *testing.T) {
	for _, kind := range []string{"existing", "symlink", "concurrent"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "tv")
			private := dir
			switch kind {
			case "existing":
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				private = filepath.Join(root, "private")
				target := filepath.Join(private, "shows")
				if err := os.Mkdir(private, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(target, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, dir); err != nil {
					t.Fatal(err)
				}
			case "concurrent":
				old := makeDirectory
				defer func() { makeDirectory = old }()
				makeDirectory = func(path string, mode os.FileMode) error {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
					return os.ErrExist
				}
			}
			path := filepath.Join(dir, "01.strm")
			for attempt := 0; attempt < 2; attempt++ {
				if _, err := CreateStrm(root, path, "test"); !errors.Is(err, ErrStrmPermission) {
					t.Fatalf("attempt %d: %v", attempt, err)
				}
				assertNoFile(t, path)
				if info, err := os.Stat(private); err != nil || info.Mode().Perm() != 0700 {
					t.Fatal(info, err)
				}
			}
		})
	}
}

func TestStrmCleanupKeepsChangedDirectories(t *testing.T) {
	for _, kind := range []string{"replaced", "occupied"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "tv", "新剧")
			original := createTempStrm
			defer func() { createTempStrm = original }()
			createTempStrm = func(path string) (*os.File, string, error) {
				if kind == "replaced" {
					if err := os.Rename(path, path+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0755); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(filepath.Join(path, "user"), []byte("user"), 0600); err != nil {
					t.Fatal(err)
				}
				return nil, "", os.ErrPermission
			}
			_, err := CreateStrm(root, filepath.Join(dir, "01.strm"), "test")
			if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "possible leftover") || !strings.Contains(err.Error(), dir) {
				t.Fatal(err)
			}
			detail := StrmDiagnostics(errors.Join(fmt.Errorf("upstream: %w", err), errors.New("secret")))
			if !strings.Contains(detail, dir) || !strings.Contains(detail, "possible leftover") || strings.Contains(detail, "upstream") || strings.Contains(detail, "secret") {
				t.Fatal(detail)
			}
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				t.Fatal(info, err)
			}
			if kind == "occupied" {
				if data, err := os.ReadFile(filepath.Join(dir, "user")); err != nil || string(data) != "user" {
					t.Fatal(string(data), err)
				}
			}
		})
	}
}

func TestZeroModeTraversal(t *testing.T) {
	original := strmDirectoryMode
	defer func() { strmDirectoryMode = original }()
	root := t.TempDir()
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatal(err)
	}
	policy := StrmPolicy{ZeroModeRoot: root}
	dir := filepath.Join(root, "tv", "show")
	path := filepath.Join(dir, "one.strm")
	strmDirectoryMode = func(os.FileInfo) os.FileMode { return 0 }
	if result, err := policy.Create(guard, path, "one"); err != nil || !result.Created {
		t.Fatal(result, err)
	}
	if _, err := policy.CheckWrite(root, "tv/show"); err != nil {
		t.Fatal(err)
	}
	for _, other := range []StrmPolicy{{}, {ZeroModeRoot: filepath.Dir(root)}} {
		if _, err := other.CheckWrite(root, "tv/show"); !errors.Is(err, ErrStrmPermission) {
			t.Fatal(err)
		}
	}
	before, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	oldLink := linkFile
	defer func() { linkFile = oldLink }()
	linkFile = func(src, dst string) error {
		strmDirectoryMode = func(os.FileInfo) os.FileMode { return 0700 }
		return oldLink(src, dst)
	}
	second := filepath.Join(dir, "two.strm")
	if _, err := policy.Create(guard, second, "two"); !errors.Is(err, ErrStrmPermission) {
		t.Fatal(err)
	}
	assertNoFile(t, second)
	after, err := os.Stat(dir)
	if err != nil || before.Mode() != after.Mode() {
		t.Fatal(after, err)
	}
}

func TestZeroModeSpecialBits(t *testing.T) {
	original := strmDirectoryMode
	defer func() { strmDirectoryMode = original }()
	for _, bit := range []struct {
		name string
		mode os.FileMode
	}{
		{"sticky", os.ModeSticky}, {"setgid", os.ModeSetgid}, {"setuid", os.ModeSetuid},
	} {
		for _, actual := range []os.FileMode{0755, 0000} {
			t.Run(fmt.Sprintf("%s/kernel-%04o", bit.name, actual), func(t *testing.T) {
				root := t.TempDir()
				dir := filepath.Join(root, "tv")
				if err := os.Mkdir(dir, actual); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(dir)
				guard, err := NewRootGuard(root)
				if err != nil {
					t.Fatal(err)
				}
				strmDirectoryMode = func(info os.FileInfo) os.FileMode { return info.Mode().Type() | bit.mode }
				_, access := os.Stat(dir + string(filepath.Separator) + ".")
				policy := StrmPolicy{ZeroModeRoot: root}
				_, err = policy.Preflight(guard, dir)
				if access != nil {
					if !errors.Is(access, os.ErrPermission) || !errors.Is(err, os.ErrPermission) || !errors.Is(err, ErrStrmPermission) {
						t.Fatalf("kernel=%v preflight=%v", access, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := policy.CheckWrite(root, "tv"); err != nil {
					t.Fatal(err)
				}
				if _, err := (StrmPolicy{}).Preflight(guard, dir); !errors.Is(err, ErrStrmPermission) {
					t.Fatalf("unauthorized preflight=%v", err)
				}
			})
		}
	}
}

func TestActualZeroModeTraversal(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "tv")
	if err := os.Mkdir(dir, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	_, access := os.Stat(dir + string(filepath.Separator) + ".")
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = (StrmPolicy{ZeroModeRoot: root}).Preflight(guard, dir)
	if (access == nil) != (err == nil) {
		t.Fatalf("kernel=%v preflight=%v", access, err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0 {
		t.Fatal(info, err)
	}
	t.Logf("kernel=%v preflight=%v", access, err)
}

func TestPreflightStopsBeforeMissingDirectories(t *testing.T) {
	root := t.TempDir()
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatal(err)
	}
	tv := filepath.Join(root, "tv")
	if err := os.Mkdir(tv, 0755); err != nil {
		t.Fatal(err)
	}
	policy := StrmPolicy{ZeroModeRoot: root}
	target := filepath.Join(tv, "show", "season")
	parent, err := policy.Preflight(guard, target)
	if err != nil || parent != filepath.Join(guard.Real(), "tv") {
		t.Fatal(parent, err)
	}
	assertNoFile(t, filepath.Join(tv, "show"))
	if err := os.Symlink(t.TempDir(), filepath.Join(tv, "show")); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Preflight(guard, target); err == nil {
		t.Fatal("accepted escaped parent")
	}
}
