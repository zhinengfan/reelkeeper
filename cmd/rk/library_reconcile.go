package main

// `rk library reconcile` — the reviewable preview and explicit local repair
// that `rk doctor` (disk only, Available→Stale) and `rk library check`
// (registry only, read-only) deliberately do not provide. Scope, on purpose:
// only episode/file-level facts are corrected; title.state is never written
// (Available→Stale stays doctor's job, Stale has no edge back — a repair never
// pretends to un-stale); user_state/source/unrelated titles are never touched;
// files not provably rk strm are never moved, rewritten or deleted. The rebuild
// half runs through the same auto stack as `rk auto`/backfill with
// exclusive-create (no existing file is ever replaced), and the default dry-run
// opens the registry read-only: no schema migration, no write stack.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// libraryReconcileOptions holds the flags of "rk library reconcile".
type libraryReconcileOptions struct {
	title       string
	mediaRoot   string
	storedRoot  string
	serveURL    string
	sourcesPath string
	apply       bool
	force       bool
	rebuild     bool
}

// newLibraryReconcileCmd builds "rk library reconcile".
func newLibraryReconcileCmd() *cobra.Command {
	opts := &libraryReconcileOptions{}
	cmd := &cobra.Command{
		Use:   "reconcile",
		Args:  cobra.NoArgs,
		Short: "Preview repairs for differences between the registry and disk",
		Long: `Compare the registry with disk. Use --title to restrict repairs to one title.
Path conflicts and mount checks always cover the entire library.

By default, preview new registrations, stale records and episode state resets.
--apply rechecks each action and skips changed files and records. Unknown files
stay untouched. Check the mount before using --force on an apparently empty root.
--apply --rebuild creates only the listed missing .strm files without overwriting.
Set a player-accessible URL via --serve-url, RK_SERVE_URL or playback.serve_url.
Failed rebuilds preserve the evidence needed for retry.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLibraryReconcile(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.title, "title", "", "Restrict repairs to an exact Chinese or English title or positive TMDB ID")
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "",
		"Absolute local media root (defaults to fntv.media_root in sources.yaml)")
	cmd.Flags().StringVar(&opts.storedRoot, "stored-root", "",
		"Map this registry path prefix to --media-root before validation")
	cmd.Flags().StringVar(&opts.serveURL, "serve-url", "", serveURLHelp+". Registry samples are for reference only and are never probed or selected")
	cmd.Flags().StringVar(&opts.sourcesPath, "sources", "",
		"Path to sources.yaml (defaults to --config or the data directory)")
	cmd.Flags().BoolVar(&opts.apply, "apply", false,
		"Apply registry repairs and reset stale episode states")
	cmd.Flags().BoolVar(&opts.force, "force", false,
		"Allow an apparently empty mount without bypassing root identity checks")
	cmd.Flags().BoolVar(&opts.rebuild, "rebuild", false,
		"Rebuild only the listed missing .strm files with --apply (no downloads or overwrites)")
	return cmd
}

// runLibraryReconcile executes one pass and renders it.
func runLibraryReconcile(cmd *cobra.Command, opts *libraryReconcileOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")
	// Same rule as rk status / rk library check: a read-only pass must not
	// create a registry as a side effect. --apply also refuses: there would be
	// nothing to repair in a database that did not exist a second ago.
	if _, statErr := os.Stat(dbPath); statErr != nil {
		return fmt.Errorf("library reconcile: registry %q: %w", dbPath, registryReadError(statErr))
	}

	ctx := cmd.Context()
	sourcesPath := resolveSourcesPath(global, opts.sourcesPath)
	sources, sourcesErr := config.LoadSources(sourcesPath)
	var warnings []string
	if sourcesErr != nil {
		warnings = append(warnings, fmt.Sprintf("sources.yaml unavailable (%v)", sourcesErr))
		sources = &config.Sources{}
	}
	mediaRoot := strings.TrimSpace(opts.mediaRoot)
	if mediaRoot == "" {
		mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
	}
	if mediaRoot == "" {
		return invalidArgument("library reconcile: set --media-root or fntv.media_root in %s", sourcesPath)
	}

	serveURL := resolveServeURL(opts.serveURL, sources.PlaybackSettings())
	if opts.rebuild && opts.apply && !serveURL.Valid {
		return invalidArgument("library reconcile: cannot write with this --serve-url: %s", serveURL.rejection("library reconcile --rebuild")+serveURL.applyHint(ctx, dbPath, mediaRoot, opts.storedRoot))
	}
	var rootGuard *libraryfile.RootGuard
	if opts.apply && opts.rebuild {
		guard, guardErr := libraryfile.NewRootGuard(mediaRoot)
		if guardErr != nil {
			return fmt.Errorf("library reconcile: media_root unavailable: %w", guardErr)
		}
		rootGuard = guard
	}

	ruleEngine, ruleErr := rules.Load(dir)
	if ruleErr != nil {
		warnings = append(warnings,
			fmt.Sprintf("rules.yaml unavailable (%v), continuing without prune rules", ruleErr))
		ruleEngine = nil
	} else {
		warnings = append(warnings, ruleEngine.Warnings()...)
	}

	// Assemble the write stack only for a rebuild. The preview uses a
	// read-only connection.
	var (
		registryStore *store.Store
		err           error
		engine        *lifecycle.Engine
		closeFn       func()
	)
	switch {
	case !opts.apply:
		registryStore, err = store.OpenReadOnly(dbPath)
		if err != nil {
			return fmt.Errorf("library reconcile: %w", err)
		}
		engine = lifecycle.New(registryStore, ruleEngine)
		closeFn = func() { _ = registryStore.Close() }
	case opts.rebuild:
		warnf := func(format string, args ...any) {
			fmt.Fprintf(cmd.ErrOrStderr(), "warn: library reconcile: "+format+"\n", args...)
		}
		stack, err := newAutoStack(global, autoBuildOptions{
			sourcesPath:      opts.sourcesPath,
			mediaRoot:        mediaRoot,
			resolvedServeURL: serveURL,
			exclusiveCreate:  true,
			rootGuard:        rootGuard,
			warnf:            warnf,
		})
		if err != nil {
			return invalidArgument("library reconcile: --rebuild requires readable rules and sources: %w", err)
		}
		registryStore = stack.store
		engine = stack.engine
		closeFn = stack.Close
	default:
		registryStore, err = store.Open(dbPath)
		if err != nil {
			return fmt.Errorf("library reconcile: open registry %q: %w", dbPath, err)
		}
		aux, err := lifecycle.OpenRegistry(dbPath)
		if err != nil {
			registryStore.Close()
			return fmt.Errorf("library reconcile: open artifact store: %w", err)
		}
		engine = lifecycle.New(registryStore, ruleEngine,
			lifecycle.WithUserStates(aux),
			lifecycle.WithArtifacts(aux),
			lifecycle.WithSourceRows(aux),
		)
		closeFn = func() {
			aux.Close()
			registryStore.Close()
		}
	}
	defer closeFn()

	var titleID int64
	if cmd.Flags().Changed("title") {
		title, err := registryStore.ResolveTitle(ctx, opts.title)
		if err != nil {
			return fmt.Errorf("library reconcile: %w", err)
		}
		titleID = title.TMDBID
	}
	report, recErr := engine.ReconcileLibrary(ctx, lifecycle.LibraryRepairOptions{
		TMDBID:     titleID,
		MediaRoot:  mediaRoot,
		StoredRoot: opts.storedRoot,
		ServeURL:   serveURL.Value,
		Apply:      opts.apply,
		Force:      opts.force,
		Rebuild:    opts.rebuild,
		RootGuard:  rootGuard,
	})
	refused := recErr != nil && (errors.Is(recErr, lifecycle.ErrSuspiciousEmptyMediaRoot) ||
		errors.Is(recErr, lifecycle.ErrMediaRootChanged))
	if recErr != nil && !refused {
		return fmt.Errorf("library reconcile: %w", recErr)
	}
	if report == nil {
		if recErr != nil {
			return fmt.Errorf("library reconcile: %w", recErr)
		}
		return errors.New("library reconcile: engine returned no report")
	}
	if opts.rebuild && !opts.apply && !serveURL.Valid {
		warnings = append(warnings, "--apply will fail: "+serveURL.rejection("library reconcile --rebuild")+serveURL.sampleHint(ctx, registryStore, mediaRoot, opts.storedRoot))
	}
	report.Warnings = append(warnings, report.Warnings...)

	var renderErr error
	if global.json {
		renderErr = encodeJSON(cmd.OutOrStdout(), report)
	} else {
		renderErr = renderLibraryRepairReport(cmd, report)
	}
	if renderErr != nil {
		return renderErr
	}
	if recErr != nil {
		return fmt.Errorf("library reconcile: %w", recErr)
	}
	if opts.apply && report.Failed > 0 {
		return fmt.Errorf("library reconcile: %d actions failed. Fix the errors and retry", report.Failed)
	}
	return nil
}

// renderLibraryRepairReport writes the human report. The last block is the
// machine-greppable summary, and "remaining" makes a re-run verifiable.
func renderLibraryRepairReport(cmd *cobra.Command, report *lifecycle.LibraryRepairReport) error {
	out := cmd.OutOrStdout()
	mode := "dry-run"
	if !report.DryRun {
		mode = "apply"
	}
	fmt.Fprintf(out, "library reconcile: media_root=%s mode=%s rebuild=%t\n",
		report.MediaRoot, mode, report.Rebuild)
	if report.TMDBID != 0 {
		fmt.Fprintf(out, "  scope: tmdb=%d\n", report.TMDBID)
	}
	if report.StoredRoot != "" {
		fmt.Fprintf(out, "  stored_root=%s\n", report.StoredRoot)
	}
	if report.ServeURL != "" {
		fmt.Fprintf(out, "  serve_url=%s\n", report.ServeURL)
	}
	fmt.Fprintf(out, "artifact rows: checked=%d ok=%d missing=%d mismatch=%d\n",
		report.Checked, report.OK, report.Missing, report.Mismatch)

	for _, action := range report.Actions {
		fmt.Fprintf(out, "  %-25s tmdb=%s %s artifact=%s %s",
			action.Action, repairTMDB(action.TMDBID), repairEpisode(action.Season, action.Episode),
			repairArtifactID(action.ArtifactID), action.Path)
		if action.Disk != "" {
			fmt.Fprintf(out, " disk=%s", action.Disk)
		}
		if action.Reason != "" {
			fmt.Fprintf(out, "\n      reason: %s", action.Reason)
		}
		if action.Detail != "" {
			state := "planned"
			if action.Applied {
				state = "applied"
			}
			fmt.Fprintf(out, "\n      %s: %s", state, action.Detail)
		}
		fmt.Fprintln(out)
	}
	for _, note := range report.Unmanaged {
		fmt.Fprintf(out, "  left-alone %s", note.Path)
		if note.TMDBID != 0 {
			fmt.Fprintf(out, " tmdb=%d %s", note.TMDBID, repairEpisode(note.Season, note.Episode))
		}
		if note.Referred != "" {
			fmt.Fprintf(out, " referred=%s", note.Referred)
		}
		fmt.Fprintf(out, "\n      %s\n", note.Reason)
	}
	for _, title := range report.Titles {
		fmt.Fprintf(out, "  title %d %s state=%s\n      %s\n",
			title.TMDBID, title.Name, title.State, title.Note)
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: library reconcile: %s\n", warning)
	}
	for _, note := range report.Notes {
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: %s\n", note)
	}

	fmt.Fprintf(out, "summary: registered=%d duplicates=%d dropped=%d episodes_reset=%d "+
		"rebuild_targets=%d rebuilt_episodes=%d titles_rebuilt=%d rebuild_failed=%d "+
		"actions_skipped=%d failed=%d\n",
		report.Registered, report.Duplicates, report.Dropped, report.EpisodesReset,
		report.RebuildTargets, report.RebuiltEpisodes, report.TitlesRebuilt, report.RebuildFailed,
		report.ActionsSkipped, report.Failed)
	if report.DryRun {
		fmt.Fprintln(cmd.ErrOrStderr(), "hint: review the plan before --apply. Add --rebuild to recreate missing .strm files")
	} else {
		fmt.Fprintf(out, "remaining: missing=%d episode_gaps=%d\n",
			report.RemainingMissing, report.RemainingGaps)
	}
	return nil
}

func repairTMDB(tmdbID int64) string {
	if tmdbID == 0 {
		return "-"
	}
	return fmt.Sprintf("%d", tmdbID)
}

func repairArtifactID(id int64) string {
	if id == 0 {
		return "-"
	}
	return fmt.Sprintf("%d", id)
}

func repairEpisode(season, episode int) string {
	if season <= 0 || episode <= 0 {
		return "-"
	}
	return fmt.Sprintf("S%02dE%02d", season, episode)
}
