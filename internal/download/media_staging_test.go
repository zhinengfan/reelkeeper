package download

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestBTMediaStaging(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		link bool
	}{
		{"shared", 0644, true},
		{"private", 0600, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if err := os.Chmod(f.sourcePath, tc.mode); err != nil {
				t.Fatal(err)
			}
			original, err := os.Stat(f.sourcePath)
			if err != nil {
				t.Fatal(err)
			}
			f.plan(t)
			f.runUntil(t, f.runner(t), registry.JobIngesting, 10)
			f.runUntil(t, f.reopen(t), registry.JobCompleted, 10)
			final, err := os.Stat(f.finalPath)
			if err != nil || os.SameFile(original, final) != tc.link || final.Mode().Perm() != 0644 {
				t.Fatalf("published with wrong identity or mode, want shared=%t err=%v", tc.link, err)
			}
			source, err := os.Stat(f.sourcePath)
			if err != nil || !os.SameFile(original, source) || source.Mode() != original.Mode() {
				t.Fatal("download changed during publication")
			}
			if err := os.Remove(f.sourcePath); err != nil {
				t.Fatal(err)
			}
			if hash, _, err := libraryfile.HashLocalFile(f.ctx, f.finalPath); err != nil || hash != f.hash {
				t.Fatal("removing a download damaged the library copy", err)
			}
			if _, adds, _, _, _, _, _ := f.adapter.counts(); adds != 1 {
				t.Fatalf("adds=%d", adds)
			}
		})
	}
}

func TestStagingCannotOverlapDownload(t *testing.T) {
	f := newFixture(t)
	for _, incoming := range []string{f.stagingDir, filepath.Join(f.stagingDir, "incoming"), f.root} {
		f.cfg.SavePath = incoming
		if _, err := New(f.cfg); err == nil {
			t.Fatal("accepted overlapping staging and download directories")
		}
	}
}

func TestBTStagingRejectsRedirectBeforeSubmit(t *testing.T) {
	f := newFixture(t)
	target := t.TempDir()
	if err := os.Remove(f.stagingDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.stagingDir); err != nil {
		t.Fatal(err)
	}
	f.plan(t)
	r := f.runner(t)
	for range 4 {
		if _, err := r.RunDue(f.ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	j := f.jobs(t)[0]
	if _, adds, _, _, _, _, _ := f.adapter.counts(); adds != 0 || j.WaitReason == nil || *j.WaitReason != "staging_filesystem" {
		t.Fatalf("adds=%d state=%s reason=%v", adds, j.State, j.WaitReason)
	}
	if files, err := os.ReadDir(target); err != nil || len(files) != 0 {
		t.Fatal("wrote to redirected directory")
	}
	if err := os.Remove(f.stagingDir); err != nil {
		t.Fatal(err)
	}
	f.cfg.Now = func() time.Time { return f.now.Add(time.Hour) }
	f.runUntil(t, f.reopen(t), registry.JobCompleted, 12)
	if _, adds, _, _, _, _, _ := f.adapter.counts(); adds != 1 {
		t.Fatalf("adds after restoring staging=%d", adds)
	}
}

func TestBTStagingRejectsReplacedJobDirectory(t *testing.T) {
	f := newFixture(t)
	f.plan(t)
	r := f.runner(t)
	job := f.runUntil(t, r, registry.JobVerifying, 8)
	redirect := t.TempDir()
	if err := os.Symlink(redirect, filepath.Join(f.stagingDir, "job-1-attempt-1")); err != nil {
		t.Fatal(err)
	}
	got, step, err := r.AdvanceJob(f.ctx, job.ID)
	if err != nil || got.State != registry.JobFailed || step.Reason != "staging" {
		t.Fatalf("state=%s step=%s err=%v", got.State, step.Reason, err)
	}
	if files, err := os.ReadDir(redirect); err != nil || len(files) != 0 {
		t.Fatal("wrote to redirected job directory")
	}
}

func TestBTStagingRejectsUnrelatedBytes(t *testing.T) {
	f := newFixture(t)
	f.plan(t)
	r := f.runner(t)
	f.runUntil(t, r, registry.JobVerifying, 8)
	path := filepath.Join(f.stagingDir, "job-1-attempt-1", filepath.Base(f.sourcePath))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(f.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, info.Size()), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	}
	if job := f.jobs(t)[0]; job.State != registry.JobFailed || job.ErrorClass == nil || *job.ErrorClass != "staging" {
		t.Fatalf("unowned file accepted, state=%s", job.State)
	}
	if bytes, err := os.ReadFile(path); err != nil || len(bytes) == 0 || bytes[0] != 0 {
		t.Fatal("occupied staging file replaced or removed")
	}
}

type changedMount struct {
	Library
	calls int
}

func (l *changedMount) Publish(context.Context, string, string, PreparedFile) (PublishedFile, error) {
	l.calls++
	return PublishedFile{}, &os.LinkError{Op: "link", Err: syscall.EXDEV}
}

func TestPublicationMountChangeAfterPrepare(t *testing.T) {
	f := newFixture(t)
	f.plan(t)
	runUpgradeTo(t, f, "prepared")
	r := f.runner(t)
	mount := &changedMount{Library: r.cfg.Library}
	r.cfg.Library = mount
	for range 3 {
		if report, err := r.Recover(f.ctx); err != nil || len(report.Errors) != 0 {
			t.Fatal(report.Errors, err)
		}
	}
	j := f.jobs(t)[0]
	if mount.calls != 1 || j.State != registry.JobWaiting || strValue(j.WaitReason) != "staging_filesystem" || strValue(j.ResumeState) != "ingesting" {
		t.Fatalf("publish calls=%d state=%s reason=%s", mount.calls, j.State, strValue(j.WaitReason))
	}
	if _, err := os.Lstat(f.finalPath); !os.IsNotExist(err) {
		t.Fatal("publication left a visible destination")
	}
	f.cfg.Now = func() time.Time { return f.now.Add(time.Hour) }
	f.runUntil(t, f.reopen(t), registry.JobCompleted, 6)
	if _, adds, _, _, _, _, _ := f.adapter.counts(); adds != 1 || f.scan.count() != 1 {
		t.Fatalf("adds=%d, scans=%d", adds, f.scan.count())
	}
}
