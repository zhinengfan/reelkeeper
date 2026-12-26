package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// doctorOptions holds the flags of "rk doctor".
type doctorOptions struct {
	mediaRoot  string
	storedRoot string
	apply      bool
	dryRun     bool
	prune      bool
	force      bool
}

// newDoctorCmd builds "rk doctor": the registry ↔ disk
// reconciliation that the incident needed.
func newDoctorCmd() *cobra.Command {
	opts := &doctorOptions{}
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Compare registered artifacts with files on disk",
		Long: `Check for missing files and paths outside the media root. Use --stored-root to map container paths.
With --apply, missing files can move available titles to stale and emit artifact.missing.
If at least three files are checked and none match, check the mount before using --force.
Pruning requires --apply, --prune and lifecycle.prune.enabled. Newly stale titles wait until the next pass.
Files and registrations are preserved. Use rk library reconcile for episode repairs.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "",
		"Absolute media root (default: fntv.media_root)")
	cmd.Flags().StringVar(&opts.storedRoot, "stored-root", "",
		"Map the registered root to --media-root for checks")
	cmd.Flags().BoolVar(&opts.apply, "apply", false,
		"Mark available titles with missing files as stale")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", true,
		"Report without writing. Conflicts with --apply")
	cmd.Flags().BoolVar(&opts.prune, "prune", false,
		"Evaluate pruning for eligible MP4 files (writes require --apply and prune.enabled)")
	cmd.Flags().BoolVar(&opts.force, "force", false,
		"Override the empty mount guard (checked >= 3 and ok = 0)")
	return cmd
}

// runDoctor executes one reconciliation pass and renders it.
func runDoctor(cmd *cobra.Command, opts *doctorOptions) error {
	// Flag semantics: the default is a dry run, --apply is the only way to
	// write, and the two cannot be combined by accident.
	if opts.apply && cmd.Flags().Changed("dry-run") && opts.dryRun {
		return invalidArgument("doctor: --apply and --dry-run are mutually exclusive")
	}
	if !opts.apply && cmd.Flags().Changed("dry-run") && !opts.dryRun {
		return invalidArgument("doctor: --dry-run=false requires --apply")
	}
	apply := opts.apply

	global := globalFlags(cmd)
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")
	if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
		return fmt.Errorf("doctor: registry missing at %s. "+registryHint, dbPath)
	}

	// sources.yaml supplies the default media root.
	// A broken/missing file is only fatal when --media-root cannot replace it.
	sourcesPath := resolveSourcesPath(global, "")
	var sources *config.Sources
	var warnings []string
	if loaded, err := config.LoadSources(sourcesPath); err != nil {
		warnings = append(warnings, fmt.Sprintf("sources.yaml unavailable (%v)", err))
	} else {
		sources = loaded
	}

	mediaRoot := strings.TrimSpace(opts.mediaRoot)
	if mediaRoot == "" && sources != nil {
		mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
	}
	if mediaRoot == "" {
		return invalidArgument("doctor: set --media-root or configure fntv.media_root in %s", sourcesPath)
	}

	var ruleEngine *rules.Engine
	if loaded, err := rules.Load(dir); err != nil {
		warnings = append(warnings,
			fmt.Sprintf("rules.yaml unavailable (%v), pruning disabled", err))
	} else {
		ruleEngine = loaded
	}

	// the verification TTL lives in rules.yaml (verify.ttl_days)
	// next to the L1 switch. A missing/broken document keeps the code default;
	// this command only reads the number, it never verifies anything.
	verifyTTLDays := config.DefaultVerifiedTTLDays
	if loaded, err := config.LoadRules(filepath.Join(dir, rules.RulesFile)); err != nil {
		warnings = append(warnings, fmt.Sprintf(
			"rules.yaml verify unavailable (%v), using TTL %d days", err, verifyTTLDays))
	} else {
		verifyTTLDays = loaded.VerifiedTTLDays()
	}

	registryStore, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("doctor: open registry %q: %w", dbPath, err)
	}
	defer registryStore.Close()

	aux, err := lifecycle.OpenRegistry(dbPath)
	if err != nil {
		return fmt.Errorf("doctor: open artifact store: %w", err)
	}
	defer aux.Close()

	engine := lifecycle.New(registryStore, ruleEngine,
		lifecycle.WithUserStates(aux),
		lifecycle.WithArtifacts(aux),
		lifecycle.WithSourceRows(aux),
	)

	ctx := cmd.Context()
	report, recErr := engine.ReconcileArtifacts(ctx, lifecycle.ReconcileOptions{
		MediaRoot:     mediaRoot,
		StoredRoot:    opts.storedRoot,
		Apply:         apply,
		Force:         opts.force,
		VerifyTTLDays: verifyTTLDays,
	})
	refused := recErr != nil && errors.Is(recErr, lifecycle.ErrSuspiciousEmptyMediaRoot)
	if recErr != nil && !refused {
		return fmt.Errorf("doctor: %w", recErr)
	}
	if report == nil {
		if recErr != nil {
			return fmt.Errorf("doctor: %w", recErr)
		}
		return errors.New("doctor: reconcile returned no report")
	}
	report.Warnings = append(warnings, report.Warnings...)

	// Make the 飞牛 receipt gap visible. No degradation
	// behaviour changes: this only reads env/config and prints.
	base := fntv.BaseFromEnv()
	if base == "" && sources != nil {
		base = sources.FNTv.Base
	}
	settings, err := fntvSettings(dir, sources, base)
	if err != nil {
		report.Warnings = append(report.Warnings, err.Error())
	}
	report.Scan.TokenConfigured = settings.Token != ""
	report.Scan.Note = doctorScanNote(report.Scan)

	if opts.prune {
		report.Prune.Ran = true
		switch {
		case refused:
			report.Prune.Notes = append(report.Prune.Notes,
				"empty mount guard blocked --apply and pruning")
		case !apply:
			report.Prune.Notes = append(report.Prune.Notes,
				"dry-run: pruning skipped, use --apply to write")
		case !report.Prune.Enabled:
			report.Prune.Notes = append(report.Prune.Notes,
				"lifecycle.prune.enabled=false: Stale→Pruned disabled")
		default:
			// Same-run protection: a title this very command moved
			// into Stale must not continue into Pruned in the same pass. Missing
			// artifacts are a warning, not an eviction decision, and Pruned has no
			// outgoing edge. Two phases: re-run --prune after looking.
			freshStale := make(map[int64]string)
			for _, action := range report.Actions {
				if action.Applied && action.To == registry.StateStale {
					freshStale[action.TMDBID] = fmt.Sprintf(
						"doctor moved this title from %s to Stale due to a missing file. Recheck on the next --prune pass",
						action.From)
				}
			}
			watching, pruneErr := engine.PruneReport(ctx)
			if pruneErr != nil {
				return fmt.Errorf("doctor: prune: %w", pruneErr)
			}
			if watching != nil {
				report.Prune.WatchingToStale = len(watching.Marked)
				report.Prune.Steps = append(report.Prune.Steps, watching.Marked...)
				for _, step := range watching.Marked {
					if step.To == registry.StateStale {
						freshStale[step.TMDBID] = "lifecycle.Prune moved this title from Watching to Stale. Recheck on the next --prune pass"
					}
				}
				for _, skip := range watching.Skipped {
					report.Prune.Notes = append(report.Prune.Notes,
						fmt.Sprintf("title %d stayed %s: %s", skip.TMDBID, skip.State, skip.Reason))
				}
			}
			stale, staleErr := engine.PruneStaleWith(ctx, lifecycle.StalePruneOptions{SkipFreshStale: freshStale})
			if staleErr != nil {
				return fmt.Errorf("doctor: prune stale: %w", staleErr)
			}
			if stale != nil {
				report.Prune.StaleToPruned = len(stale.Marked)
				report.Prune.Steps = append(report.Prune.Steps, stale.Marked...)
				if strings.TrimSpace(stale.Note) != "" {
					report.Prune.Notes = append(report.Prune.Notes, stale.Note)
				}
				for _, skip := range stale.Skipped {
					report.Prune.Notes = append(report.Prune.Notes,
						fmt.Sprintf("title %d stayed %s: %s", skip.TMDBID, skip.State, skip.Reason))
				}
			}
			if len(freshStale) > 0 {
				report.Prune.Notes = append(report.Prune.Notes, fmt.Sprintf(
					"deferred pruning for %d newly stale titles. Run --prune --apply again to evaluate Stale→Pruned",
					len(freshStale)))
			}
		}
	}

	var renderErr error
	if global.json {
		renderErr = encodeJSON(cmd.OutOrStdout(), report)
	} else {
		renderErr = renderDoctorReport(cmd, report)
	}
	if renderErr != nil {
		return renderErr
	}
	if recErr != nil {
		return fmt.Errorf("doctor: %w", recErr)
	}
	return nil
}

// doctorScanNote combines the three-state explanation with the token status.
func doctorScanNote(scan lifecycle.ScanVisibility) string {
	base := "artifact.scanned: NULL=unknown / 0=pending / 1=scanned. "
	switch {
	case scan.TokenConfigured:
		return base + "FNTV_TOKEN configured. " +
			"Scan receipts do not update scanned."
	default:
		return base + "FNTV_TOKEN missing. " +
			"Scan status remains unknown (NULL)."
	}
}

// renderDoctorReport writes the human report. The last line is always the
// machine-greppable summary.
func renderDoctorReport(cmd *cobra.Command, report *lifecycle.ReconcileReport) error {
	out := cmd.OutOrStdout()
	mode := "dry-run"
	if !report.DryRun {
		mode = "apply"
	}
	fmt.Fprintf(out, "doctor: media_root=%s", report.MediaRoot)
	if report.StoredRoot != "" {
		fmt.Fprintf(out, " stored_root=%s", report.StoredRoot)
	}
	fmt.Fprintf(out, " mode=%s\n", mode)

	for _, item := range report.Items {
		if item.Verdict == "ok" {
			continue
		}
		fmt.Fprintf(out, "  %-8s artifact=%d tmdb=%s %s", item.Verdict, item.ArtifactID,
			doctorTMDB(item.TMDBID), item.Path)
		if item.Resolved != "" && item.Resolved != item.Path {
			fmt.Fprintf(out, " -> %s", item.Resolved)
		}
		if item.Reason != "" {
			fmt.Fprintf(out, "  (%s)", item.Reason)
		}
		fmt.Fprintln(out)
	}
	for _, action := range report.Actions {
		verb := "would-move"
		if action.Applied {
			verb = "moved"
		}
		fmt.Fprintf(out, "  %s title=%d %s→%s artifact=%d %s\n",
			verb, action.TMDBID, action.From, action.To, action.ArtifactID, action.Path)
	}
	for _, skip := range report.Skipped {
		fmt.Fprintf(out, "  skip     artifact=%d tmdb=%s state=%s %s\n",
			skip.ArtifactID, doctorTMDB(skip.TMDBID), doctorText(skip.State), skip.Reason)
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: doctor: %s\n", warning)
	}

	fmt.Fprintf(out, "scan: null=%d false=%d true=%d %s\n",
		report.Scan.ScannedUnknown, report.Scan.ScannedFalse, report.Scan.ScannedTrue, report.Scan.Note)
	fmt.Fprintf(out, "fntv: token_configured=%t\n",
		report.Scan.TokenConfigured)
	fmt.Fprintf(out, "verify: ttl_days=%d total=%d verified_fresh=%d stale=%d never_verified=%d %s\n",
		report.Verify.TTLDays, report.Verify.Total, report.Verify.VerifiedFresh,
		report.Verify.Stale, report.Verify.NeverVerified, report.Verify.Note)
	// this command only counts; the row that turns the count into
	// verified_at is `rk artifact verify`, so name it instead of leaving the
	// operator with a number and no next step.
	fmt.Fprintln(cmd.ErrOrStderr(), "hint: run rk artifact verify to probe playlists or add --apply to record results")
	fmt.Fprintf(out, "prune: enabled=%t stale_titles=%d ran=%t %s\n",
		report.Prune.Enabled, report.Prune.StaleTitles, report.Prune.Ran, report.Prune.Note)
	if report.Prune.Ran {
		fmt.Fprintf(out, "prune: watching→stale=%d stale→pruned=%d\n",
			report.Prune.WatchingToStale, report.Prune.StaleToPruned)
	}
	for _, note := range report.Prune.Notes {
		fmt.Fprintf(out, "prune: %s\n", note)
	}
	fmt.Fprintln(out)
	if report.Withdrawn > 0 {
		// Keep the historical summary line byte-identical; the
		// withdrawal count is an additional line so a deliberate absence is not
		// read as an accidental deletion.
		fmt.Fprintf(out, "withdrawn=%d (excluded from missing counts and state changes)\n", report.Withdrawn)
	}
	fmt.Fprintf(out, "checked=%d ok=%d missing=%d mismatch=%d\n",
		report.Checked, report.OK, report.Missing, report.Mismatch)
	return nil
}

func doctorTMDB(tmdbID *int64) string {
	if tmdbID == nil || *tmdbID == 0 {
		return "-"
	}
	return fmt.Sprintf("%d", *tmdbID)
}

func doctorText(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}
