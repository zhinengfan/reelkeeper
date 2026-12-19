package libraryfile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type publishFixture struct {
	base    string
	root    string
	staging string
	guard   *RootGuard
	source  string
	content []byte
}

func newPublishFixture(t *testing.T) *publishFixture {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "media")
	staging := filepath.Join(base, "staging")
	for _, dir := range []string{root, staging} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	content := []byte("verified episode bytes")
	source := filepath.Join(staging, "Show.S01E01.2160p.mkv")
	if err := os.WriteFile(source, content, 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	return &publishFixture{base: base, root: root, staging: staging, guard: guard, source: source, content: content}
}

func (f *publishFixture) dest() string {
	return filepath.Join(f.root, "tv", "Show (2024)", "Show S01E01.4K.mkv")
}

func sha256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func assertNoPublishTemp(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		if strings.HasPrefix(entry.Name(), ".rk-publish-") {
			t.Errorf("leftover private temp file: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

func TestPublishFileFreshHardlink(t *testing.T) {
	f := newPublishFixture(t)
	evidence, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest()))
	if err != nil {
		t.Fatalf("PublishFile: %v", err)
	}
	if evidence.Path != f.dest() || evidence.Adopted {
		t.Fatalf("evidence = %+v", evidence)
	}
	if evidence.Size != int64(len(f.content)) || evidence.SHA256 != sha256Hex(f.content) {
		t.Fatalf("evidence size/hash = %d/%s", evidence.Size, evidence.SHA256)
	}
	if evidence.Dev == 0 || evidence.Ino == 0 {
		t.Fatalf("evidence has no device/inode: %+v", evidence)
	}
	sourceInfo, err := os.Stat(f.source)
	if err != nil {
		t.Fatalf("source disappeared: %v", err)
	}
	destInfo, err := os.Stat(f.dest())
	if err != nil {
		t.Fatalf("destination missing: %v", err)
	}
	if !os.SameFile(sourceInfo, destInfo) {
		t.Fatal("destination is not the source inode")
	}
	if body, err := os.ReadFile(f.dest()); err != nil || string(body) != string(f.content) {
		t.Fatalf("destination content = %q / %v", body, err)
	}
	assertNoPublishTemp(t, f.root)
}

func TestPublishFilePreservesTrailingWhitespaceSource(t *testing.T) {
	for _, suffix := range []string{" ", "\t"} {
		t.Run(fmt.Sprintf("%q", suffix), func(t *testing.T) {
			f := newPublishFixture(t)
			requested := f.source + suffix
			body := []byte("exact whitespace source")
			if err := os.WriteFile(requested, body, 0o644); err != nil {
				t.Fatal(err)
			}
			evidence, err := PublishHardlinkOnly(context.Background(), f.guard, requested, f.dest(), preparedFor(requested, f.dest()))
			if err != nil {
				t.Fatalf("PublishFile exact source %q: %v", requested, err)
			}
			dev, ino, ok := fileIdentity(requested)
			if !ok || evidence.Dev != dev || evidence.Ino != ino {
				t.Fatalf("source identity = %d/%d/%v, evidence = %+v", dev, ino, ok, evidence)
			}
			if evidence.Size != int64(len(body)) || evidence.SHA256 != sha256Hex(body) {
				t.Fatalf("source evidence size/hash = %d/%s", evidence.Size, evidence.SHA256)
			}
			if got, err := os.ReadFile(f.dest()); err != nil || string(got) != string(body) {
				t.Fatalf("published content = %q / %v", got, err)
			}
		})
	}
}

func TestPublishFileMissingWhitespaceSourceDoesNotUseTrimmedSibling(t *testing.T) {
	for _, suffix := range []string{" ", "\t"} {
		t.Run(fmt.Sprintf("%q", suffix), func(t *testing.T) {
			f := newPublishFixture(t)
			requested := f.source + suffix
			if _, err := PublishHardlinkOnly(context.Background(), f.guard, requested, f.dest(), preparedFor(requested, f.dest())); !errors.Is(err, ErrSourceInvalid) {
				t.Fatalf("missing exact source %q = %v, want ErrSourceInvalid", requested, err)
			}
			if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
				t.Fatalf("missing source published a destination: %v", err)
			}
			if body, err := os.ReadFile(f.source); err != nil || string(body) != string(f.content) {
				t.Fatalf("trimmed sibling source changed: %q / %v", body, err)
			}
		})
	}
}

func TestPublishFileKeepsExistingStrm(t *testing.T) {
	f := newPublishFixture(t)
	dest := f.dest()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	strm := filepath.Join(filepath.Dir(dest), "Show S01E01.strm")
	strmBody := []byte("http://nas:7570/hls?tmdb=7&type=tv&season=1&ep=1\n")
	if err := os.WriteFile(strm, strmBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, preparedFor(f.source, dest)); err != nil {
		t.Fatalf("PublishFile beside strm: %v", err)
	}
	if body, err := os.ReadFile(strm); err != nil || string(body) != string(strmBody) {
		t.Fatalf("existing strm changed: %q / %v", body, err)
	}
	if body, err := os.ReadFile(dest); err != nil || string(body) != string(f.content) {
		t.Fatalf("MKV content = %q / %v", body, err)
	}
}

func TestPublishFileExistingRegularFileWins(t *testing.T) {
	f := newPublishFixture(t)
	dest := f.dest()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	userBytes := []byte("operator's own file")
	if err := os.WriteFile(dest, userBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, preparedFor(f.source, dest))
	if !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("PublishFile = %v, want ErrDestinationExists", err)
	}
	var conflict *PublishConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("error %T is not *PublishConflict", err)
	}
	if conflict.Path != dest || conflict.Reason == "" {
		t.Fatalf("conflict = %+v", conflict)
	}
	if body, err := os.ReadFile(dest); err != nil || string(body) != string(userBytes) {
		t.Fatalf("existing file changed: %q / %v", body, err)
	}
	if body, err := os.ReadFile(f.source); err != nil || string(body) != string(f.content) {
		t.Fatalf("source changed: %q / %v", body, err)
	}
	assertNoPublishTemp(t, f.root)
}

func TestPublishFileWhitespaceDestinationConflictDoesNotCreateTrimmedSibling(t *testing.T) {
	for _, suffix := range []string{" ", "\t"} {
		t.Run(fmt.Sprintf("%q", suffix), func(t *testing.T) {
			f := newPublishFixture(t)
			requested := f.dest() + suffix
			if err := os.MkdirAll(filepath.Dir(requested), 0o755); err != nil {
				t.Fatal(err)
			}
			operatorBody := []byte("operator exact destination")
			if err := os.WriteFile(requested, operatorBody, 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, requested, preparedFor(f.source, requested))
			if !errors.Is(err, ErrDestinationExists) {
				t.Fatalf("occupied exact destination %q = %v, want ErrDestinationExists", requested, err)
			}
			var conflict *PublishConflict
			if !errors.As(err, &conflict) || conflict.Path != requested {
				t.Fatalf("conflict = %+v, want exact path %q", conflict, requested)
			}
			if conflict.Existing.Kind != KindForeign {
				t.Fatalf("occupied destination classified as %s, want foreign", conflict.Existing.Kind)
			}
			if body, err := os.ReadFile(requested); err != nil || string(body) != string(operatorBody) {
				t.Fatalf("exact destination changed: %q / %v", body, err)
			}
			if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
				t.Fatalf("trimmed sibling destination was created: %v", err)
			}
		})
	}
}

func TestPublishFileRejectsDirectorySymlinkAndDanglingLink(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *publishFixture, dest string)
		check func(t *testing.T, f *publishFixture, dest string)
	}{
		{
			name: "directory",
			setup: func(t *testing.T, f *publishFixture, dest string) {
				if err := os.MkdirAll(dest, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, f *publishFixture, dest string) {
				if info, err := os.Lstat(dest); err != nil || !info.IsDir() {
					t.Fatalf("directory changed: %v / %v", info, err)
				}
			},
		},
		{
			name: "symlink",
			setup: func(t *testing.T, f *publishFixture, dest string) {
				if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(f.base, "user-file.mkv")
				if err := os.WriteFile(target, []byte("user target"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, dest); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
			},
			check: func(t *testing.T, f *publishFixture, dest string) {
				if target, err := os.Readlink(dest); err != nil || !strings.HasSuffix(target, "user-file.mkv") {
					t.Fatalf("symlink changed: %q / %v", target, err)
				}
				if body, err := os.ReadFile(filepath.Join(f.base, "user-file.mkv")); err != nil || string(body) != "user target" {
					t.Fatalf("symlink target outside root changed: %q / %v", body, err)
				}
			},
		},
		{
			name: "dangling symlink",
			setup: func(t *testing.T, f *publishFixture, dest string) {
				if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(f.root, "does-not-exist"), dest); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
			},
			check: func(t *testing.T, f *publishFixture, dest string) {
				if target, err := os.Readlink(dest); err != nil || !strings.HasSuffix(target, "does-not-exist") {
					t.Fatalf("dangling link changed: %q / %v", target, err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublishFixture(t)
			dest := f.dest()
			tc.setup(t, f, dest)
			_, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, preparedFor(f.source, dest))
			if !errors.Is(err, ErrDestinationExists) {
				t.Fatalf("PublishFile = %v, want ErrDestinationExists", err)
			}
			tc.check(t, f, dest)
			if body, err := os.ReadFile(f.source); err != nil || string(body) != string(f.content) {
				t.Fatalf("source changed: %q / %v", body, err)
			}
		})
	}
}

func TestPublishFileAdoptsOnlyExactPreparedEvidence(t *testing.T) {
	f := newPublishFixture(t)
	dest := f.dest()
	first, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, preparedFor(f.source, dest))
	if err != nil {
		t.Fatalf("first PublishFile: %v", err)
	}
	// Crash recovery: the staged source may already be gone; the destination
	// and the persisted evidence are enough to adopt.
	if err := os.Remove(f.source); err != nil {
		t.Fatal(err)
	}
	prepared := first.PreparedFile
	adopted, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, prepared)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if !adopted.Adopted || adopted.Ino != first.Ino || adopted.SHA256 != first.SHA256 {
		t.Fatalf("adopted evidence = %+v, first = %+v", adopted, first)
	}

	wrongInode := prepared
	wrongInode.Ino++
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, wrongInode); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("wrong inode = %v, want conflict", err)
	}
	wrongDevice := prepared
	wrongDevice.Dev++
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, wrongDevice); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("wrong device = %v, want conflict", err)
	}
	wrongSize := prepared
	wrongSize.Size++
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, wrongSize); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("wrong size = %v, want conflict", err)
	}
	wrongHash := prepared
	wrongHash.SHA256 = strings.Repeat("0", 64)
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, wrongHash); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("wrong hash = %v, want conflict", err)
	}
	wrongPath := prepared
	wrongPath.Path = filepath.Join(f.root, "tv", "other.mkv")
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, dest, wrongPath); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("wrong path = %v, want conflict", err)
	}
	// No prepared evidence is never an adoption, even when source and
	// destination happen to be the same inode.
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, dest, dest, PreparedFile{}); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("unknown existing file = %v, want conflict", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("destination missing after rejected adoptions: %v", err)
	}
	if dev, ino, ok := fileIdentity(dest); !ok || ino != first.Ino || dev != first.Dev {
		t.Fatalf("destination changed during rejected adoptions: dev=%d ino=%d ok=%v", dev, ino, ok)
	}
}

func TestPublishFileWhitespaceAdoptionPreservesEvidencePath(t *testing.T) {
	for _, suffix := range []string{" ", "\t"} {
		t.Run(fmt.Sprintf("%q", suffix), func(t *testing.T) {
			f := newPublishFixture(t)
			requested := f.dest() + suffix
			first, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, requested, preparedFor(f.source, requested))
			if err != nil {
				t.Fatalf("first PublishFile: %v", err)
			}
			prepared := first.PreparedFile
			if first.Path != requested || prepared.Path != requested {
				t.Fatalf("evidence path = %q, prepared path = %q, want %q", first.Path, prepared.Path, requested)
			}
			adopted, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, requested, prepared)
			if err != nil {
				t.Fatalf("adopt exact whitespace path: %v", err)
			}
			if !adopted.Adopted || adopted.Path != requested || adopted.Ino != first.Ino {
				t.Fatalf("adopted = %+v, first = %+v", adopted, first)
			}
			wrongPath := prepared
			wrongPath.Path = f.dest()
			if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, requested, wrongPath); !errors.Is(err, ErrDestinationExists) {
				t.Fatalf("trimmed prepared path = %v, want ErrDestinationExists", err)
			}
		})
	}
}

// fileIdentity is DirectoryIdentity for a regular file: the same platform
// device/inode pair the publisher reports.
func fileIdentity(path string) (device, inode uint64, ok bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0, 0, false
	}
	return rootDeviceInode(info)
}

func TestPublishCopyIdempotentFresh(t *testing.T) {
	f := newPublishFixture(t)
	dest := f.dest()
	evidence, err := PublishCopyIdempotent(context.Background(), f.guard, f.source, dest, false)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Adopted {
		t.Fatalf("copy evidence = %+v", evidence)
	}
	if evidence.SHA256 != sha256Hex(f.content) || evidence.Size != int64(len(f.content)) {
		t.Fatalf("copy evidence size/hash = %d/%s", evidence.Size, evidence.SHA256)
	}
	sourceInfo, err := os.Stat(f.source)
	if err != nil {
		t.Fatal(err)
	}
	destInfo, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(sourceInfo, destInfo) {
		t.Fatal("copy published a hard link to the source")
	}
	if body, err := os.ReadFile(dest); err != nil || string(body) != string(f.content) {
		t.Fatalf("copied content = %q / %v", body, err)
	}
	assertNoPublishTemp(t, f.root)

}

func TestPublishFileActualCrossDeviceCopy(t *testing.T) {
	f := newPublishFixture(t)
	root, err := os.MkdirTemp("/dev/shm", "rk-publish-")
	if err != nil {
		t.Skipf("/dev/shm unavailable: %v", err)
	}
	defer os.RemoveAll(root)
	sourceInfo, err := os.Stat(f.source)
	if err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	sourceDev, _, sourceOK := rootDeviceInode(sourceInfo)
	rootDev, _, rootOK := rootDeviceInode(rootInfo)
	if !sourceOK || !rootOK || sourceDev == rootDev {
		t.Skip("source and destination are not on different devices")
	}
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	dest := filepath.Join(root, "tv", "Show (2024)", "Show S01E01.4K.mkv")
	if _, err := PublishHardlinkOnly(context.Background(), guard, f.source, dest, preparedFor(f.source, dest)); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("hardlink = %v", err)
	}
	evidence, err := PublishCopyIdempotent(context.Background(), guard, f.source, dest, false)
	if err != nil {
		t.Fatalf("actual EXDEV PublishFile: %v", err)
	}
	if evidence.Adopted {
		t.Fatalf("actual cross-device evidence = %+v", evidence)
	}
	if body, err := os.ReadFile(dest); err != nil || string(body) != string(f.content) {
		t.Fatalf("cross-device content = %q / %v", body, err)
	}
	destInfo, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(sourceInfo, destInfo) {
		t.Fatal("cross-device destination shares source inode")
	}
	assertNoPublishTemp(t, root)
}

func TestPublishFileFsyncFailureCleansUp(t *testing.T) {
	originalFile, originalDir := publishSyncFile, publishSyncDir
	defer func() { publishSyncFile, publishSyncDir = originalFile, originalDir }()

	t.Run("file fsync", func(t *testing.T) {
		f := newPublishFixture(t)
		publishSyncFile = func(*os.File) error { return errors.New("injected file fsync failure") }
		if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); err == nil {
			t.Fatal("PublishFile succeeded after a file fsync failure")
		}
		if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
			t.Fatalf("destination survived a failed fsync: %v", err)
		}
		assertNoPublishTemp(t, f.root)
	})

	t.Run("directory fsync", func(t *testing.T) {
		f := newPublishFixture(t)
		publishSyncFile = originalFile
		publishSyncDir = func(string) error { return errors.New("injected directory fsync failure") }
		if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); err == nil {
			t.Fatal("PublishFile succeeded after a directory fsync failure")
		}
		if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
			t.Fatalf("destination survived a failed directory fsync: %v", err)
		}
		assertNoPublishTemp(t, f.root)
	})

	t.Run("copy file fsync", func(t *testing.T) {
		f := newPublishFixture(t)
		publishSyncFile = func(*os.File) error { return errors.New("injected copy file fsync failure") }
		publishSyncDir = originalDir
		if _, err := PublishCopyIdempotent(context.Background(), f.guard, f.source, f.dest(), false); err == nil {
			t.Fatal("cross-device PublishFile succeeded after a temp file fsync failure")
		}
		if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
			t.Fatalf("destination survived a failed copy file fsync: %v", err)
		}
		assertNoPublishTemp(t, f.root)
	})

	t.Run("copy directory fsync", func(t *testing.T) {
		f := newPublishFixture(t)
		publishSyncFile = originalFile
		publishSyncFile = originalFile
		publishSyncDir = func(string) error { return errors.New("injected directory fsync failure") }
		if _, err := PublishCopyIdempotent(context.Background(), f.guard, f.source, f.dest(), false); err == nil {
			t.Fatal("cross-device PublishFile succeeded after a directory fsync failure")
		}
		if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
			t.Fatalf("destination survived a failed copy directory fsync: %v", err)
		}
		assertNoPublishTemp(t, f.root)
	})

	t.Run("adoption file fsync keeps existing file", func(t *testing.T) {
		f := newPublishFixture(t)
		publishSyncFile = originalFile
		publishSyncDir = originalDir
		first, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest()))
		if err != nil {
			t.Fatalf("first PublishFile: %v", err)
		}
		publishSyncFile = func(*os.File) error { return errors.New("injected adoption file fsync failure") }
		prepared := first.PreparedFile
		if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), prepared); err == nil {
			t.Fatal("adoption succeeded after a file fsync failure")
		}
		dev, ino, ok := fileIdentity(f.dest())
		if !ok || dev != first.Dev || ino != first.Ino {
			t.Fatalf("adoption failure removed or replaced the existing file: dev=%d ino=%d ok=%v", dev, ino, ok)
		}
	})

	t.Run("adoption directory fsync keeps existing file", func(t *testing.T) {
		f := newPublishFixture(t)
		publishSyncFile = originalFile
		publishSyncDir = originalDir
		first, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest()))
		if err != nil {
			t.Fatalf("first PublishFile: %v", err)
		}
		publishSyncFile = originalFile
		publishSyncDir = func(string) error { return errors.New("injected adoption directory fsync failure") }
		prepared := first.PreparedFile
		if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), prepared); err == nil {
			t.Fatal("adoption succeeded after a directory fsync failure")
		}
		dev, ino, ok := fileIdentity(f.dest())
		if !ok || dev != first.Dev || ino != first.Ino {
			t.Fatalf("adoption failure removed or replaced the existing file: dev=%d ino=%d ok=%v", dev, ino, ok)
		}
	})
}

func TestPublishFileSupportsSymlinkedMediaRoot(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-media")
	linkRoot := filepath.Join(base, "media")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	f := newPublishFixture(t)
	if err := os.RemoveAll(f.root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, f.root); err != nil {
		t.Fatal(err)
	}
	guard, err := NewRootGuard(f.root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	evidence, err := PublishHardlinkOnly(context.Background(), guard, f.source, f.dest(), preparedFor(f.source, f.dest()))
	if err != nil {
		t.Fatalf("PublishFile through symlinked root: %v", err)
	}
	if evidence.Path != f.dest() {
		t.Fatalf("evidence path = %q, want %q", evidence.Path, f.dest())
	}
	if _, err := os.Lstat(filepath.Join(realRoot, "tv", "Show (2024)", "Show S01E01.4K.mkv")); err != nil {
		t.Fatalf("file missing under resolved media root: %v", err)
	}
}

func TestPublishFileRejectsRootReplacement(t *testing.T) {
	f := newPublishFixture(t)
	moved := f.root + ".old"
	if err := os.Rename(f.root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); !errors.Is(err, ErrRootChanged) {
		t.Fatalf("PublishFile = %v, want ErrRootChanged", err)
	}
	if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
		t.Fatalf("replacement root received a file: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(moved, "tv", "Show (2024)", "Show S01E01.4K.mkv")); !os.IsNotExist(err) {
		t.Fatalf("original root received a file: %v", err)
	}
}

func TestPublishFileRejectsRootReplacedDuringLink(t *testing.T) {
	f := newPublishFixture(t)
	moved := f.root + ".old"
	originalLink := linkFile
	defer func() { linkFile = originalLink }()
	linkFile = func(oldname, newname string) error {
		if err := os.Rename(f.root, moved); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(newname), 0o755); err != nil {
			return err
		}
		return os.Link(oldname, newname)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); !errors.Is(err, ErrRootChanged) {
		t.Fatalf("PublishFile after root swap = %v, want ErrRootChanged", err)
	}
	if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
		t.Fatalf("replacement root received a file: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(moved, "tv", "Show (2024)", "Show S01E01.4K.mkv")); !os.IsNotExist(err) {
		t.Fatalf("original root received a file: %v", err)
	}
}

func TestPublishFileRefusesParentSymlinkEscape(t *testing.T) {
	f := newPublishFixture(t)
	outside := filepath.Join(f.base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(f.root, "tv")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); err == nil {
		t.Fatal("PublishFile followed a parent symlink outside the media root")
	}
	if _, err := os.Lstat(filepath.Join(outside, "Show (2024)", "Show S01E01.4K.mkv")); !os.IsNotExist(err) {
		t.Fatalf("PublishFile wrote outside the media root: %v", err)
	}
}

func TestPublishFileRejectsUnverifiedSource(t *testing.T) {
	f := newPublishFixture(t)
	dest := f.dest()

	if _, err := PublishHardlinkOnly(context.Background(), f.guard, "", dest, preparedFor("", dest)); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("empty source = %v", err)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, "relative.mkv", dest, preparedFor("relative.mkv", dest)); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("relative source = %v", err)
	}
	link := filepath.Join(f.staging, "source-link.mkv")
	if err := os.Symlink(f.source, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, link, dest, preparedFor(link, dest)); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("symlink source = %v", err)
	}
	empty := filepath.Join(f.staging, "empty.mkv")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, empty, dest, preparedFor(empty, dest)); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("empty source = %v", err)
	}
	dirSource := filepath.Join(f.staging, "directory.mkv")
	if err := os.Mkdir(dirSource, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, dirSource, dest, preparedFor(dirSource, dest)); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("directory source = %v", err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("destination was created by a rejected source: %v", err)
	}
}

func TestPublishFileRejectsSourceReplacedBeforeLink(t *testing.T) {
	f := newPublishFixture(t)
	original := f.source + ".original"
	replacement := filepath.Join(f.staging, "replacement.mkv")
	if err := os.WriteFile(replacement, []byte("different inode"), 0o644); err != nil {
		t.Fatal(err)
	}
	originalSync := publishSyncFile
	defer func() { publishSyncFile = originalSync }()
	publishSyncFile = func(file *os.File) error {
		if err := os.Rename(file.Name(), original); err != nil {
			return err
		}
		return os.Rename(replacement, file.Name())
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("PublishFile with replaced source = %v, want ErrSourceInvalid", err)
	}
	if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
		t.Fatalf("wrong source inode was published: %v", err)
	}
	if body, err := os.ReadFile(original); err != nil || string(body) != string(f.content) {
		t.Fatalf("original source changed: %q / %v", body, err)
	}
}

func TestPublishFileRejectsSourceMutatedDuringLink(t *testing.T) {
	f := newPublishFixture(t)
	originalLink := linkFile
	defer func() { linkFile = originalLink }()
	linkFile = func(oldname, newname string) error {
		file, err := os.OpenFile(oldname, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return err
		}
		if _, err := file.WriteString("changed"); err != nil {
			_ = file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		return os.Link(oldname, newname)
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("PublishFile with mutated source = %v, want ErrSourceInvalid", err)
	}
	if _, err := os.Lstat(f.dest()); !os.IsNotExist(err) {
		t.Fatalf("mutated source was published: %v", err)
	}
}

func TestPublishFileCopyConflictLeavesBothFiles(t *testing.T) {
	f := newPublishFixture(t)
	dest := f.dest()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	userBytes := []byte("created during copy")
	original := linkFile
	defer func() { linkFile = original }()
	linkFile = func(src, dst string) error {
		if err := os.WriteFile(dest, userBytes, 0644); err != nil {
			return err
		}
		return os.Link(src, dst)
	}
	if _, err := PublishCopyIdempotent(context.Background(), f.guard, f.source, dest, false); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("PublishFile copy conflict = %v, want ErrDestinationExists", err)
	}
	if body, err := os.ReadFile(dest); err != nil || string(body) != string(userBytes) {
		t.Fatalf("concurrent destination changed: %q / %v", body, err)
	}
	if body, err := os.ReadFile(f.source); err != nil || string(body) != string(f.content) {
		t.Fatalf("source changed: %q / %v", body, err)
	}
	assertNoPublishTemp(t, f.root)
}

func TestPublishFileRejectsDestinationOutsideRoot(t *testing.T) {
	f := newPublishFixture(t)
	outside := filepath.Join(f.base, "outside.mkv")
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, "", preparedFor(f.source, "")); err == nil {
		t.Fatal("PublishFile accepted an empty destination")
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, outside, preparedFor(f.source, outside)); err == nil {
		t.Fatal("PublishFile accepted a destination outside the media root")
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, "relative.mkv", preparedFor(f.source, "relative.mkv")); err == nil {
		t.Fatal("PublishFile accepted a relative destination")
	}
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.root, preparedFor(f.source, f.root)); err == nil {
		t.Fatal("PublishFile accepted the media root as a destination")
	}
}

func preparedFor(src, dst string) PreparedFile {
	dev, ino, _ := fileIdentity(src)
	body, _ := os.ReadFile(src)
	return PreparedFile{Path: dst, Dev: dev, Ino: ino, Size: int64(len(body)), SHA256: sha256Hex(body)}
}

func TestCopyRechecksBothPathsBeforeSuccess(t *testing.T) {
	for _, which := range []string{"source", "destination"} {
		t.Run(which, func(t *testing.T) {
			f := newPublishFixture(t)
			ctx := context.Background()
			if _, err := PublishCopyIdempotent(ctx, f.guard, f.source, f.dest(), false); err != nil {
				t.Fatal(err)
			}
			path := f.source
			if which == "destination" {
				path = f.dest()
			}
			old := publishSyncDir
			defer func() { publishSyncDir = old }()
			publishSyncDir = func(string) error {
				if err := os.Rename(path, path+".saved"); err != nil {
					return err
				}
				return os.WriteFile(path, f.content, 0644)
			}
			if _, err := PublishCopyIdempotent(ctx, f.guard, f.source, f.dest(), false); err == nil {
				t.Fatal("adopted after path replacement")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			assertNoPublishTemp(t, f.root)
		})
	}
}

func TestCopyCancellationAndWriteFailureCleanUp(t *testing.T) {
	for _, cancelCopy := range []bool{true, false} {
		t.Run(fmt.Sprint(cancelCopy), func(t *testing.T) {
			f := newPublishFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			old := publishSyncFile
			defer func() { publishSyncFile = old }()
			publishSyncFile = func(tmp *os.File) error {
				if _, err := os.Stat(f.dest()); !os.IsNotExist(err) {
					t.Fatalf("partial file visible: %v", err)
				}
				if cancelCopy {
					cancel()
					return nil
				}
				return syscall.ENOSPC
			}
			_, err := PublishCopyIdempotent(ctx, f.guard, f.source, f.dest(), false)
			if (cancelCopy && !errors.Is(err, context.Canceled)) || (!cancelCopy && !errors.Is(err, syscall.ENOSPC)) {
				t.Fatalf("publish = %v", err)
			}
			if _, err := os.Stat(f.dest()); !os.IsNotExist(err) {
				t.Fatalf("destination survived: %v", err)
			}
			if _, err := os.Stat(f.source); err != nil {
				t.Fatal(err)
			}
			assertNoPublishTemp(t, f.root)
		})
	}
}

func TestHardlinkOnlyRejectsEXDEV(t *testing.T) {
	f := newPublishFixture(t)
	original := linkFile
	defer func() { linkFile = original }()
	linkFile = func(string, string) error { return syscall.EXDEV }
	if _, err := PublishHardlinkOnly(context.Background(), f.guard, f.source, f.dest(), preparedFor(f.source, f.dest())); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("hardlink = %v", err)
	}
	if _, err := os.Stat(f.dest()); !os.IsNotExist(err) {
		t.Fatalf("unexpected copy: %v", err)
	}
}

func TestConcurrentIdenticalCopyKeepsWinner(t *testing.T) {
	f := newPublishFixture(t)
	original := linkFile
	defer func() { linkFile = original }()
	var winner os.FileInfo
	linkFile = func(src, dst string) error {
		if err := os.WriteFile(dst, f.content, 0600); err != nil {
			return err
		}
		var err error
		winner, err = os.Stat(dst)
		if err != nil {
			return err
		}
		return os.Link(src, dst)
	}
	got, err := PublishCopyIdempotent(context.Background(), f.guard, f.source, f.dest(), false)
	if err != nil || !got.Adopted {
		t.Fatalf("copy = %+v, %v", got, err)
	}
	current, err := os.Stat(f.dest())
	if err != nil || !os.SameFile(winner, current) || current.Mode().Perm() != 0600 {
		t.Fatalf("winner replaced: %v", err)
	}
	assertNoPublishTemp(t, f.root)
}

func TestCancelDuringContentCheckKeepsExistingFile(t *testing.T) {
	f := newPublishFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, err := PublishCopyIdempotent(ctx, f.guard, f.source, f.dest(), false)
	if err != nil {
		t.Fatal(err)
	}
	original := publishSyncFile
	defer func() { publishSyncFile = original }()
	publishSyncFile = func(*os.File) error { cancel(); return nil }
	if _, err := PublishCopyIdempotent(ctx, f.guard, f.source, f.dest(), false); !errors.Is(err, context.Canceled) {
		t.Fatalf("retry = %v", err)
	}
	if got := preparedFor(f.dest(), f.dest()); got != first.PreparedFile {
		t.Fatalf("existing file changed: %+v", got)
	}
	assertNoPublishTemp(t, f.root)
}
