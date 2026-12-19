package main

// `rk library capacity` and `rk library cleanup`.
//
// Both commands are read-only by default. Capacity is always read-only; cleanup
// preview uses the read-only registry handle and only `--apply` opens the write
// path. Cleanup never decides what to prune: it deletes registered files of
// titles that are already `Pruned` (decided by `rk doctor --prune --apply` and
// lifecycle.prune rules) and then removes the now-stale registrations.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type libraryCapacityOptions struct {
	mediaRoot  string
	storedRoot string
}

// newLibraryCapacityCmd builds "rk library capacity".
func newLibraryCapacityCmd() *cobra.Command {
	opts := &libraryCapacityOptions{}
	cmd := &cobra.Command{
		Use:   "capacity",
		Short: "Report volume usage, registered files and reclaimable space",
		Long: `Read registry and filesystem usage without changing files.
Volume totals include non-media files. File sizes exclude hidden paths and symlinks.
Missing and mismatched records contribute no bytes. Cleanup keeps unowned files.
Use --json for all groups and sample paths.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLibraryCapacity(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "",
		"Absolute local media root (defaults to fntv.media_root in sources.yaml)")
	cmd.Flags().StringVar(&opts.storedRoot, "stored-root", "",
		"Map this registry path prefix to --media-root before validation")
	return cmd
}

func runLibraryCapacity(cmd *cobra.Command, opts *libraryCapacityOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")
	if _, statErr := os.Stat(dbPath); statErr != nil {
		return fmt.Errorf("library capacity: registry %q: %w", dbPath, registryReadError(statErr))
	}
	mediaRoot, err := resolveCleanupMediaRoot(cmd, global, opts.mediaRoot)
	if err != nil {
		return err
	}
	registryStore, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return fmt.Errorf("library capacity: %w", err)
	}
	defer registryStore.Close()
	engine := lifecycle.New(registryStore, nil)
	report, err := engine.LibraryCapacity(cmd.Context(), lifecycle.LibraryCapacityOptions{
		MediaRoot:  mediaRoot,
		StoredRoot: opts.storedRoot,
	})
	if err != nil {
		return fmt.Errorf("library capacity: %w", err)
	}
	if global.json {
		return encodeJSON(cmd.OutOrStdout(), report)
	}
	return renderLibraryCapacity(cmd.OutOrStdout(), cmd, report)
}

func renderLibraryCapacity(out io.Writer, cmd *cobra.Command, report *lifecycle.LibraryCapacityReport) error {
	fmt.Fprintf(out, "capacity: media_root=%s\n", report.MediaRoot)
	if report.StoredRoot != "" {
		fmt.Fprintf(out, "  stored_root=%s\n", report.StoredRoot)
	}
	if report.FileSystem.Err != "" {
		fmt.Fprintf(out, "  filesystem: unavailable (%s)\n", report.FileSystem.Err)
	} else {
		fmt.Fprintf(out, "  filesystem: total=%s free=%s used=%s (whole volume)\n",
			humanBytes(report.FileSystem.TotalBytes), humanBytes(report.FileSystem.FreeBytes),
			humanBytes(report.FileSystem.UsedBytes))
	}
	fmt.Fprintf(out, "  registry rows: %d\n", report.RegistryRows)
	fmt.Fprintf(out, "  present: files=%d bytes=%s\n", report.Present.Files, humanBytes(report.Present.Bytes))
	fmt.Fprintf(out, "  missing: %d  mismatch: %d", report.Missing.Files, report.Mismatch.Files)
	if report.Withdrawn.Files > 0 {
		fmt.Fprintf(out, "  withdrawn: %d (expected absences)", report.Withdrawn.Files)
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "  media_tree: files=%d bytes=%s (present + unowned)\n",
		report.MediaTree.Files, humanBytes(report.MediaTree.Bytes))
	fmt.Fprintf(out, "  unowned: files=%d bytes=%s (protected)  symlinks=%d\n",
		report.Unowned.Files, humanBytes(report.Unowned.Bytes), report.Symlinks)
	fmt.Fprintf(out, "  reclaimable_pruned: files=%d bytes=%s\n",
		report.ReclaimablePruned.Files, humanBytes(report.ReclaimablePruned.Bytes))
	fmt.Fprintf(out, "  protected_pruned: files=%d bytes=%s (kept by cleanup)\n",
		report.ProtectedPruned.Files, humanBytes(report.ProtectedPruned.Bytes))
	if len(report.ProtectedPrunedByReason) > 0 {
		keys := sortedBucketKeys(report.ProtectedPrunedByReason)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			bucket := report.ProtectedPrunedByReason[key]
			parts = append(parts, fmt.Sprintf("%s=%s/%d", key, humanBytes(bucket.Bytes), bucket.Files))
		}
		fmt.Fprintf(out, "  protected_pruned_by_reason: %s\n", strings.Join(parts, " "))
	}
	if len(report.ManagedByKind) > 0 {
		keys := sortedBucketKeys(report.ManagedByKind)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			bucket := report.ManagedByKind[key]
			parts = append(parts, fmt.Sprintf("%s=%s/%d", key, humanBytes(bucket.Bytes), bucket.Files))
		}
		fmt.Fprintf(out, "  by_kind: %s\n", strings.Join(parts, " "))
	}
	if len(report.ManagedByTitleState) > 0 {
		keys := sortedBucketKeys(report.ManagedByTitleState)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			bucket := report.ManagedByTitleState[key]
			parts = append(parts, fmt.Sprintf("%s=%s/%d", key, humanBytes(bucket.Bytes), bucket.Files))
		}
		fmt.Fprintf(out, "  by_state: %s\n", strings.Join(parts, " "))
	}
	for _, sample := range report.UnownedSamples {
		fmt.Fprintf(out, "  unowned-sample: %s (%s)\n", sample.Path, humanBytes(sample.Bytes))
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: library capacity: %s\n", warning)
	}
	for _, note := range report.Notes {
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: %s\n", note)
	}
	return nil
}

type libraryCleanupOptions struct {
	mediaRoot  string
	storedRoot string
	apply      bool
	force      bool
	plan       string
	planOut    string
}

// newLibraryCleanupCmd builds "rk library cleanup".
func newLibraryCleanupCmd() *cobra.Command {
	opts := &libraryCleanupOptions{}
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Preview cleanup of registered files for Pruned titles",
		Long: `Only clean up titles already marked Pruned. Preview with --plan-out <file>.
Review paths, sizes and reasons before running --apply --plan <file>.

Cleanup deletes approved trusted .strm files, removes stale records and resets
materialized episodes with no remaining artifacts. It preserves external files,
MP4s, active save requests, favorites, progress, sources and title states.
It rechecks save requests and file identity before writing. A record-only action
cannot delete a reappearing file. Retry an interrupted run with the same plan.
If all files are missing, check the mount before using --force.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLibraryCleanup(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "",
		"Absolute local media root (defaults to fntv.media_root in sources.yaml)")
	cmd.Flags().StringVar(&opts.storedRoot, "stored-root", "",
		"Map this registry path prefix to --media-root before validation")
	cmd.Flags().BoolVar(&opts.apply, "apply", false,
		"Apply the approved plan to Pruned titles")
	cmd.Flags().BoolVar(&opts.force, "force", false,
		"Allow all files to be missing without bypassing root or file checks")
	cmd.Flags().StringVar(&opts.planOut, "plan-out", "",
		"Save a new plan during preview, refusing existing paths")
	cmd.Flags().StringVar(&opts.plan, "plan", "",
		"Saved plan from --plan-out (required for --apply)")
	return cmd
}

func runLibraryCleanup(cmd *cobra.Command, opts *libraryCleanupOptions) error {
	if opts.planOut != "" && opts.apply {
		return invalidArgument("library cleanup: --plan-out is for previews only. Use --apply --plan <file>")
	}
	if opts.apply && strings.TrimSpace(opts.plan) == "" {
		return invalidArgument("library cleanup: --apply requires --plan <file>. Preview with --plan-out first")
	}
	if !opts.apply && strings.TrimSpace(opts.plan) != "" {
		return invalidArgument("library cleanup: --plan requires --apply")
	}
	var cleanupPlan *lifecycle.CleanupPlan
	if opts.plan != "" {
		raw, readErr := os.ReadFile(opts.plan)
		if readErr != nil {
			return invalidArgument("library cleanup: read plan %q: %w", opts.plan, readErr)
		}
		var loaded lifecycle.CleanupPlan
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return invalidArgument("library cleanup: parse plan %q: %w", opts.plan, err)
		}
		cleanupPlan = &loaded
	}
	global := globalFlags(cmd)
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")
	if _, statErr := os.Stat(dbPath); statErr != nil {
		return fmt.Errorf("library cleanup: registry %q: %w", dbPath, registryReadError(statErr))
	}
	mediaRoot, err := resolveCleanupMediaRoot(cmd, global, opts.mediaRoot)
	if err != nil {
		return err
	}
	var registryStore *store.Store
	if opts.apply {
		registryStore, err = store.Open(dbPath)
	} else {
		registryStore, err = store.OpenReadOnly(dbPath)
	}
	if err != nil {
		return fmt.Errorf("library cleanup: %w", err)
	}
	defer registryStore.Close()
	engine := lifecycle.New(registryStore, nil)
	report, recErr := engine.CleanupLibrary(cmd.Context(), lifecycle.LibraryCleanupOptions{
		MediaRoot:  mediaRoot,
		StoredRoot: opts.storedRoot,
		Apply:      opts.apply,
		Force:      opts.force,
		Plan:       cleanupPlan,
	})
	refused := recErr != nil && (errors.Is(recErr, lifecycle.ErrSuspiciousEmptyMediaRoot) ||
		errors.Is(recErr, lifecycle.ErrMediaRootChanged))
	if recErr != nil && !refused {
		return fmt.Errorf("library cleanup: %w", recErr)
	}
	if report == nil {
		if recErr != nil {
			return fmt.Errorf("library cleanup: %w", recErr)
		}
		return errors.New("library cleanup: engine returned no report")
	}
	if opts.planOut != "" {
		if report.Plan == nil {
			return fmt.Errorf("library cleanup: no plan to save")
		}
		encoded, err := json.MarshalIndent(report.Plan, "", "  ")
		if err != nil {
			return fmt.Errorf("library cleanup: encode plan: %w", err)
		}
		// Never truncate an existing file: a mistyped path can point at the
		// registry or at a library file. CreateFileExclusive refuses anything
		// already at the path (including a symlink) instead of overwriting it.
		if err := libraryfile.CreateFileExclusive(opts.planOut, append(encoded, '\n')); err != nil {
			return fmt.Errorf("library cleanup: cannot save plan (choose a new path): %w", err)
		}
	}
	var renderErr error
	if global.json {
		renderErr = encodeJSON(cmd.OutOrStdout(), report)
	} else {
		renderErr = renderLibraryCleanup(cmd, report)
	}
	if renderErr != nil {
		return renderErr
	}
	if recErr != nil {
		return fmt.Errorf("library cleanup: %w", recErr)
	}
	if opts.apply && report.Failed > 0 {
		return fmt.Errorf("library cleanup: %d actions failed. Check permissions and mounts before retrying", report.Failed)
	}
	return nil
}

func renderLibraryCleanup(cmd *cobra.Command, report *lifecycle.LibraryCleanupReport) error {
	out := cmd.OutOrStdout()
	mode := "dry-run"
	if !report.DryRun {
		mode = "apply"
	}
	fmt.Fprintf(out, "library cleanup: media_root=%s mode=%s\n", report.MediaRoot, mode)
	if report.StoredRoot != "" {
		fmt.Fprintf(out, "  stored_root=%s\n", report.StoredRoot)
	}
	fmt.Fprintf(out, "  pruned_titles=%d candidate_files=%d candidate_bytes=%s row_only=%d\n",
		report.PrunedTitles, report.CandidateFiles, humanBytes(report.CandidateBytes), report.RowOnly)
	if report.PlanBound {
		fmt.Fprintf(out, "  plan_bound=true plan_entries=%d plan_resets=%d skipped_off_plan=%d plan_resets_skipped=%d\n",
			report.PlanEntries, report.PlanResets, report.SkippedOffPlan, report.PlanResetsSkipped)
	}
	fmt.Fprintf(out, "  protected unowned: files=%d bytes=%s symlinks=%d\n",
		report.UnownedFiles, humanBytes(report.UnownedBytes), report.Symlinks)

	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "  action\ttmdb\tS/E\tkind\tsize\tpath")
	for _, action := range report.Actions {
		fmt.Fprintf(writer, "  %s\t%s\t%s\t%s\t%s\t%s\n",
			action.Action, capacityTMDB(action.TMDBID), capacityEpisode(action.Season, action.Episode),
			orUnknown(action.Kind), humanBytes(action.SizeBytes), action.Path)
		if action.Reason != "" {
			fmt.Fprintf(writer, "      reason: %s\n", action.Reason)
		}
		if action.Detail != "" {
			state := "planned"
			if action.Applied {
				state = "applied"
			}
			fmt.Fprintf(writer, "      %s: %s\n", state, action.Detail)
		}
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	for _, sample := range report.ProtectedSamples {
		fmt.Fprintf(out, "  left-alone %s (%s): %s\n", sample.Path, humanBytes(sample.Bytes), sample.Reason)
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: library cleanup: %s\n", warning)
	}
	for _, note := range report.Notes {
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: %s\n", note)
	}
	fmt.Fprintf(out, "summary: deleted_files=%d deleted_bytes=%s removed_rows=%d episodes_reset=%d "+
		"actions_skipped=%d failed=%d\n",
		report.DeletedFiles, humanBytes(report.DeletedBytes), report.RemovedRows,
		report.EpisodesReset, report.ActionsSkipped, report.Failed)
	if report.DryRun {
		fmt.Fprintln(cmd.ErrOrStderr(), "hint: preview with --plan-out <file>, then run --apply --plan <file>")
	} else {
		fmt.Fprintf(out, "remaining: pruned_files=%d pruned_rows=%d episode_gaps=%d\n",
			report.RemainingFiles, report.RemainingRows, report.RemainingGaps)
	}
	return nil
}

func resolveCleanupMediaRoot(cmd *cobra.Command, global *globalOptions, explicit string) (string, error) {
	sourcesPath := resolveSourcesPath(global, "")
	mediaRoot := strings.TrimSpace(explicit)
	if mediaRoot == "" {
		sources, err := config.LoadSources(sourcesPath)
		if err == nil {
			mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
		}
	}
	if mediaRoot == "" {
		return "", invalidArgument("set --media-root or fntv.media_root in %s", sourcesPath)
	}
	if !filepath.IsAbs(mediaRoot) {
		return "", invalidArgument("--media-root %q must be absolute", mediaRoot)
	}
	return filepath.Clean(mediaRoot), nil
}

func sortedBucketKeys(buckets map[string]lifecycle.CapacityBucket) []string {
	keys := make([]string, 0, len(buckets))
	for key := range buckets {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

func capacityTMDB(tmdbID int64) string {
	if tmdbID == 0 {
		return "-"
	}
	return fmt.Sprintf("%d", tmdbID)
}

func capacityEpisode(season, episode int) string {
	if season <= 0 || episode <= 0 {
		return "-"
	}
	return fmt.Sprintf("S%02dE%02d", season, episode)
}

func orUnknown(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}
