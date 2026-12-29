package libraryfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestStageDownloadLinkFailure(t *testing.T) {
	for _, tc := range []struct {
		err  syscall.Errno
		copy bool
	}{
		{syscall.EXDEV, true}, {syscall.EROFS, true}, {syscall.EPERM, true},
		{syscall.EACCES, true}, {syscall.ENOTSUP, true}, {syscall.EMLINK, true},
		{syscall.ENOSPC, false}, {syscall.EIO, false},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			f := newPublishFixture(t)
			if err := os.Chmod(f.source, 0644); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "stage.mkv")
			originalLink := linkFile
			defer func() { linkFile = originalLink }()
			calls := 0
			linkFile = func(from, to string) error {
				calls++
				return &os.LinkError{Op: "link", Old: from, New: to, Err: tc.err}
			}
			stage := func() (PreparedFile, error) {
				return StageDownload(context.Background(), f.staging, f.source, dest, int64(len(f.content)))
			}
			got, err := stage()
			if calls != 1 {
				t.Fatalf("link attempts = %d", calls)
			}
			if !tc.copy {
				if _, statErr := os.Stat(dest); !errors.Is(err, tc.err) || !os.IsNotExist(statErr) {
					t.Fatalf("link error=%v, destination=%v", err, statErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			linkFile = originalLink
			again, err := stage()
			if err != nil || again != got {
				t.Fatalf("restart failed to keep verified copy: %v", err)
			}
			if err := os.Remove(f.source); err != nil {
				t.Fatal(err)
			}
			got.Path = f.dest()
			if _, err := PublishHardlinkOnly(context.Background(), f.guard, dest, f.dest(), got); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStageDownloadRejectsChangedSource(t *testing.T) {
	f := newPublishFixture(t)
	dest := filepath.Join(t.TempDir(), "stage.mkv")
	if err := os.Chmod(f.source, 0644); err != nil {
		t.Fatal(err)
	}
	original := linkFile
	defer func() { linkFile = original }()
	linkFile = func(from, to string) error {
		if err := os.Rename(from, from+".old"); err != nil {
			return err
		}
		if err := os.WriteFile(from, f.content, 0644); err != nil {
			return err
		}
		return original(from, to)
	}
	if _, err := StageDownload(context.Background(), f.staging, f.source, dest, int64(len(f.content))); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("replacement must not be published: %v", err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatal("left a link to the replaced source")
	}
}

func TestStageDownloadCleansOnlyItsOwnNewLink(t *testing.T) {
	for _, mode := range []string{"new", "retained", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			f := newPublishFixture(t)
			if err := os.Chmod(f.source, 0644); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "staged.mkv")
			if mode == "retained" {
				if err := os.Link(f.source, dest); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			original := linkFile
			defer func() { linkFile = original }()
			linkFile = func(from, to string) error {
				err := original(from, to)
				if mode == "replaced" {
					if err := os.Remove(to); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(to, []byte("other"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				cancel()
				return err
			}
			if _, err := StageDownload(ctx, f.staging, f.source, dest, int64(len(f.content))); err == nil {
				t.Fatal("staging completed after cancellation")
			}
			data, err := os.ReadFile(dest)
			if mode == "new" && !os.IsNotExist(err) || mode == "retained" && string(data) != string(f.content) || mode == "replaced" && string(data) != "other" {
				t.Fatal("incorrect cleanup of staged file", err)
			}
			if data, err = os.ReadFile(f.source); err != nil || string(data) != string(f.content) {
				t.Fatal("original download changed", err)
			}
		})
	}
}
