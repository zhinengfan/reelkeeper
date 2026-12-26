package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Resolution bands are independent of the advertised quality, job target and
// tolerance. Only the probe's dimensions can establish a baseline for upgrades.
func measuredQuality(v Verification) string {
	for _, label := range []string{"2160p", "1080p", "720p", "480p"} {
		width, height := rules.QualityDimensions(label)
		if v.Width >= width && v.Height >= height {
			return label
		}
	}
	return ""
}

func (r *Runner) singleEpisodeVideo(ctx context.Context, tmdbID int64, coord coordinate) (*registry.Artifact, string, error) {
	artifacts, err := r.cfg.Store.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: tmdbID})
	if err != nil {
		return nil, "", err
	}
	var video *registry.Artifact
	for i := range artifacts {
		a := &artifacts[i]
		if a.Season == nil || *a.Season != coord.season || a.Episode == nil || *a.Episode != coord.episode ||
			(a.Kind != nil && *a.Kind == "strm") {
			continue
		}
		if video != nil {
			return nil, "local_conflict", nil
		}
		video = a
	}
	if video == nil || video.TaskID == nil || video.Kind == nil || *video.Kind != "mp4" {
		return nil, "local_unmanaged", nil
	}
	return video, "", nil
}

// upgradeSource is also used for previews. Check the recorded identity here
// and reserve hashing the video for publication and retirement.
func (r *Runner) upgradeSource(ctx context.Context, title *registry.Title, coord coordinate, target string) (*int64, string, string, error) {
	video, reason, err := r.singleEpisodeVideo(ctx, title.TMDBID, coord)
	if err != nil || reason != "" {
		return nil, "", reason, err
	}
	job, err := r.cfg.Store.GetJob(ctx, *video.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", "local_unmanaged", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	if job.State != registry.JobCompleted || job.TMDBID != title.TMDBID || job.MediaType != "tv" ||
		job.Season == nil || *job.Season != coord.season || job.Episode == nil || *job.Episode != coord.episode {
		return nil, "", "local_unmanaged", nil
	}
	attempts, err := r.cfg.Store.ListAttempts(ctx, job.ID)
	if err != nil {
		return nil, "", "", err
	}
	if len(attempts) == 0 || attempts[0].Generation != job.AttemptNo {
		return nil, "", "local_unmanaged", nil
	}
	ingests, err := r.cfg.Store.ListIngests(ctx, store.IngestFilter{AttemptID: attempts[0].ID, States: []registry.IngestState{registry.IngestCommitted}})
	if err != nil {
		return nil, "", "", err
	}
	if len(ingests) != 1 {
		return nil, "", "local_unmanaged", nil
	}
	old := ingests[0]
	ledger, err := r.ledgerFor(ctx, old.AttemptID, job)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", "local_unmanaged", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	if !registeredVideo(job, old, ledger, video) {
		return nil, "", "local_changed", nil
	}
	local := ledger.MeasuredQuality
	rank, known := rules.QualityRank(local)
	if !known {
		return nil, "", "local_quality_unknown", nil
	}
	// Older registrations may be named after the requested quality. Their
	// committed path and file identity remain the source of truth.
	if job.QualityRevision != "" {
		expected, err := r.cfg.Library.ExpectedPath(title, coord.season, coord.episode, local, "."+old.Format)
		if err != nil {
			return nil, "", "", err
		}
		if old.FinalPath != expected {
			return nil, "", "local_changed", nil
		}
	}
	valid, err := r.validUpgradePath(old)
	if err != nil {
		return nil, "", "", err
	}
	same, err := matchIngestFile(old.FinalPath, old)
	if err != nil {
		return nil, "", "", err
	}
	if !valid || !same {
		return nil, "", "local_changed", nil
	}
	entries, err := os.ReadDir(filepath.Dir(old.FinalPath))
	if err != nil {
		return nil, "", "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == filepath.Base(old.FinalPath) || !bt.IsVideoPath(name) {
			continue
		}
		season, episode, explicit := bt.ReleaseCoordinates(name)
		if !bt.HasEpisodeRange(name) && (explicit && season != coord.season || episode > 0 && episode != coord.episode) {
			continue
		}
		own, err := r.pendingUpgradeFile(ctx, old, target, filepath.Join(filepath.Dir(old.FinalPath), name))
		if err != nil {
			return nil, "", "", err
		}
		if !own {
			return nil, "", "local_conflict", nil
		}
	}
	goal, known := rules.QualityRank(target)
	if !known {
		return nil, local, "target_quality_unknown", nil
	}
	if rank >= goal {
		return nil, local, "target_met", nil
	}
	next, err := r.cfg.Library.ExpectedPath(title, coord.season, coord.episode, target, "."+old.Format)
	if err != nil {
		return nil, local, "", err
	}
	if next == old.FinalPath {
		return nil, local, "upgrade_path_conflict", nil
	}
	return &old.ID, local, "", nil
}

func registeredVideo(job registry.DownloadJob, ingest registry.LibraryIngest, ledger registry.DownloadAttemptEpisode, a *registry.Artifact) bool {
	return ingest.State == registry.IngestCommitted && ingest.CommittedVersion != nil &&
		ingest.MediaType == job.MediaType && ingest.TMDBID == job.TMDBID &&
		ingest.Season != nil && *ingest.Season == ledger.Season && ingest.Episode != nil && *ingest.Episode == ledger.Episode &&
		ledger.State == registry.AttemptEpisodeRegistered && ledger.ArtifactID != nil && *ledger.ArtifactID == a.ID &&
		ledger.LibraryPath != nil && *ledger.LibraryPath == ingest.FinalPath && ledger.Bytes != nil && *ledger.Bytes == ingest.StagedBytes &&
		ledger.SHA256 != nil && *ledger.SHA256 == ingest.StagedSHA256 && len(ingest.StagedSHA256) == 64 &&
		*a.TaskID == job.ID &&
		a.Path != nil && *a.Path == ingest.FinalPath && a.Format != nil && *a.Format == ingest.Format &&
		a.Bytes != nil && *a.Bytes == ingest.StagedBytes && ingest.StagedBytes > 0
}

func matchIngestFile(path string, ingest registry.LibraryIngest) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dev, ino, ok := deviceInode(info)
	return info.Mode().IsRegular() && ok && dev == uint64(ingest.StagedDev) && ino == uint64(ingest.StagedIno) && info.Size() == ingest.StagedBytes, nil
}

func (r *Runner) validUpgradePath(ingest registry.LibraryIngest) (bool, error) {
	guard, err := libraryfile.NewRootGuard(r.cfg.MediaRoot)
	if err != nil {
		return false, err
	}
	dev, ino, ok := guard.Identity()
	if !ok || ingest.MediaRootID == nil || *ingest.MediaRootID != fmt.Sprintf("%d:%d", dev, ino) || !libraryfile.WithinRoot(guard.Lexical(), ingest.FinalPath) || !bt.IsVideoPath(ingest.FinalPath) {
		return false, nil
	}
	return true, guard.CheckDir(filepath.Dir(ingest.FinalPath), nil)
}

// A crash can leave the new link visible before the published state lands.
// Only the pending upgrade's exact link is exempt from the conflict check.
func (r *Runner) pendingUpgradeFile(ctx context.Context, old registry.LibraryIngest, target, path string) (bool, error) {
	active, err := r.cfg.Store.ListIngests(ctx, store.IngestFilter{ActiveOnly: true})
	if err != nil {
		return false, err
	}
	for _, next := range active {
		if next.FinalPath != path || next.TMDBID != old.TMDBID || next.State == registry.IngestRollingBack {
			continue
		}
		if same, err := matchIngestFile(path, next); err != nil || !same {
			return false, err
		}
		attempt, err := r.cfg.Store.GetAttempt(ctx, next.AttemptID)
		if err != nil {
			return false, err
		}
		job, err := r.cfg.Store.GetJob(ctx, attempt.JobID)
		if err != nil {
			return false, err
		}
		ingesting := job.State == registry.JobIngesting || job.State == registry.JobWaiting && job.ResumeState != nil && *job.ResumeState == string(registry.JobIngesting)
		return ingesting && job.UpgradeFrom != nil && *job.UpgradeFrom == old.ID &&
			next.RollbackArchivePath != nil && *next.RollbackArchivePath == r.upgradeArchivePath(job, next.AttemptID) &&
			job.AttemptNo == attempt.Generation && strings.EqualFold(job.TargetQuality, target), nil
	}
	return false, nil
}
