package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type commitUnknownStore struct {
	Store
	mu    sync.Mutex
	fired bool
}

func (s *commitUnknownStore) CommitDownloadIngest(ctx context.Context, id, version int64) (registry.LibraryIngest, error) {
	out, err := s.Store.CommitDownloadIngest(ctx, id, version)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && !s.fired {
		s.fired = true
		return out, errors.New("connection lost after commit")
	}
	return out, err
}

type casConflictStore struct {
	Store
	jobID int64
	mu    sync.Mutex
	fired bool
}

func (s *casConflictStore) TransitionJob(ctx context.Context, id, version int64, next registry.JobState, opts registry.JobTransition) (registry.DownloadJob, error) {
	s.mu.Lock()
	fire := !s.fired && next == registry.JobDownloading && (s.jobID == 0 || s.jobID == id)
	if fire {
		s.fired = true
	}
	s.mu.Unlock()
	if fire {
		return registry.DownloadJob{}, store.ErrVersionConflict
	}
	return s.Store.TransitionJob(ctx, id, version, next, opts)
}

func TestCommitResultUnknownReReadsSQLite(t *testing.T) {
	f := newFixture(t)
	wrapped := &commitUnknownStore{Store: f.st}
	f.cfg.Store = wrapped
	f.plan(t)
	runner := f.runner(t)
	f.runUntil(t, runner, registry.JobIngesting, 5)
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	} // prepared
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	} // published
	report, err := runner.RunDue(f.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("report=%+v", report)
	}
	job, _ := f.st.GetJob(f.ctx, 1)
	if job.State != registry.JobCompleted {
		t.Fatalf("job=%+v", job)
	}
	artifacts, _ := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
	if len(artifacts) != 1 {
		t.Fatalf("artifacts=%+v", artifacts)
	}
	events, _ := f.st.EventsSince(f.ctx, 0, 0)
	commits := 0
	for _, event := range events {
		if event.Topic != nil && *event.Topic == "download.ingest.committed" {
			commits++
		}
	}
	if commits != 1 {
		t.Fatalf("commit events=%d", commits)
	}
}

func TestCASConflictDoesNotDuplicateAdd(t *testing.T) {
	f := newFixture(t)
	wrapped := &casConflictStore{Store: f.st}
	f.cfg.Store = wrapped
	f.plan(t)
	runner := f.runner(t)
	f.runUntil(t, runner, registry.JobSearching, 2)
	report, err := runner.RunDue(f.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Errors) == 0 {
		t.Fatal("expected CAS conflict")
	}
	job, _ := f.st.GetJob(f.ctx, 1)
	if job.State != registry.JobQueued {
		t.Fatalf("job=%+v", job)
	}
	f.runUntil(t, runner, registry.JobDownloading, 2)
	_, submit, _, _, _, _, deleteCount := f.adapter.counts()
	if submit != 1 || deleteCount != 0 {
		t.Fatalf("submit=%d delete=%d", submit, deleteCount)
	}
}

func TestPublishedAdoptionAndForeignDestination(t *testing.T) {
	t.Run("exact crash adoption", func(t *testing.T) {
		f := newFixture(t)
		f.plan(t)
		runner := f.runner(t)
		f.runUntil(t, runner, registry.JobIngesting, 5)
		if _, err := runner.RunDue(f.ctx, 1); err != nil {
			t.Fatal(err)
		} // prepared
		ingests, _ := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
		if len(ingests) != 1 {
			t.Fatalf("ingests=%+v", ingests)
		}
		if err := os.MkdirAll(filepath.Dir(f.finalPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(ingests[0].StagingPath, f.finalPath); err != nil {
			t.Fatal(err)
		}
		// Crash after the link but before ingest=published: recovery adopts only
		// the exact prepared inode/hash, then transaction B runs once.
		f.cfg.Hooks = noopHooks{}
		if _, err := runner.Recover(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.runUntil(t, runner, registry.JobCompleted, 4)
		artifacts, _ := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
		if len(artifacts) != 1 {
			t.Fatalf("artifacts=%+v", artifacts)
		}
	})
	for _, kind := range []string{"different content", "same bytes on a different inode"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.plan(t)
			runner := f.runner(t)
			f.runUntil(t, runner, registry.JobIngesting, 5)
			if _, err := runner.RunDue(f.ctx, 1); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(f.finalPath), 0o755); err != nil {
				t.Fatal(err)
			}
			foreign := []byte("owner-file")
			if kind == "same bytes on a different inode" {
				rows, err := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
				if err != nil || len(rows) != 1 {
					t.Fatalf("prepared = %+v, %v", rows, err)
				}
				foreign, err = os.ReadFile(rows[0].StagingPath)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(f.finalPath, foreign, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := runner.RunDue(f.ctx, 1); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(f.finalPath)
			if err != nil || string(got) != string(foreign) {
				t.Fatal("foreign destination changed")
			}
			artifacts, _ := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
			if len(artifacts) != 0 {
				t.Fatal("foreign destination was registered")
			}
			ingests, _ := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
			job := f.jobs(t)[0]
			if len(ingests) != 1 || ingests[0].State != registry.IngestPrepared || job.WaitReason == nil || *job.WaitReason != "registration_review" {
				t.Fatalf("ingests=%+v", ingests)
			}
		})
	}
}

func TestPackCandidateRejectedBeforeSubmit(t *testing.T) {
	f := newFixture(t)
	f.adapter.candidates[0].Title = "测试剧 S01E01-E02 1080p"
	f.plan(t)
	job := f.runUntil(t, f.runner(t), registry.JobWaiting, 3)
	if job.WaitReason == nil || *job.WaitReason != "no_candidate" {
		t.Fatalf("job=%+v", job)
	}
	_, submit, _, _, _, _, _ := f.adapter.counts()
	if submit != 0 {
		t.Fatal("pack submitted")
	}
}

type auditScan struct {
	t        *testing.T
	st       *store.Store
	ctx      context.Context
	wantPath string
	calls    int
}

func (s *auditScan) Notify(_ context.Context, path string) error {
	s.calls++
	if path != s.wantPath {
		s.t.Fatalf("scan path=%q want %q", path, s.wantPath)
	}
	artifacts, err := s.st.ListArtifactsByPath(s.ctx, path)
	if err != nil || len(artifacts) != 1 {
		s.t.Fatalf("scan observed uncommitted path: artifacts=%+v err=%v", artifacts, err)
	}
	return nil
}

func TestScanNotifierRunsOnlyAfterCommit(t *testing.T) {
	f := newFixture(t)
	scan := &auditScan{t: t, st: f.st, ctx: f.ctx, wantPath: f.finalPath}
	f.cfg.ScanNotifier = scan
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	if scan.calls != 1 {
		t.Fatalf("scan calls=%d", scan.calls)
	}
}

func TestEventArtifactLedgerExactlyOnce(t *testing.T) {
	f := newFixture(t)
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)
	artifacts, _ := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
	if len(artifacts) != 1 {
		t.Fatalf("artifacts=%+v", artifacts)
	}
	ledger, _ := f.st.ListAttemptEpisodes(f.ctx, 1)
	if len(ledger) != 1 || ledger[0].State != registry.AttemptEpisodeRegistered {
		t.Fatalf("ledger=%+v", ledger)
	}
	events, _ := f.st.EventsSince(f.ctx, 0, 0)
	commits, completed := 0, 0
	for _, event := range events {
		if event.Topic == nil {
			continue
		}
		switch *event.Topic {
		case "download.ingest.committed":
			commits++
		case "download.job.state":
			if event.Payload != nil && strings.Contains(*event.Payload, `"to":"completed"`) {
				completed++
			}
		}
	}
	if commits != 1 || completed != 1 {
		t.Fatalf("commit events=%d completed events=%d", commits, completed)
	}
}

func TestPrivateQBFileIsCopiedWithoutPermissionChanges(t *testing.T) {
	for _, where := range []string{"local", "/dev/shm"} {
		t.Run(where, func(t *testing.T) {
			dir := t.TempDir()
			if where != "local" {
				var err error
				dir, err = os.MkdirTemp(where, "rk-qb-*")
				if err != nil {
					t.Skip(err)
				}
				defer os.RemoveAll(dir)
			}
			src, dst := filepath.Join(dir, "video.mkv"), filepath.Join(t.TempDir(), "stage", "video.mkv")
			if err := os.WriteFile(src, []byte("video"), 0600); err != nil {
				t.Fatal(err)
			}
			original, srcDev, _, err := regularIdentity(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Dir(dst), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Dir(dst), 0777); err != nil {
				t.Fatal(err)
			}
			staged, err := libraryfile.StageDownload(context.Background(), dir, src, dst, 5)
			if err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(filepath.Dir(dst)); err != nil || info.Mode().Perm() != 0777 {
				t.Fatal("staging changed directory permissions")
			}
			if where != "local" && srcDev == staged.Dev {
				t.Skip("same filesystem")
			}
			if info, err := os.Stat(dst); err != nil || os.SameFile(original, info) {
				t.Fatal("qB file linked directly into staging")
			}
			if err := os.WriteFile(src, []byte("other"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := verifyFileEvidence(dst, staged.Dev, staged.Ino, 5, staged.SHA256); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type beforeRegistration struct {
	Store
	revoke func()
}

func (s beforeRegistration) CommitDownloadIngest(ctx context.Context, id, version int64) (registry.LibraryIngest, error) {
	s.revoke()
	return s.Store.CommitDownloadIngest(ctx, id, version)
}

func TestRegistrationChecksOriginalGrantInsideTransaction(t *testing.T) {
	f := newFixture(t)
	f.plan(t)
	runUpgradeTo(t, f, "published")
	job := f.jobs(t)[0]
	r := f.runner(t)
	calls := 0
	r.cfg.Store = beforeRegistration{Store: f.st, revoke: func() {
		calls++
		if _, err := f.st.PauseSaveIntent(f.ctx, *job.IntentID, *job.IntentRevision); err != nil {
			t.Fatal(err)
		}
	}}
	got, step, err := r.AdvanceJob(f.ctx, job.ID)
	if err != nil || calls != 1 || step.Reason != "registration_review" || got.State != registry.JobWaiting {
		t.Fatalf("registration after revocation: calls=%d step=%+v err=%v", calls, step, err)
	}
	for i := 0; i < 2; i++ {
		if _, err := f.runner(t).Recover(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
	if err != nil || len(rows) != 1 || rows[0].State != registry.IngestPublished || checkIngestBytes(f.finalPath, rows[0]) != nil {
		t.Fatal("publication or evidence lost", err)
	}
	files, err := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
	if err != nil || len(files) != 0 || f.adapter.submit != 1 || f.scan.count() != 0 {
		t.Fatalf("files=%d submits=%d scans=%d err=%v", len(files), f.adapter.submit, f.scan.count(), err)
	}
}
