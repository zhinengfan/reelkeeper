package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type saveOptions struct {
	tmdbID          int64
	mediaType       string
	scope           string
	season          int
	episode         int
	quality         string
	mode            string
	id              int64
	revision        int64
	includeCanceled bool
}

// defaultSaveQuality is the target quality of an explicit save intent when the
// operator does not pass --quality. It is a planner input, not a download.
const defaultSaveQuality = "1080p"

// saveIntentStore is the persistence seam for explicit save intents. The
// production implementation is *store.Store; tests use a temporary SQLite DB.
type saveIntentStore interface {
	CreateSaveIntent(context.Context, registry.LocalSaveIntent) (registry.LocalSaveIntent, error)
	GetSaveIntent(context.Context, int64) (registry.LocalSaveIntent, error)
	ListSaveIntents(context.Context, int64, bool) ([]registry.LocalSaveIntent, error)
	PauseSaveIntent(context.Context, int64, int64) (registry.LocalSaveIntent, error)
	CancelSaveIntent(context.Context, int64, int64) (registry.LocalSaveIntent, error)
}

// saveJobLister lets `status` show the jobs an intent has already created.
// It is a separate interface so a read-only test can supply a fake lister.
type saveJobLister interface {
	ListJobs(context.Context, store.JobFilter) ([]registry.DownloadJob, error)
}

type saveRuntime struct {
	intents saveIntentStore
	jobs    downloadJobStore
	close   func()
}

func (rt *saveRuntime) shutdown() {
	if rt != nil && rt.close != nil {
		rt.close()
	}
}

const favoriteSaveHelp = "Following favorites is off by default. After authorization, only new favorites are followed.\n" +
	"Existing favorites require separate confirmation in setup."

func newLibrarySaveCmd(global *globalOptions) *cobra.Command {
	opts := &saveOptions{}
	cmd := &cobra.Command{
		Use:   "save",
		Short: "Manage local save plans and favorite retention",
		Long: favoriteSaveHelp + "\n\n" +
			"Manual decisions take priority over following favorites. The most specific manual decision wins.\n" +
			"Use enable to save, pause to hold a plan, cancel to end it, or off to block future automatic saves.\n" +
			"Removing a favorite keeps its saved files protected. Use release to review that protection.\n" +
			"Off and release are local admin commands. Both preview changes until you add --apply.",
	}
	cmd.AddCommand(
		newSaveEnableCmd(global, opts),
		newSaveOffCmd(global),
		newSaveReleaseCmd(global),
		newSavePauseCmd(global, opts),
		newSaveCancelCmd(global, opts),
		newSaveListCmd(global, opts),
		newSaveStatusCmd(global, opts),
	)
	return cmd
}

func resolveSaveRuntime(global *globalOptions, readOnly bool, command string) (*saveRuntime, error) {
	var s *store.Store
	var err error
	if readOnly {
		s, err = openExistingRegistry(global, command, func(path string) (*store.Store, error) {
			tables := []string{"local_save_intent"}
			if command == "library save status" {
				tables = append(tables, "download_job")
			}
			return store.OpenReadOnly(path, tables...)
		})
	} else {
		s, err = store.Open(downloadDBPath(global))
		if err != nil {
			return nil, fmt.Errorf("%s: open registry %s: %w", command, downloadDBPath(global), err)
		}
	}
	if err != nil {
		return nil, err
	}
	return &saveRuntime{intents: s, jobs: s, close: func() { _ = s.Close() }}, nil
}

func newSaveEnableCmd(global *globalOptions, opts *saveOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enable",
		Short: "Enable local saving on the next planning cycle",
		Long:  "Create a manual save plan. Removing a favorite leaves this plan in place.\n" + favoriteSaveHelp,
		RunE: func(cmd *cobra.Command, _ []string) error {
			intent, err := buildSaveIntent(opts)
			if err != nil {
				return usageError{err}
			}
			rt, err := resolveSaveRuntime(global, false, "library save enable")
			if err != nil {
				return err
			}
			defer rt.shutdown()
			return executeSaveEnable(cmd, rt, global, intent)
		},
	}
	addSaveTargetFlags(cmd, opts)
	cmd.Flags().StringVar(&opts.quality, "quality", defaultSaveQuality, "Target resolution, e.g. 720p, 1080p or 2160p")
	cmd.Flags().StringVar(&opts.mode, "mode", registry.SaveModeOn, "Manual saving only (on). Authorize favorite following in setup")
	return cmd
}

func addSaveTargetFlags(cmd *cobra.Command, opts *saveOptions) {
	cmd.Flags().Int64Var(&opts.tmdbID, "tmdb", 0, "Positive TMDB ID (required)")
	cmd.Flags().StringVar(&opts.mediaType, "media-type", "tv", "tv or movie")
	cmd.Flags().StringVar(&opts.scope, "scope", "", "title, season or episode (inferred from --season and --episode)")
	cmd.Flags().IntVar(&opts.season, "season", 0, "Season number for season or episode scope")
	cmd.Flags().IntVar(&opts.episode, "episode", 0, "Episode number for episode scope")
}

func buildSaveIntent(opts *saveOptions) (registry.LocalSaveIntent, error) {
	intent, err := saveTarget(opts)
	if err != nil {
		return intent, fmt.Errorf("library save enable: %w", err)
	}
	mode := strings.ToLower(strings.TrimSpace(opts.mode))
	if mode != registry.SaveModeOn {
		return intent, fmt.Errorf("library save enable: unsupported --mode %q. Use on. "+
			"Removing a favorite does not cancel an explicit request", opts.mode)
	}
	quality := strings.TrimSpace(opts.quality)
	if quality == "" {
		return intent, errors.New("library save enable: --quality cannot be empty")
	}
	intent.Mode, intent.TargetQuality = registry.SaveModeOn, quality
	intent.State, intent.Revision = registry.SaveIntentActive, 1
	return intent, registry.ValidSaveIntent(&intent)
}

func saveTarget(opts *saveOptions) (registry.LocalSaveIntent, error) {
	var intent registry.LocalSaveIntent
	if opts.tmdbID <= 0 {
		return intent, errors.New("--tmdb must be positive")
	}
	mediaType := strings.ToLower(strings.TrimSpace(opts.mediaType))
	if mediaType != "tv" && mediaType != "movie" {
		return intent, errors.New("invalid --media-type (use tv or movie)")
	}
	scope := strings.ToLower(strings.TrimSpace(opts.scope))
	if scope == "" {
		switch {
		case opts.season > 0 && opts.episode > 0:
			scope = registry.SaveScopeEpisode
		case opts.season > 0:
			scope = registry.SaveScopeSeason
		default:
			scope = registry.SaveScopeTitle
		}
	}
	if opts.season < 0 || opts.episode < 0 {
		return intent, errors.New("--season and --episode cannot be negative")
	}
	intent = registry.LocalSaveIntent{
		TMDBID: opts.tmdbID, MediaType: mediaType, Scope: scope,
	}
	switch scope {
	case registry.SaveScopeTitle:
		if opts.season != 0 || opts.episode != 0 {
			return intent, errors.New("title scope excludes --season and --episode")
		}
	case registry.SaveScopeSeason:
		if opts.season <= 0 {
			return intent, errors.New("season scope requires a positive --season")
		}
		if opts.episode != 0 {
			return intent, errors.New("season scope excludes --episode")
		}
		season := opts.season
		intent.Season = &season
	case registry.SaveScopeEpisode:
		if opts.season <= 0 || opts.episode <= 0 {
			return intent, errors.New("episode scope requires positive --season and --episode")
		}
		season, episode := opts.season, opts.episode
		intent.Season, intent.Episode = &season, &episode
	default:
		return intent, errors.New("invalid --scope (use title, season or episode)")
	}
	if mediaType == "movie" && scope != registry.SaveScopeTitle {
		return intent, errors.New("movies require title scope")
	}
	return intent, nil
}

func executeSaveEnable(cmd *cobra.Command, rt *saveRuntime, global *globalOptions, intent registry.LocalSaveIntent) error {
	ctx := cmd.Context()
	created, err := rt.intents.CreateSaveIntent(ctx, intent)
	if err != nil {
		return fmt.Errorf("library save enable: %w", err)
	}
	view := intentView(created)
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), view)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "library save enable: id=%d tmdb=%d scope=%s mode=%s state=%s revision=%d quality=%s (next planning cycle)\n",
		view.ID, view.TMDBID, view.Scope, view.Mode, view.State, view.Revision, view.TargetQuality)
	return nil
}

func newSavePauseCmd(global *globalOptions, opts *saveOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pause",
		Short: "Pause a plan and keep local files",
		Long: "Hold this plan. Favorite sync will not resume it. Cancel the paused plan before replacing it.\n" +
			"Use off for a persistent block on automatic saves. Already submitted downloads may continue.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return executeSaveTransition(cmd, global, opts, false)
		},
	}
	addSaveTransitionFlags(cmd, opts)
	return cmd
}

func newSaveCancelCmd(global *globalOptions, opts *saveOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cancel",
		Short: "End a save decision and keep local files",
		Long: "End this decision. A broader plan or a later favorite may authorize new tasks.\n" +
			"Use off to keep blocking automatic saves. Already submitted downloads may continue.\n" +
			"Cancel keeps local files and their favorite retention.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return executeSaveTransition(cmd, global, opts, true)
		},
	}
	addSaveTransitionFlags(cmd, opts)
	return cmd
}

func addSaveTransitionFlags(cmd *cobra.Command, opts *saveOptions) {
	cmd.Flags().Int64Var(&opts.id, "id", 0, "Save request ID from list or status (required)")
	cmd.Flags().Int64Var(&opts.revision, "revision", 0, "Current positive revision (required for concurrency control)")
}

func executeSaveTransition(cmd *cobra.Command, global *globalOptions, opts *saveOptions, cancel bool) error {
	verb := "pause"
	if cancel {
		verb = "cancel"
	}
	if opts.id <= 0 {
		return invalidArgument("library save %s: --id must be positive", verb)
	}
	if opts.revision <= 0 {
		return invalidArgument("library save %s: --revision must be positive. Read the current revision with list or status", verb)
	}
	rt, err := resolveSaveRuntime(global, false, "library save "+verb)
	if err != nil {
		return err
	}
	defer rt.shutdown()
	ctx := cmd.Context()
	var intent registry.LocalSaveIntent
	if cancel {
		intent, err = rt.intents.CancelSaveIntent(ctx, opts.id, opts.revision)
	} else {
		intent, err = rt.intents.PauseSaveIntent(ctx, opts.id, opts.revision)
	}
	if err != nil {
		return fmt.Errorf("library save %s: %w", verb, err)
	}
	view := intentView(intent)
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), view)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "library save %s: id=%d scope=%s state=%s revision=%d (local files kept)\n",
		verb, view.ID, view.Scope, view.State, view.Revision)
	return nil
}

func newSaveListCmd(global *globalOptions, opts *saveOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List save decisions, including persistent blocks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rt, err := resolveSaveRuntime(global, true, "library save list")
			if err != nil {
				return err
			}
			defer rt.shutdown()
			return executeSaveList(cmd, rt, global, opts)
		},
	}
	cmd.Flags().Int64Var(&opts.tmdbID, "tmdb", 0, "Filter by TMDB ID (0 for all)")
	cmd.Flags().BoolVar(&opts.includeCanceled, "all", false, "Include canceled requests")
	return cmd
}

func executeSaveList(cmd *cobra.Command, rt *saveRuntime, global *globalOptions, opts *saveOptions) error {
	ctx := cmd.Context()
	intents, err := rt.intents.ListSaveIntents(ctx, opts.tmdbID, opts.includeCanceled)
	if err != nil {
		return fmt.Errorf("library save list: %w", err)
	}
	views := make([]saveIntentJSON, 0, len(intents))
	for _, intent := range intents {
		views = append(views, intentView(intent))
	}
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), struct {
			Intents []saveIntentJSON `json:"intents"`
		}{Intents: views})
	}
	out := cmd.OutOrStdout()
	if len(views) == 0 {
		fmt.Fprintln(out, "library save list: no save requests")
		return nil
	}
	fmt.Fprintln(out, "library save list: id tmdb scope mode state revision quality created updated media target")
	for _, view := range views {
		fmt.Fprintf(out, "  %d %d %s %s %s %d %s %s %s %s %s\n",
			view.ID, view.TMDBID, view.Scope, view.Mode, view.State, view.Revision,
			orDash(view.TargetQuality), formatUnix(view.CreatedAt), formatUnix(view.UpdatedAt),
			view.MediaType, jobScope(view.Season, view.Episode))
	}
	return nil
}

func newSaveStatusCmd(global *globalOptions, opts *saveOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show save requests and associated tasks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if opts.id <= 0 && opts.tmdbID <= 0 {
				return invalidArgument("library save status: specify --id or --tmdb")
			}
			rt, err := resolveSaveRuntime(global, true, "library save status")
			if err != nil {
				return err
			}
			defer rt.shutdown()
			return executeSaveStatus(cmd, rt, global, opts)
		},
	}
	cmd.Flags().Int64Var(&opts.id, "id", 0, "Save request ID (defaults to all requests for --tmdb)")
	cmd.Flags().Int64Var(&opts.tmdbID, "tmdb", 0, "TMDB ID (required without --id)")
	return cmd
}

func executeSaveStatus(cmd *cobra.Command, rt *saveRuntime, global *globalOptions, opts *saveOptions) error {
	ctx := cmd.Context()
	var intents []registry.LocalSaveIntent
	if opts.id > 0 {
		intent, err := rt.intents.GetSaveIntent(ctx, opts.id)
		if err != nil {
			return fmt.Errorf("library save status: %w", err)
		}
		intents = []registry.LocalSaveIntent{intent}
	} else {
		found, err := rt.intents.ListSaveIntents(ctx, opts.tmdbID, true)
		if err != nil {
			return fmt.Errorf("library save status: %w", err)
		}
		intents = found
	}
	type statusEntry struct {
		Intent saveIntentJSON    `json:"intent"`
		Jobs   []downloadJobView `json:"jobs"`
	}
	entries := make([]statusEntry, 0, len(intents))
	for _, intent := range intents {
		entry := statusEntry{Intent: intentView(intent), Jobs: []downloadJobView{}}
		if rt.jobs != nil {
			jobs, err := rt.jobs.ListJobs(ctx, store.JobFilter{TMDBID: intent.TMDBID})
			if err != nil {
				return fmt.Errorf("library save status: list jobs for tmdb=%d: %w", intent.TMDBID, err)
			}
			jobRT := &downloadRuntime{jobs: rt.jobs}
			for _, job := range jobs {
				view, err := buildJobView(ctx, jobRT, job)
				if err != nil {
					return fmt.Errorf("library save status: job %d: %w", job.ID, err)
				}
				entry.Jobs = append(entry.Jobs, view)
			}
		}
		entries = append(entries, entry)
	}
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), struct {
			Status []statusEntry `json:"status"`
		}{Status: entries})
	}
	out := cmd.OutOrStdout()
	for _, entry := range entries {
		view := entry.Intent
		fmt.Fprintf(out, "library save status: id=%d tmdb=%d scope=%s mode=%s state=%s revision=%d quality=%s\n",
			view.ID, view.TMDBID, view.Scope, view.Mode, view.State, view.Revision, view.TargetQuality)
		fmt.Fprintf(out, "  created=%s updated=%s canceled=%s jobs=%d\n",
			formatUnix(view.CreatedAt), formatUnix(view.UpdatedAt), formatUnixPtr(view.CanceledAt), len(entry.Jobs))
		for _, job := range entry.Jobs {
			fmt.Fprintf(out, "    job %d %s %s version=%d error=%s\n",
				job.ID, jobScope(job.Season, job.Episode), job.State, job.Version, jobError(job))
		}
	}
	return nil
}

type saveIntentJSON struct {
	ID            int64  `json:"id"`
	TMDBID        int64  `json:"tmdb_id"`
	MediaType     string `json:"media_type"`
	Scope         string `json:"scope"`
	Season        *int   `json:"season,omitempty"`
	Episode       *int   `json:"episode,omitempty"`
	Mode          string `json:"mode"`
	State         string `json:"state"`
	Revision      int64  `json:"revision"`
	TargetQuality string `json:"target_quality"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
	CanceledAt    *int64 `json:"canceled_at,omitempty"`
	// Human-readable companions for the same timestamps; text and JSON readers
	// see the same values.
	CreatedAtText  string `json:"created_at_text"`
	UpdatedAtText  string `json:"updated_at_text"`
	CanceledAtText string `json:"canceled_at_text,omitempty"`
}

func intentView(intent registry.LocalSaveIntent) saveIntentJSON {
	return saveIntentJSON{
		ID: intent.ID, TMDBID: intent.TMDBID, MediaType: intent.MediaType,
		Scope: intent.Scope, Season: intent.Season, Episode: intent.Episode,
		Mode: intent.Mode, State: intent.State, Revision: intent.Revision,
		TargetQuality: intent.TargetQuality, CreatedAt: intent.CreatedAt,
		UpdatedAt: intent.UpdatedAt, CanceledAt: intent.CanceledAt,
		CreatedAtText: formatUnix(intent.CreatedAt), UpdatedAtText: formatUnix(intent.UpdatedAt),
		CanceledAtText: formatUnixPtr(intent.CanceledAt),
	}
}
