package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// manualBTRuntime bundles the real download Runner with the registry handle
// used for read-only evidence. Tests replace the resolver with a fake-backed
// Runner; the production resolver below is the only place that builds BT HTTP
// clients, and it does so through buildDownloadRunner like every other command.
type manualBTRuntime struct {
	st      *store.Store
	runner  *download.Runner
	wiring  downloadWiringResult
	closeFn func()
}

func (rt *manualBTRuntime) shutdown() {
	if rt != nil && rt.closeFn != nil {
		rt.closeFn()
	}
}

// manualBTRuntimeResolver is a seam for tests. The command never constructs a
// Prowlarr or qB client itself.
var manualBTRuntimeResolver = resolveManualBTRuntime

func resolveManualBTRuntime(global *globalOptions, opts *episodeFetchOptions) (*manualBTRuntime, error) {
	// A manual fetch requires an existing registry title. Refuse to create an
	// empty database just to fail the title lookup.
	open := store.Open
	if opts.dryRun {
		open = func(path string) (*store.Store, error) {
			return store.OpenReadOnly(path, "download_job", "local_save_exclusion")
		}
	}
	st, err := openExistingRegistry(global, "episode fetch", open)
	if err != nil {
		return nil, err
	}
	rt := &manualBTRuntime{st: st, closeFn: func() { _ = st.Close() }}
	dir := resolveDataDir(global)
	policy, err := rules.Load(dir)
	if err != nil {
		rt.shutdown()
		return nil, invalidArgument("episode fetch: read %s/rules.yaml: %w", dir, err)
	}
	runner, wiring, err := buildDownloadRunner(downloadWiringDeps{
		DataDir:     dir,
		Policy:      policy,
		Store:       st,
		SourcesPath: resolveSourcesPath(global, opts.sources),
		MediaRoot:   strings.TrimSpace(opts.mediaRoot),
		SavePath:    strings.TrimSpace(opts.downloadSavePath),
		Category:    strings.TrimSpace(opts.downloadCategory),
	})
	if err != nil {
		rt.shutdown()
		if errors.Is(err, errNoBTSource) {
			return nil, invalidArgument("episode fetch: manual delivery requires a configured downloader or drive")
		}
		return nil, fmt.Errorf("episode fetch: %w", err)
	}
	rt.runner, rt.wiring = runner, wiring
	return rt, nil
}

// validateManualBTOpts rejects every flag the converged path cannot honour
// before any job, search or external request. Rejection is explicit rather than
// a silent ignore: an operator who passes --query must not believe it shaped
// the download when it did not.
var closedBTEpisodes = regexp.MustCompile(`^[0-9]+(-[0-9]+)?(,\s*[0-9]+(-[0-9]+)?)*$`)

func validateManualBTOpts(opts *episodeFetchOptions) error {
	if opts.tmdbID <= 0 && strings.TrimSpace(opts.title) == "" && len(opts.aliases) == 0 {
		return invalidArgument("episode fetch: saving requires --tmdb-id or a unique registered --title/--year/--alias")
	}
	if mediaType := strings.ToLower(strings.TrimSpace(opts.mediaType)); mediaType != "" && mediaType != "tv" {
		return invalidArgument("episode fetch: BT supports TV only, got --media-type %q", opts.mediaType)
	}
	if !opts.seasonSet || opts.season < 1 {
		return invalidArgument("episode fetch: saving requires explicit --season N")
	}
	spec := strings.TrimSpace(opts.episodes)
	if !strings.EqualFold(spec, "all") {
		if !closedBTEpisodes.MatchString(spec) {
			return invalidArgument("episode fetch: saving requires --episodes 12, 8-14, 8,12,14 or all")
		}
		if _, err := parseEpisodeNumbers(spec, 999); err != nil {
			return err
		}
	}
	if opts.upgrade != "" {
		if _, ok := rules.QualityRank(opts.upgrade); !ok || strings.ContainsAny(spec, ",-") || strings.EqualFold(spec, "all") {
			return invalidArgument("episode fetch: --upgrade requires one explicit episode and a known quality, e.g. --episodes 12 --upgrade 2160p")
		}
	}
	switch {
	case strings.TrimSpace(opts.query) != "":
		return invalidArgument("episode fetch: remove --query, BT uses registered titles and aliases")
	case len(opts.preferTags) > 0:
		return invalidArgument("episode fetch: remove --prefer-tags, BT uses the download policy")
	case opts.minSeeders != 0:
		return invalidArgument("episode fetch: remove --min-seeders, BT uses the download policy")
	case opts.maxSizeGB != 0:
		return invalidArgument("episode fetch: remove --max-size-gb, BT uses the download policy")
	case opts.tmdbID > 0 && len(opts.aliases) > 0:
		return invalidArgument("episode fetch: cannot combine --tmdb-id and --alias")
	}
	if opts.timeout <= 0 {
		opts.timeout = 30 * time.Minute
	}
	if opts.poll <= 0 {
		opts.poll = 5 * time.Second
	}
	return nil
}

// resolveManualBTTitle accepts an explicit --tmdb-id or resolves one unique
// registry title from --title/--year/--alias. It never invents a temporary
// negative TMDB id, and an ambiguous match is an error listing the candidates.
func resolveManualBTTitle(ctx context.Context, st *store.Store, opts *episodeFetchOptions) (int64, error) {
	if opts.tmdbID > 0 {
		title, err := st.GetTitle(ctx, opts.tmdbID)
		if err != nil {
			return 0, fmt.Errorf("episode fetch: unregistered tmdb_id=%d: %w", opts.tmdbID, err)
		}
		if title.MediaType != "tv" {
			return 0, fmt.Errorf("episode fetch: tmdb_id=%d is %q, BT supports TV only", opts.tmdbID, title.MediaType)
		}
		if name := strings.TrimSpace(opts.title); name != "" {
			if _, err := requireManualIdentity(ctx, st, title, name); err != nil {
				return 0, err
			}
		}
		return opts.tmdbID, nil
	}
	names := make([]string, 0, 1+len(opts.aliases))
	if name := strings.TrimSpace(opts.title); name != "" {
		names = append(names, name)
	}
	for _, alias := range opts.aliases {
		if name := strings.TrimSpace(alias); name != "" {
			names = append(names, name)
		}
	}
	matches, err := st.ListTitlesMatching(ctx, names, opts.year)
	if err != nil {
		return 0, fmt.Errorf("episode fetch: look up registered title: %w", err)
	}
	if len(matches) == 0 {
		return 0, fmt.Errorf("episode fetch: no registry match for %q (--year=%d), run rk match or use --tmdb-id",
			strings.Join(names, " / "), opts.year)
	}
	if len(matches) > 1 {
		ids := make([]string, 0, len(matches))
		for _, match := range matches {
			ids = append(ids, strconv.FormatInt(match.TMDBID, 10))
		}
		return 0, fmt.Errorf("episode fetch: %q matches multiple titles (tmdb_id=%s), use --year or --tmdb-id",
			strings.Join(names, " / "), strings.Join(ids, ", "))
	}
	if matches[0].MediaType != "tv" {
		return 0, fmt.Errorf("episode fetch: matched tmdb_id=%d is %q, BT supports TV only", matches[0].TMDBID, matches[0].MediaType)
	}
	return matches[0].TMDBID, nil
}

// requireManualIdentity refuses an --title that is not a trusted name of the
// resolved registry work. --query would be a search term, not an identity, and
// the converged path deliberately never lets a search term widen the gate.
func requireManualIdentity(ctx context.Context, st *store.Store, title *registry.Title, name string) (bool, error) {
	matches := func(candidate string) bool {
		return strings.EqualFold(strings.TrimSpace(candidate), strings.TrimSpace(name))
	}
	if (title.NameZH != nil && matches(*title.NameZH)) || (title.NameEN != nil && matches(*title.NameEN)) {
		return true, nil
	}
	aliases, err := st.ListAliasesByTitle(ctx, title.TMDBID)
	if err == nil {
		for _, alias := range aliases {
			if alias.Kind != store.AliasKindExternal && matches(alias.Raw) {
				return true, nil
			}
		}
	}
	return false, fmt.Errorf("episode fetch: %q is not a registered title or alias for tmdb_id=%d, omit --title or use --tmdb-id",
		name, title.TMDBID)
}

func runManualBTFetch(ctx context.Context, rt *manualBTRuntime, opts *episodeFetchOptions) (*btFetchResult, error) {
	tmdbID, err := resolveManualBTTitle(ctx, rt.st, opts)
	if err != nil {
		return nil, err
	}
	spec := strings.TrimSpace(opts.episodes)
	source := opts.source
	if source == "" {
		source = rules.SourceKindBT
	}
	req := download.ManualRequest{Source: source, File: opts.handoffFile, DriveID: opts.handoffID, TMDBID: tmdbID, Season: opts.season, All: strings.EqualFold(spec, "all"), Upgrade: opts.upgrade, DryRun: opts.dryRun}
	if opts.shareID != 0 {
		req.ShareRef, err = rt.st.ShareRef(ctx, opts.shareID, tmdbID, opts.season)
		if err != nil {
			return nil, errors.New("episode fetch: private share unavailable or registered for another title or season")
		}
	}
	if opts.torrentFile != "" {
		req.Torrent, err = readTorrentFile(opts.torrentFile)
		if err != nil {
			return nil, err
		}
		req.AcceptUnknownSeeders = opts.acceptUnknownSeeders
	}
	if !req.All {
		req.Episodes, err = parseEpisodeNumbers(spec, 999)
		if err != nil {
			return nil, err
		}
	}
	title, err := rt.st.GetTitle(ctx, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("episode fetch: %w", err)
	}
	display := fmt.Sprintf("tmdb:%d", tmdbID)
	if title.NameZH != nil && strings.TrimSpace(*title.NameZH) != "" {
		display = *title.NameZH
	} else if title.NameEN != nil && strings.TrimSpace(*title.NameEN) != "" {
		display = *title.NameEN
	}
	result := &btFetchResult{
		Source: source, Site: rt.wiring.InstanceID, Title: display, TMDBID: tmdbID,
		Season: opts.season, Authorization: "manual", DryRun: opts.dryRun,
		MediaRoot: strings.TrimSpace(opts.mediaRoot), SavePath: rt.wiring.SavePath,
	}

	if source == rules.SourceKindPan || opts.handoffID != "" {
		result.Site, result.SavePath = opts.handoffID, ""
	}
	batch, err := rt.runner.PlanEpisodes(ctx, time.Now(), req)
	if len(batch.Plans) == 0 {
		return result, err
	}
	result.TargetQuality = batch.Plans[0].TargetQuality
	result.AliasSources = batch.Plans[0].AliasSources
	result.Candidates = batch.Candidates
	result.Files = batch.Files
	result.Queries = batch.Queries
	result.Partial = batch.Partial
	result.Warnings = batch.Warnings
	var ids []int64
	for _, p := range batch.Plans {
		item := btFetchJob{Episode: p.Episode, JobID: p.Job.ID, State: string(p.Job.State), SkipReason: p.SkipReason, LocalQuality: p.LocalQuality}
		if item.JobID != 0 {
			ids = append(ids, item.JobID)
		}
		if !req.All && len(req.Episodes) == 1 {
			result.btFetchJob = item
		} else {
			result.Episodes = append(result.Episodes, item)
		}
	}
	if err != nil || req.DryRun || len(ids) == 0 {
		return result, err
	}
	if result.JobID != 0 {
		rt.refreshEvidence(ctx, result)
	}
	if !opts.wait {
		return result, nil
	}
	result.Waited = true
	return result, rt.wait(ctx, result, opts, ids)
}

func (result *btFetchResult) items() []*btFetchJob {
	if len(result.Episodes) == 0 {
		return []*btFetchJob{&result.btFetchJob}
	}
	items := make([]*btFetchJob, len(result.Episodes))
	for i := range items {
		items[i] = &result.Episodes[i]
	}
	return items
}

func (rt *manualBTRuntime) wait(ctx context.Context, result *btFetchResult, opts *episodeFetchOptions, ids []int64) error {
	waitCtx := ctx
	if opts.timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, opts.timeout)
		defer cancel()
	}
	items := result.items()
	for {
		done := true
		for _, item := range items {
			if item.JobID == 0 || registry.JobState(item.State).ClosesCoordinate() {
				continue
			}
			job, _, err := rt.runner.AdvanceJob(waitCtx, item.JobID, ids...)
			if err != nil {
				if waitCtx.Err() != nil {
					return rt.onTimeout(result, waitCtx.Err())
				}
				return err
			}
			item.State = string(job.State)
			result.Canceled = result.Canceled || job.State == registry.JobCanceled
			done = done && job.State.ClosesCoordinate()
		}
		if done {
			if result.JobID > 0 {
				rt.refreshEvidence(ctx, result)
			}
			return nil
		}
		timer := time.NewTimer(opts.poll)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return rt.onTimeout(result, waitCtx.Err())
		case <-timer.C:
		}
	}
}

func (rt *manualBTRuntime) onTimeout(result *btFetchResult, cause error) error {
	// Read the job with a fresh context: the wait context is already expired,
	// but the caller still needs the durable state and id.
	for _, item := range result.items() {
		if item.JobID == 0 {
			continue
		}
		if job, err := rt.st.GetJob(context.Background(), item.JobID); err == nil {
			item.State = string(job.State)
		}
	}
	if result.JobID > 0 {
		rt.refreshEvidence(context.Background(), result)
	}
	result.Timeout = true
	if errors.Is(cause, context.Canceled) {
		result.Warnings = append(result.Warnings, "wait canceled, job and qB state unchanged")
	}
	return nil
}

// refreshEvidence fills the JSON/human report from persisted attempt/ingest/
// artifact rows. It is read-only and never alters job or qB state.
func (rt *manualBTRuntime) refreshEvidence(ctx context.Context, result *btFetchResult) {
	attempts, err := rt.st.ListAttempts(ctx, result.JobID)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("read attempt: %v", err))
		return
	}
	result.Attempts = result.Attempts[:0]
	for _, attempt := range attempts {
		item := btFetchAttempt{
			Generation: attempt.Generation, SubmissionState: attempt.SubmissionState,
			SubmitCount: attempt.SubmitCount,
		}
		if attempt.IsDelivery() {
			result.Attempts = append(result.Attempts, item)
			continue
		}
		if attempt.ExternalID != nil {
			item.ExternalID = *attempt.ExternalID
		}
		if attempt.SavePath != nil {
			item.SavePath = *attempt.SavePath
		}
		if attempt.Category != nil {
			item.Category = *attempt.Category
		}
		result.Attempts = append(result.Attempts, item)
	}
	result.Ingests = result.Ingests[:0]
	if len(attempts) > 0 {
		ingests, err := rt.st.ListIngests(ctx, store.IngestFilter{AttemptID: attempts[0].ID})
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("read ingest: %v", err))
		}
		for _, ingest := range ingests {
			result.Ingests = append(result.Ingests, btFetchIngest{
				State: string(ingest.State), Format: ingest.Format,
				Bytes: ingest.StagedBytes, FinalPath: ingest.FinalPath,
			})
		}
	}
	result.Artifacts = result.Artifacts[:0]
	artifacts, err := rt.st.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: result.TMDBID})
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("read artifact: %v", err))
		return
	}
	for _, artifact := range artifacts {
		if artifact.Season == nil || artifact.Episode == nil || *artifact.Season != result.Season || *artifact.Episode != result.Episode {
			continue
		}
		if artifact.Path == nil || artifact.TaskID == nil || *artifact.TaskID != result.JobID {
			continue
		}
		if artifact.Kind != nil && strings.EqualFold(*artifact.Kind, "strm") {
			continue
		}
		item := btFetchArtifact{Path: *artifact.Path, TaskID: *artifact.TaskID}
		if artifact.Kind != nil {
			item.Kind = *artifact.Kind
		}
		if artifact.Format != nil {
			item.Format = *artifact.Format
		}
		if artifact.Bytes != nil {
			item.Bytes = *artifact.Bytes
		}
		result.Artifacts = append(result.Artifacts, item)
		result.Dir = filepath.Dir(*artifact.Path)
	}
}

func readTorrentFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".torrent") || info.Size() > download.MaxTorrentBytes {
		return nil, invalidArgument("episode fetch: use a regular .torrent file up to 16 MiB; a magnet has no verified file list")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("episode fetch: cannot open the torrent")
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return nil, errors.New("episode fetch: torrent changed while opening")
	}
	body, err := io.ReadAll(io.LimitReader(f, download.MaxTorrentBytes+1))
	if err != nil || len(body) == 0 || len(body) > download.MaxTorrentBytes {
		return nil, errors.New("episode fetch: invalid torrent size or contents")
	}
	return body, nil
}
