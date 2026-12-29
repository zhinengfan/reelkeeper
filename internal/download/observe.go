package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func (r *Runner) sourceFailure(ctx context.Context, job registry.DownloadJob, err error) (registry.DownloadJob, string, error) {
	if errors.Is(err, os.ErrNotExist) {
		out, err := r.wait(ctx, job, "file_not_ready", "waiting for completed file at the save path", r.now().Add(r.policyConfig().PollInterval))
		return out, "file_not_ready", err
	}
	return r.failStep(ctx, job, "invalid_torrent_file", err.Error())
}

func (r *Runner) advanceDownloading(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, string, error) {
	attempt, err := r.latestAttempt(ctx, job.ID)
	if err != nil {
		return job, "attempt", err
	}
	auth, candidate, err := r.authorizeAttempt(ctx, job, attempt)
	if err != nil {
		return r.authorizationFailure(ctx, job, err)
	}
	cfg := auth.config
	if !r.matchesAttemptTarget(attempt) {
		return r.waitForAttemptTarget(ctx, job)
	}
	if attempt.ExternalID == nil {
		return r.failStep(ctx, job, "attempt_evidence", "external id missing")
	}
	handle := r.adapterHandle(*attempt.ExternalID)
	state, found, err := r.cfg.Adapter.Inspect(ctx, handle)
	if err != nil {
		next := r.now().Add(r.backoff(attempt.SubmitCount))
		out, err := r.wait(ctx, job, "inspect_failed", err.Error(), next)
		return out, "inspect_failed", err
	}
	if !found {
		next := r.now().Add(cfg.PollInterval)
		out, err := r.wait(ctx, job, "torrent_missing", "managed torrent is no longer visible; no automatic re-add", next)
		return out, "torrent_missing", err
	}
	if !exactExternalState(state, handle, r.cfg.SavePath, r.cfg.Category) {
		return r.failStep(ctx, job, "external_conflict", "managed torrent instance/path/category changed")
	}
	var selected ExternalFile
	complete := state.Progress >= 1 && state.Complete
	if candidate.Selective {
		selected, err = r.boundFile(ctx, job, attempt, state)
		if err != nil {
			why := selectionReason(err)
			out, err := r.wait(ctx, job, why, "bound file not confirmed", r.now().Add(cfg.PollInterval))
			return out, why, err
		}
		complete = selected.Progress == 1
		if !complete && torrentStopped(state.State) {
			out, err := r.wait(ctx, job, string(pausedSelection), "managed torrent paused externally", r.now().Add(cfg.PollInterval))
			return out, string(pausedSelection), err
		}
		state.Downloaded = int64(selected.Progress * float64(selected.Size))
	}
	now := r.now()
	stallSince := attempt.StallSince
	if complete {
		stallSince = nil
	} else if stallSince == nil || state.Downloaded != attempt.LastDownloaded || (state.LastActivity > 0 && state.LastActivity > *stallSince) {
		value := now.Unix()
		stallSince = &value
	}
	attempt, err = r.cfg.Store.UpdateDownloadObservation(ctx, attempt.ID, stringPtr(state.State), stringPtr(state.SavePath), stringPtr(state.Category), now.Unix(), stallSince, state.Downloaded)
	if err != nil {
		return job, "observation", err
	}
	lowerState := strings.ToLower(state.State)
	if lowerState == "error" || lowerState == "missingfiles" {
		return r.failStep(ctx, job, "torrent_error", state.State)
	}
	if !complete {
		if stallSince != nil && now.Sub(time.Unix(*stallSince, 0)) >= cfg.StallAfter {
			next := now.Add(cfg.PollInterval)
			out, err := r.wait(ctx, job, "stall", fmt.Sprintf("no observed byte progress for %s", cfg.StallAfter), next)
			return out, "stall", err
		}
		return job, "downloading", nil
	}
	if !candidate.Selective {
		files, err := r.cfg.Adapter.ListFiles(ctx, handle)
		if err != nil {
			next := now.Add(r.backoff(attempt.SubmitCount))
			out, err := r.wait(ctx, job, "files_failed", err.Error(), next)
			return out, "files_failed", err
		}
		if candidate.Manifest {
			ledger, err := r.ledgerFor(ctx, attempt.ID, job)
			if err != nil || len(files) != 1 || ledger.SourceRelPath == nil || ledger.Bytes == nil || files[0].Name != *ledger.SourceRelPath || files[0].Size != *ledger.Bytes {
				return r.failStep(ctx, job, "invalid_torrent_file", "single-file manifest changed")
			}
		}
		selected, err = selectEpisodeFile(files, state.SavePath, *job.Season, *job.Episode)
		if err != nil {
			return r.failStep(ctx, job, "invalid_torrent_file", err.Error())
		}
	}
	if selected.Progress != 1 || selected.Priority <= 0 || selected.Size <= 0 {
		return r.failStep(ctx, job, "invalid_torrent_file", "selected file is incomplete, priority=0, empty or size-mismatched")
	}
	source, err := sourcePathUnderRoot(state.SavePath, selected.Name)
	if err != nil {
		return r.sourceFailure(ctx, job, err)
	}
	info, err := os.Lstat(source)
	if err != nil {
		return r.sourceFailure(ctx, job, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() != selected.Size {
		return r.failStep(ctx, job, "invalid_torrent_file", "selected source is not an exact regular file")
	}
	ledger := registry.DownloadAttemptEpisode{
		AttemptID: attempt.ID, Season: *job.Season, Episode: *job.Episode,
		State: registry.AttemptEpisodePlanned, SourceFileIndex: intPtr(selected.Index),
		SourceRelPath: stringPtr(filepath.ToSlash(selected.Name)), Bytes: int64Ptr(selected.Size),
	}
	if err := r.cfg.Store.UpsertAttemptEpisode(ctx, ledger); err != nil {
		return job, "ledger", err
	}
	out, err := r.transition(ctx, job, registry.JobVerifying, registry.JobTransition{})
	return out, "verifying", err
}

func selectEpisodeFile(files []ExternalFile, root string, season, episode int) (ExternalFile, error) {
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return ExternalFile{}, ErrInvalidFile
	}
	var matches, unnumbered []ExternalFile
	other := false
	for _, file := range files {
		rel := filepath.FromSlash(file.Name)
		if strings.ContainsRune(file.Name, 0) || filepath.IsAbs(rel) {
			return ExternalFile{}, ErrInvalidFile
		}
		clean := filepath.Clean(rel)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return ExternalFile{}, ErrInvalidFile
		}
		if !bt.IsVideoPath(file.Name) {
			continue
		}
		if bt.IsSamplePath(file.Name) {
			return ExternalFile{}, fmt.Errorf("%w: sample/extra %q", ErrInvalidFile, file.Name)
		}
		base := strings.TrimSuffix(filepath.Base(clean), filepath.Ext(clean))
		if bt.HasEpisodeRange(base) || bt.HasEpisodeRange(clean) {
			return ExternalFile{}, fmt.Errorf("%w: multi-episode range %q", ErrInvalidFile, file.Name)
		}
		fileSeason, fileEpisode, known := bt.FileCoordinates(base)
		if !known {
			fileSeason, fileEpisode, known = bt.FileCoordinates(clean)
		}
		if !known {
			unnumbered = append(unnumbered, file)
			continue
		}
		if fileEpisode != episode || (fileSeason > 0 && fileSeason != season) {
			other = true
			continue
		}
		matches = append(matches, file)
	}
	if other || len(matches) > 1 || (len(matches) == 1 && len(unnumbered) > 0) || len(unnumbered) > 1 {
		return ExternalFile{}, fmt.Errorf("%w: ambiguous multi-episode/pack file set", ErrInvalidFile)
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(unnumbered) == 1 {
		return unnumbered[0], nil
	}
	return ExternalFile{}, fmt.Errorf("%w: no exact episode file", ErrInvalidFile)
}
