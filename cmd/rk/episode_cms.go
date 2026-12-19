package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type cmsFetchReport struct {
	TMDBID         int64 `json:"tmdb_id"`
	DryRun         bool  `json:"dry_run"`
	SourceEpisodes []int `json:"source_episodes"`
	*lifecycle.MaterializationOutcome
}

func runCMSFetch(ctx context.Context, cmd *cobra.Command, global *globalOptions, opts *episodeFetchOptions) error {
	if opts.season <= 0 || opts.tmdbID < 0 || opts.year < 0 {
		return invalidArgument("episode fetch: season must be positive and TMDB ID and year nonnegative")
	}
	if opts.tmdbID == 0 && strings.TrimSpace(opts.title) == "" {
		return invalidArgument("episode fetch: specify --tmdb-id or --title with optional --year")
	}
	dbPath := filepath.Join(resolveDataDir(global), "registry.db")
	if _, err := os.Stat(dbPath); err != nil {
		return fmt.Errorf("episode fetch: register the title with rk match first: %w", err)
	}
	stack, err := newAutoStack(global, autoBuildOptions{
		sourcesPath: opts.sources, mediaRoot: opts.mediaRoot, serveURL: opts.serveURL,
		cmsFetchSeason: opts.season, cmsFetchSite: opts.site, dryRun: opts.dryRun,
		exclusiveCreate: true,
		warnf: func(format string, args ...any) {
			fmt.Fprintf(cmd.ErrOrStderr(), "warn: "+format+"\n", args...)
		},
	})
	if err != nil {
		return fmt.Errorf("episode fetch: %w", err)
	}
	defer stack.Close()
	if stack.materializer == nil {
		return invalidArgument("episode fetch: set fntv.media_root or --media-root")
	}
	if rejection := stack.materializer.serveURL.rejection("episode fetch"); rejection != "" {
		return invalidArgument("episode fetch: L0 preflight failed: %s", rejection)
	}
	title, err := resolveCMSFetchTitle(ctx, stack.store, opts)
	if err != nil {
		return err
	}
	if title.TMDBID <= 0 || autoDisplayName(title) == "" {
		return fmt.Errorf("episode fetch: confirm title and identity with rk match first")
	}
	if title.MediaType != "tv" && title.MediaType != "movie" {
		return fmt.Errorf("episode fetch: unsupported registry media type %q", title.MediaType)
	}
	if title.MediaType == "movie" && (opts.season != 1 || (opts.episodes != "" && opts.episodes != "1")) {
		return invalidArgument("episode fetch: movies have only one feature")
	}

	run := &backfillRun{stack: stack, apply: !opts.dryRun}
	found, detail, err := run.sourceStep(ctx, title)
	if err != nil {
		return err
	}
	var available []int
	for _, candidate := range found.Sources {
		if candidate.Kind == "cms" && candidate.Season != nil && *candidate.Season == opts.season && candidate.Episode != nil &&
			(candidate.Alive == nil || *candidate.Alive) {
			available = append(available, *candidate.Episode)
		}
	}
	slices.Sort(available)
	available = slices.Compact(available)
	if len(available) == 0 {
		return fmt.Errorf("episode fetch: TMDB %d has no usable CMS source this season: %s", title.TMDBID, detail)
	}
	numbers := available
	if strings.TrimSpace(opts.episodes) != "" {
		numbers, err = parseEpisodeNumbers(opts.episodes, available[len(available)-1])
		if err != nil {
			return err
		}
	}
	refs := make([]lifecycle.EpisodeRef, 0, len(numbers))
	for _, number := range numbers {
		if !slices.Contains(available, number) {
			return fmt.Errorf("episode fetch: no usable CMS source for S%02dE%02d", opts.season, number)
		}
		refs = append(refs, lifecycle.EpisodeRef{Season: opts.season, Episode: number})
	}
	report := cmsFetchReport{TMDBID: title.TMDBID, DryRun: opts.dryRun, SourceEpisodes: numbers}
	if !opts.dryRun {
		if warning, ok := cifsOutWarning(stack.materializer.mediaRoot, "--media-root"); ok {
			fmt.Fprintln(cmd.ErrOrStderr(), "warn:", warning)
		}
		report.MaterializationOutcome, err = stack.engine.MaterializeMissing(ctx, title, refs...)
		if err != nil && report.MaterializationOutcome == nil {
			return err
		}
	}
	if global != nil && global.json {
		if encodeErr := encodeJSON(cmd.OutOrStdout(), report); encodeErr != nil {
			return encodeErr
		}
		return err
	}
	if opts.dryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "TMDB %d S%02d available episodes %s (dry-run)\n", title.TMDBID, opts.season, formatEpisodeNumbers(numbers))
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "TMDB %d S%02d written=%d existing=%d remaining=%d\n", title.TMDBID, opts.season, report.Written, len(report.Existing), report.Remaining)
	if report.Unregistered != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "warn:", report.Unregistered, "published but unregistered")
	}
	if err == nil && (len(report.Refused) > 0 || len(report.Withdrawn) > 0 || report.Written+len(report.Existing) < len(numbers)) {
		fmt.Fprintln(cmd.ErrOrStderr(), "warn:", report.Detail)
	}
	return err
}

func resolveCMSFetchTitle(ctx context.Context, st *store.Store, opts *episodeFetchOptions) (*registry.Title, error) {
	name := strings.TrimSpace(opts.title)
	if opts.tmdbID > 0 {
		title, err := st.GetTitle(ctx, opts.tmdbID)
		if err != nil {
			return nil, fmt.Errorf("episode fetch: register TMDB %d first: %w", opts.tmdbID, err)
		}
		if name != "" {
			if _, err := requireManualIdentity(ctx, st, title, name); err != nil {
				return nil, err
			}
		}
		if opts.year > 0 && opts.year != autoTitleYear(title) {
			return nil, invalidArgument("episode fetch: TMDB %d does not match --year %d", opts.tmdbID, opts.year)
		}
		return title, nil
	}
	matches, err := st.ListTitlesMatching(ctx, []string{name}, opts.year)
	if err != nil {
		return nil, err
	}
	if len(matches) != 1 {
		return nil, invalidArgument("episode fetch: %q (year %d) matches %d titles, specify --tmdb-id", name, opts.year, len(matches))
	}
	return &matches[0], nil
}
