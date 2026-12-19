package libraryfile

// Creating one strm must never replace an existing path, must
// not follow a parent symlink out of the library, and must treat a dangling
// symlink as occupied.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCreateStrmCreatesOnceAndNeverOverwrites(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
	content := "http://nas:7570/hls?tmdb=1&type=tv&season=1&ep=1\n"

	outcome, err := CreateStrm(root, path, content)
	if err != nil || !outcome.Created {
		t.Fatalf("CreateStrm = %+v / %v, want created", outcome, err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != content {
		t.Fatalf("created file = %q / %v", body, err)
	}

	// A second call is a protection decision, not an overwrite.
	outcome, err = CreateStrm(root, path, "DIFFERENT CONTENT\n")
	if err != nil {
		t.Fatalf("second CreateStrm: %v", err)
	}
	if outcome.Created {
		t.Fatal("CreateStrm overwrote an existing path")
	}
	if !strings.Contains(outcome.Reason, "refusing to overwrite") {
		t.Fatalf("reason = %q", outcome.Reason)
	}
	body, err = os.ReadFile(path)
	if err != nil || string(body) != content {
		t.Fatalf("existing file was modified: %q / %v", body, err)
	}
}

func TestCreateStrmPreservesExactPath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "show.strm ")
	outcome, err := CreateStrm(root, path, "content\n")
	if err != nil || !outcome.Created {
		t.Fatalf("create = %+v, err = %v", outcome, err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "content\n" {
		t.Fatalf("read exact destination = %q, %v", body, err)
	}
}

func TestCreateStrmProtectsRealFileAndDanglingLink(t *testing.T) {
	root := t.TempDir()
	realPath := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(realPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realPath, []byte("REAL VIDEO DATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	outcome, err := CreateStrm(root, realPath, "rk content\n")
	if err != nil {
		t.Fatalf("CreateStrm(real file): %v", err)
	}
	if outcome.Created {
		t.Fatal("CreateStrm replaced a real file")
	}
	if body, _ := os.ReadFile(realPath); string(body) != "REAL VIDEO DATA" {
		t.Fatalf("real file changed: %q", body)
	}

	linkPath := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E02.strm")
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	outcome, err = CreateStrm(root, linkPath, "rk content\n")
	if err != nil {
		t.Fatalf("CreateStrm(dangling link): %v", err)
	}
	if outcome.Created {
		t.Fatal("CreateStrm replaced a dangling symlink")
	}
	if outcome.Existing.Kind != KindDanglingLink {
		t.Fatalf("existing kind = %q, want %q", outcome.Existing.Kind, KindDanglingLink)
	}
	if target, err := os.Readlink(linkPath); err != nil || !strings.HasSuffix(target, "does-not-exist") {
		t.Fatalf("dangling link changed: %q / %v", target, err)
	}

	if got := Inspect(root, linkPath); got.Kind != KindDanglingLink {
		t.Fatalf("Inspect(dangling link) = %+v, want %q", got, KindDanglingLink)
	}
}

func TestCreateStrmRefusesParentSymlinkOutsideRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "tv")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	path := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
	_, err := CreateStrm(root, path, "content\n")
	if err == nil {
		t.Fatal("CreateStrm followed a parent symlink out of the media root")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "剧 (2020)", "剧 S01E01.strm")); !os.IsNotExist(statErr) {
		t.Fatalf("CreateStrm wrote outside the media root: %v", statErr)
	}
}

func TestCreateStrmSupportsSymlinkedMediaRoot(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-media")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(base, "media")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	// Path spelled through the symlink.
	lexicalPath := filepath.Join(linkRoot, "tv", "剧 (2020)", "剧 S01E01.strm")
	outcome, err := CreateStrm(linkRoot, lexicalPath, "http://nas/hls?tmdb=1&type=tv&season=1&ep=1\n")
	if err != nil || !outcome.Created {
		t.Fatalf("CreateStrm(lexical) = %+v / %v", outcome, err)
	}
	if _, err := os.Stat(filepath.Join(realRoot, "tv", "剧 (2020)", "剧 S01E01.strm")); err != nil {
		t.Fatalf("file is not in the real root: %v", err)
	}
	if got := Inspect(linkRoot, lexicalPath); got.Kind != KindManagedStrm {
		t.Fatalf("Inspect through symlink root = %+v", got)
	}

	// A path spelled through the resolved root is the same library, not an escape.
	resolvedRoot, err := filepath.EvalSymlinks(linkRoot)
	if err != nil {
		t.Fatal(err)
	}
	realPath := filepath.Join(resolvedRoot, "tv", "剧 (2020)", "剧 S01E02.strm")
	if got := Inspect(linkRoot, realPath); got.Kind != KindMissing {
		t.Fatalf("Inspect(real spelling) = %+v, want missing (not outside-root)", got)
	}
	outcome, err = CreateStrm(linkRoot, realPath, "http://nas/hls?tmdb=1&type=tv&season=1&ep=2\n")
	if err != nil || !outcome.Created {
		t.Fatalf("CreateStrm(real spelling) = %+v / %v", outcome, err)
	}
}

func TestCreateStrmRejectsRelativeAndOutsidePaths(t *testing.T) {
	root := t.TempDir()
	if _, err := CreateStrm(root, "tv/剧 S01E01.strm", "x"); err == nil {
		t.Fatal("CreateStrm accepted a relative target")
	}
	if _, err := CreateStrm(root, filepath.Join(root, "..", "escape.strm"), "x"); err == nil {
		t.Fatal("CreateStrm accepted a target outside the root")
	}
	if _, err := CreateStrm(filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "x.strm"), "x"); err == nil {
		t.Fatal("CreateStrm accepted a missing media root")
	}
}

// TestCreateStrmPublishesMaterializationReadableMode is the regression:
// os.CreateTemp made a 0600 temp file and the hard link
// published it as 0600, while normal materialization writes 0644 (masked by the
// process umask). The published file must match the materializer's mode and be
// readable by another process (the media server).
func TestCreateStrmPublishesMaterializationReadableMode(t *testing.T) {
	root := t.TempDir()
	reference := filepath.Join(root, "reference.strm")
	if err := os.WriteFile(reference, []byte("reference\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	referenceInfo, err := os.Stat(reference)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
	outcome, err := CreateStrm(root, path, "http://nas/hls?tmdb=1&type=tv&season=1&ep=1\n")
	if err != nil || !outcome.Created {
		t.Fatalf("CreateStrm = %+v / %v", outcome, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat published strm: %v", err)
	}
	if got, want := info.Mode().Perm(), referenceInfo.Mode().Perm(); got != want {
		t.Fatalf("published mode = %04o, want the materializer mode %04o (umask semantics)", got, want)
	}
	if referenceInfo.Mode().Perm()&0o044 == 0 {
		t.Skipf("process umask %04o removes group/other read; media server must share the user", referenceInfo.Mode().Perm())
	}
	if info.Mode().Perm()&0o044 == 0 {
		t.Fatalf("published mode %04o is not group/other readable; media server cannot read it", info.Mode().Perm())
	}
	// Another process can actually read the file.
	read := exec.Command("/bin/sh", "-c", `cat "$1" >/dev/null`, "sh", path)
	if output, err := read.CombinedOutput(); err != nil {
		t.Fatalf("another process cannot read the strm: %v (%s)", err, output)
	}
}

// TestCreateStrmCheckedRejectsRootReplaced covers both spellings: the real
// directory is swapped, or the configured symlink starts pointing elsewhere.
// Neither the original nor the replacement root may receive a file.
func TestCreateStrmCheckedRejectsRootReplaced(t *testing.T) {
	content := "http://nas/hls?tmdb=1&type=tv&season=1&ep=1\n"

	t.Run("real root replaced", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "media")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		guard, err := NewRootGuard(root)
		if err != nil {
			t.Fatalf("NewRootGuard: %v", err)
		}
		candidate := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
		moved := root + ".old"
		if err := os.Rename(root, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := CreateStrmChecked(guard, candidate, content); !errors.Is(err, ErrRootChanged) {
			t.Fatalf("CreateStrmChecked err = %v, want ErrRootChanged", err)
		}
		assertNoFile(t, candidate)
		assertNoFile(t, filepath.Join(moved, "tv", "剧 (2020)", "剧 S01E01.strm"))
	})

	t.Run("symlink target replaced", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real")
		linkRoot := filepath.Join(base, "media")
		if err := os.MkdirAll(realRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realRoot, linkRoot); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		guard, err := NewRootGuard(linkRoot)
		if err != nil {
			t.Fatalf("NewRootGuard: %v", err)
		}
		candidate := filepath.Join(linkRoot, "tv", "剧 (2020)", "剧 S01E01.strm")
		moved := realRoot + ".old"
		if err := os.Rename(realRoot, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(realRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := CreateStrmChecked(guard, candidate, content); !errors.Is(err, ErrRootChanged) {
			t.Fatalf("CreateStrmChecked err = %v, want ErrRootChanged", err)
		}
		assertNoFile(t, filepath.Join(realRoot, "tv", "剧 (2020)", "剧 S01E01.strm"))
		assertNoFile(t, filepath.Join(moved, "tv", "剧 (2020)", "剧 S01E01.strm"))
	})

	t.Run("symlink itself replaced", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real")
		linkRoot := filepath.Join(base, "media")
		if err := os.MkdirAll(realRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realRoot, linkRoot); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		guard, err := NewRootGuard(linkRoot)
		if err != nil {
			t.Fatalf("NewRootGuard: %v", err)
		}
		candidate := filepath.Join(linkRoot, "tv", "剧 (2020)", "剧 S01E01.strm")
		movedLink := linkRoot + ".old"
		newReal := filepath.Join(base, "new-real")
		if err := os.Rename(linkRoot, movedLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(newReal, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(newReal, linkRoot); err != nil {
			t.Fatal(err)
		}
		if _, err := CreateStrmChecked(guard, candidate, content); !errors.Is(err, ErrRootChanged) {
			t.Fatalf("CreateStrmChecked err = %v, want ErrRootChanged", err)
		}
		assertNoFile(t, filepath.Join(newReal, "tv", "剧 (2020)", "剧 S01E01.strm"))
		assertNoFile(t, filepath.Join(realRoot, "tv", "剧 (2020)", "剧 S01E01.strm"))
	})
}

func TestRootGuardCheckDirRejectsDirectorySwap(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "media")
	dir := filepath.Join(root, "tv", "剧 (2020)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	planned, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	moved := dir + ".old"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := guard.CheckDir(dir, planned); !errors.Is(err, ErrRootChanged) {
		t.Fatalf("CheckDir err = %v, want ErrRootChanged", err)
	}
}

func assertNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected file at %q: %v", path, err)
	}
}

// TestCreateStrmRefusesWhenAtomicPublishUnavailable: no direct-write fallback.
// If the filesystem cannot hard-link, the call must write nothing, report why,
// and remain retryable (no partial strm, no temp file).
func TestCreateStrmRefusesWhenAtomicPublishUnavailable(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
	content := "http://nas/hls?tmdb=1&type=tv&season=1&ep=1\n"

	original := linkFile
	linkFile = func(string, string) error { return syscall.ENOTSUP }
	defer func() { linkFile = original }()

	_, err := CreateStrm(root, path, content)
	if err == nil || !strings.Contains(err.Error(), "exclusive publication failed") {
		t.Fatalf("CreateStrm err = %v, want an explicit atomic-publish refusal", err)
	}
	assertNoFile(t, path)
	_ = filepath.WalkDir(root, func(p string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		if strings.HasPrefix(entry.Name(), ".rk-strm-") {
			t.Fatalf("leftover temp file after a refused publish: %s", p)
		}
		return nil
	})

	// The state is retryable: once the filesystem supports the atomic operation,
	// the same call succeeds.
	linkFile = original
	outcome, err := CreateStrm(root, path, content)
	if err != nil || !outcome.Created {
		t.Fatalf("retry after refusal = %+v / %v, want created", outcome, err)
	}
}

// TestCreateFileExclusiveNeverTruncates covers the plan-out primitive directly.
func TestCreateFileExclusiveNeverTruncates(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "registry.db")
	if err := os.WriteFile(existing, []byte("SQLite format 3\x00payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CreateFileExclusive(existing, []byte("plan")); !errors.Is(err, ErrFileExists) {
		t.Fatalf("CreateFileExclusive(existing) = %v, want ErrFileExists", err)
	}
	if body, err := os.ReadFile(existing); err != nil || !strings.HasPrefix(string(body), "SQLite format 3") {
		t.Fatalf("existing file changed: %q (err=%v)", body, err)
	}

	link := filepath.Join(dir, "plan-link.json")
	if err := os.Symlink(existing, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := CreateFileExclusive(link, []byte("plan")); !errors.Is(err, ErrFileExists) {
		t.Fatalf("CreateFileExclusive(symlink) = %v, want ErrFileExists", err)
	}
	if target, err := os.Readlink(link); err != nil || target != existing {
		t.Fatalf("symlink changed: %q (err=%v)", target, err)
	}

	fresh := filepath.Join(dir, "plan.json")
	if err := CreateFileExclusive(fresh, []byte("plan\n")); err != nil {
		t.Fatalf("CreateFileExclusive(fresh): %v", err)
	}
	if body, err := os.ReadFile(fresh); err != nil || string(body) != "plan\n" {
		t.Fatalf("fresh file = %q (err=%v)", body, err)
	}
	if err := CreateFileExclusive(fresh, []byte("other")); !errors.Is(err, ErrFileExists) {
		t.Fatalf("second CreateFileExclusive = %v, want ErrFileExists", err)
	}
	if body, _ := os.ReadFile(fresh); string(body) != "plan\n" {
		t.Fatalf("fresh file overwritten: %q", body)
	}
}
