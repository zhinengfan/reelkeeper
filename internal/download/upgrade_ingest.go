package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func (r *Runner) ingestFailure(ctx context.Context, job registry.DownloadJob, ingest registry.LibraryIngest, err error) (registry.DownloadJob, string, error) {
	if errors.Is(err, errQualityChanged) || errors.Is(err, errQualityUnknown) {
		if ingest.State == registry.IngestPrepared {
			return r.holdQuality(ctx, job, err)
		}
		return r.rollbackIngest(ctx, job, ingest)
	}
	if deniedGrant(err) || errors.Is(err, errUpgradeChanged) {
		return r.rollbackIngest(ctx, job, ingest)
	}
	return job, "ingest_check", err
}

func checkIngestBytes(path string, row registry.LibraryIngest) error {
	err := verifyFileEvidence(path, uint64(row.StagedDev), uint64(row.StagedIno), row.StagedBytes, row.StagedSHA256)
	var ioErr *os.PathError
	if err != nil && (errors.Is(err, os.ErrNotExist) || !errors.As(err, &ioErr)) {
		return errUpgradeChanged
	}
	return err
}

var errUpgradeChanged = errors.New("download: upgrade evidence changed")

func checkLinks(ingest registry.LibraryIngest, paths ...string) error {
	for _, path := range paths {
		same, err := matchIngestFile(path, ingest)
		if err != nil {
			return err
		}
		if !same {
			return errUpgradeChanged
		}
	}
	return nil
}

// Keep the old link in this attempt's private directory. Its name cannot
// collide with the incoming video, and cleanup only removes StagingPath.
func (r *Runner) upgradeArchivePath(job registry.DownloadJob, attemptID int64) string {
	return filepath.Join(r.cfg.StagingDir, fmt.Sprintf("job-%d-attempt-%d", job.ID, attemptID),
		fmt.Sprintf("upgrade-from-ingest-%d.rollback", *job.UpgradeFrom))
}

func (r *Runner) checkPrivateUpgradeDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errUpgradeChanged
	}
	media, err := filepath.EvalSymlinks(r.cfg.MediaRoot)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(dir)
	if err == nil && libraryfile.WithinRoot(media, real) {
		return errUpgradeChanged
	}
	return err
}

func (r *Runner) upgradePredecessor(ctx context.Context, job registry.DownloadJob, next registry.LibraryIngest) (registry.LibraryIngest, error) {
	var old registry.LibraryIngest
	if job.UpgradeFrom == nil || next.RollbackArchivePath == nil || *next.RollbackArchivePath != r.upgradeArchivePath(job, next.AttemptID) ||
		filepath.Dir(next.StagingPath) != filepath.Dir(*next.RollbackArchivePath) || next.StagingPath == *next.RollbackArchivePath {
		return old, errUpgradeChanged
	}
	if err := r.checkPrivateUpgradeDir(filepath.Dir(*next.RollbackArchivePath)); err != nil {
		return old, err
	}
	old, err := r.cfg.Store.GetIngest(ctx, *job.UpgradeFrom)
	if err != nil {
		return old, err
	}
	for _, row := range []registry.LibraryIngest{old, next} {
		if valid, err := r.validUpgradePath(row); err != nil {
			return old, err
		} else if !valid {
			return old, errUpgradeChanged
		}
	}
	if old.State != registry.IngestCommitted || old.CommittedVersion == nil || old.TMDBID != job.TMDBID ||
		old.Season == nil || job.Season == nil || *old.Season != *job.Season ||
		old.Episode == nil || job.Episode == nil || *old.Episode != *job.Episode ||
		filepath.Dir(old.FinalPath) != filepath.Dir(next.FinalPath) || old.FinalPath == next.FinalPath ||
		(old.StagedDev == next.StagedDev && old.StagedIno == next.StagedIno) {
		return old, errUpgradeChanged
	}
	return old, nil
}

func (r *Runner) backupUpgrade(ctx context.Context, job registry.DownloadJob, next registry.LibraryIngest) error {
	old, err := r.upgradePredecessor(ctx, job, next)
	if err != nil {
		return err
	}
	if err := checkIngestBytes(old.FinalPath, old); err != nil {
		return err
	}
	archive := *next.RollbackArchivePath
	if err := os.Link(old.FinalPath, archive); err != nil && !os.IsExist(err) {
		return err
	}
	if err := checkLinks(old, archive, old.FinalPath); err != nil {
		return err
	}
	if err := libraryfile.SyncDir(filepath.Dir(archive)); err != nil {
		return err
	}
	return libraryfile.SyncDir(r.cfg.StagingDir)
}

// The original and its archive are hard links. Hash one link, then check both
// names still identify that inode after the potentially long reads.
func (r *Runner) verifyUpgradeFiles(ctx context.Context, job registry.DownloadJob, next registry.LibraryIngest) (registry.LibraryIngest, error) {
	old, err := r.upgradePredecessor(ctx, job, next)
	if err != nil {
		return old, err
	}
	if err := checkIngestBytes(next.FinalPath, next); err != nil {
		return old, err
	}
	if err := checkIngestBytes(*next.RollbackArchivePath, old); err != nil {
		return old, err
	}
	if err := checkLinks(next, next.FinalPath); err != nil {
		return old, err
	}
	return old, checkLinks(old, *next.RollbackArchivePath)
}

// Called only for a committed ingest. A crash between unlink and the cleanup
// marker leaves the new file and archive as proof that only fsync is pending.
func (r *Runner) retireUpgrade(ctx context.Context, job registry.DownloadJob, next registry.LibraryIngest) error {
	unlock, err := r.cfg.Locks.LockLibrary(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	old, err := r.verifyUpgradeFiles(ctx, job, next)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(old.FinalPath); os.IsNotExist(err) {
		return libraryfile.SyncDir(filepath.Dir(old.FinalPath))
	} else if err != nil {
		return err
	}
	ledger, err := r.ledgerFor(ctx, next.AttemptID, job)
	if err != nil {
		return err
	}
	artifact, reason, err := r.singleEpisodeVideo(ctx, job.TMDBID, coordinate{ledger.Season, ledger.Episode})
	if err != nil {
		return err
	}
	if reason != "" || !registeredVideo(job, next, ledger, artifact) {
		return errors.New("download: upgrade registration changed")
	}
	if valid, err := r.validUpgradePath(old); err != nil {
		return err
	} else if !valid {
		return errUpgradeChanged
	}
	if err := checkLinks(next, next.FinalPath); err != nil {
		return err
	}
	if err := checkLinks(old, *next.RollbackArchivePath, old.FinalPath); err != nil {
		return err
	}
	if err := os.Remove(old.FinalPath); err != nil {
		return err
	}
	return libraryfile.SyncDir(filepath.Dir(old.FinalPath))
}
