package main

// the command surface of the re-verification, plus the write half
// (artifact.verified_at on success, artifact.verify_failed on failure).
//
// The classification and probing live in artifact_verify.go; this file owns the
// flags, the wiring (registry, sources.yaml, rules.yaml), the only writes, and
// the rendering. Keeping them apart is what lets the write half be tested for
// "dry run changed nothing" without also testing HTTP.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// defaultArtifactVerifyTimeout bounds one probe. Production /hls TTFB was
// measured at ~1.7s; 10s leaves room for a slow CMS without letting
// one dead address hold a pass for the 30s upstream timeout.
const defaultArtifactVerifyTimeout = 10 * time.Second

// artifactVerifyOptions holds the flags of "rk artifact verify".
type artifactVerifyOptions struct {
	verbose     bool
	mediaRoot   string
	storedRoot  string
	kind        string
	title       string
	season      int
	episodes    string
	limit       int
	apply       bool
	dryRun      bool
	concurrency int
	timeout     time.Duration
	// depth is how deep each row is checked: manifest (default) or
	// first-segment (also fetch and judge the playlist's first segment).
	depth string
	// budget bounds the whole pass; rows not started when it elapses are skipped
	// (not failed). 0 = unlimited.
	budget time.Duration
	// order selects the row order: "due" (default) walks the least recently
	// verified rows first so a bounded spot check covers the library across runs;
	// "id" is the historical order.
	order string
	// after resumes a walk after the previous pass's reported cursor (an artifact
	// id). Without it a permanently failing never-verified row would be examined by
	// every bounded pass and the rest of the library would never be reached.
	after string
}

// newArtifactProbeClient builds the HTTP client used for one probe pass.
//
// It is a variable so tests can route every request to an httptest server:
// httptest only listens on loopback and the loopback failure class must stay a
// real verdict (no production flag may bypass it), so the redirect belongs in
// the dialer a test installs, not in the command's flags.
var newArtifactProbeClient = func(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout}
}

// newArtifactCmd builds "rk artifact", the parent of the maintenance commands.
func newArtifactCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "artifact",
		Short: "Check registered media files",
		Long:  "Use rk artifact verify to probe HLS playlists from registered STRM files.",
	}
	cmd.AddCommand(newArtifactVerifyCmd())
	return cmd
}

// newArtifactVerifyCmd builds "rk artifact verify".
func newArtifactVerifyCmd() *cobra.Command {
	opts := &artifactVerifyOptions{}
	cmd := &cobra.Command{
		Use:   "verify",
		Args:  cobra.NoArgs,
		Short: "Probe registered STRM playlists without writing by default",
		Long: `Probe the URL in each STRM file. A manifest probe checks the playlist only.
A first-segment probe also samples media bytes. Neither checks full playback.

Use --apply to update verified_at on success and record artifact.verify_failed on failure.
Skipped files (including MP4) do not count toward verified_pct. A completed run
can exit successfully with failed probes. Use --json for all results and coverage.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runArtifactVerify(cmd, opts)
		},
	}

	cmd.Flags().BoolVarP(&opts.verbose, "verbose", "v", false, "Show every artifact and probe settings")
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "", "Absolute local media root (default: fntv.media_root)")
	cmd.Flags().StringVar(&opts.storedRoot, "stored-root", "", "Map this registered root to --media-root without changing registrations")
	cmd.Flags().StringVar(&opts.kind, "kind", "",
		"Filter by kind (strm or mp4). MP4 files are skipped")
	cmd.Flags().StringVar(&opts.title, "title", "",
		"Exact title or positive TMDB ID (0 selects all)")
	cmd.Flags().IntVar(&opts.season, "season", 0, "Registered season for --title (default 1 with --episodes)")
	cmd.Flags().StringVar(&opts.episodes, "episodes", "", "Registered episodes for --title, e.g. 2,4,8-12")
	cmd.Flags().IntVar(&opts.limit, "limit", 0,
		"Maximum artifacts to check (0 for all)")
	cmd.Flags().BoolVar(&opts.apply, "apply", false,
		"Record verified_at on success and artifact.verify_failed on failure")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", true,
		"Report without writing. Conflicts with --apply")
	cmd.Flags().IntVar(&opts.concurrency, "concurrency", 0,
		"Concurrent probes (0 uses rules.yaml verify.concurrency, default 4)")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", defaultArtifactVerifyTimeout,
		"Timeout per attempt (one retry on HTTP 5xx or timeout)")
	cmd.Flags().StringVar(&opts.depth, "depth", string(play.VerifyManifest),
		"manifest (playlist only) or "+
			"first-segment (also sample the first segment)")
	cmd.Flags().DurationVar(&opts.budget, "budget", 0,
		"Time limit for this pass (0 for unlimited). Skip remaining rows on expiry")
	cmd.Flags().StringVar(&opts.order, "order", "due",
		"due (unverified or oldest first) or "+
			"id (ascending, resumable)")
	cmd.Flags().StringVar(&opts.after, "after", "",
		"Resume --order id from coverage.next in the previous JSON report. "+
			"Omit after coverage.cycle_complete=true")
	return cmd
}

// artifactVerifyFailedPayload is the artifact.verify_failed JSON body. The
// failure class plus path/site are what makes the row actionable; verified_at
// is deliberately absent because a failure never changes it.
type artifactVerifyFailedPayload struct {
	ArtifactID int64  `json:"artifact_id"`
	TMDBID     *int64 `json:"tmdb_id,omitempty"`
	Path       string `json:"path"`
	Kind       string `json:"kind,omitempty"`
	EP         int    `json:"ep,omitempty"`
	URL        string `json:"url,omitempty"`
	Failure    string `json:"failure"`
	Status     int    `json:"status,omitempty"`
	Detail     string `json:"detail,omitempty"`
	// PreviousVerifiedAt tells a source that never played apart from one that
	// used to play; the artifact row keeps the old value either way.
	PreviousVerifiedAt *int64 `json:"previous_verified_at,omitempty"`
}

// runArtifactVerify executes one re-verification pass.
func runArtifactVerify(cmd *cobra.Command, opts *artifactVerifyOptions) error {
	// Same flag contract as `rk doctor`: the default is a dry run, --apply is
	// the only way to write, and the two cannot be combined by accident.
	if opts.apply && cmd.Flags().Changed("dry-run") && opts.dryRun {
		return invalidArgument("artifact verify: --apply and --dry-run are mutually exclusive")
	}
	if !opts.apply && cmd.Flags().Changed("dry-run") && !opts.dryRun {
		return invalidArgument("artifact verify: --dry-run=false requires --apply")
	}
	if opts.timeout <= 0 {
		return invalidArgument("artifact verify: --timeout must be > 0 (got %s)", opts.timeout)
	}
	if opts.concurrency < 0 {
		return invalidArgument("artifact verify: --concurrency must be >= 0 (got %d)", opts.concurrency)
	}
	if opts.limit < 0 {
		return invalidArgument("artifact verify: --limit must be >= 0 (got %d)", opts.limit)
	}
	if opts.budget < 0 {
		return invalidArgument("artifact verify: --budget must be >= 0 (got %s)", opts.budget)
	}
	depth, err := play.ParseVerifyDepth(opts.depth)
	if err != nil {
		return invalidArgument("artifact verify: invalid --depth %q (expected manifest or first-segment)", opts.depth)
	}
	order, err := artifactVerifyOrder(opts.order)
	if err != nil {
		return invalidArgument("artifact verify: %w", err)
	}
	filter := store.ArtifactFilter{Kind: strings.TrimSpace(opts.kind), Order: order, Limit: opts.limit}
	if cmd.Flags().Changed("season") || cmd.Flags().Changed("episodes") {
		if strings.TrimSpace(opts.title) == "" || strings.TrimSpace(opts.title) == "0" {
			return invalidArgument("artifact verify: --season and --episodes require a single --title")
		}
		filter.Season = 1
		if cmd.Flags().Changed("season") {
			if opts.season < 1 {
				return invalidArgument("artifact verify: --season must be positive")
			}
			filter.Season = opts.season
		}
	}
	if cmd.Flags().Changed("episodes") {
		for _, part := range strings.Split(opts.episodes, ",") {
			left, right, span := strings.Cut(part, "-")
			first, err := parseEpisodeBound(strings.TrimSpace(left), 0)
			if err != nil || first < 1 {
				return invalidArgument("artifact verify: invalid --episodes value %q", part)
			}
			last := first
			if span {
				last, err = parseEpisodeBound(strings.TrimSpace(right), 0)
				if err != nil || last < first {
					return invalidArgument("artifact verify: invalid --episodes range %q", part)
				}
			}
			filter.Episodes = append(filter.Episodes, store.EpisodeRange{First: first, Last: last})
		}
	}
	apply := opts.apply

	global := globalFlags(cmd)
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")
	if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
		return fmt.Errorf("artifact verify: registry missing at %s. "+registryHint, dbPath)
	}

	// sources.yaml supplies the configured sampling limit (playback.sample_bytes).
	sourcesPath := resolveSourcesPath(global, "")
	sources, err := config.LoadSources(sourcesPath)
	if err != nil {
		return invalidArgument("artifact verify: read sources.yaml: %w", err)
	}
	mediaRoot := strings.TrimSpace(opts.mediaRoot)
	if mediaRoot == "" && !cmd.Flags().Changed("media-root") {
		mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
	}
	if cmd.Flags().Changed("stored-root") && opts.storedRoot == "" {
		return invalidArgument("--stored-root cannot be empty")
	}
	files, err := newArtifactFiles(mediaRoot, opts.storedRoot)
	if err != nil {
		return fmt.Errorf("artifact verify: %w", err)
	}
	var warnings []string

	// rules.yaml carries the two numbers this pass shares with the materializer:
	// verify.ttl_days (the doctor criterion) and verify.concurrency (the same budget
	// the write-time L1 uses). A broken file keeps the code defaults.
	verifyTTLDays := config.DefaultVerifiedTTLDays
	concurrency := opts.concurrency
	if loaded, err := config.LoadRules(filepath.Join(dir, rules.RulesFile)); err != nil {
		warnings = append(warnings, fmt.Sprintf(
			"rules.yaml verify unavailable (%v), using TTL %d days and concurrency %d",
			err, verifyTTLDays, config.DefaultVerifyConcurrency))
	} else {
		verifyTTLDays = loaded.VerifiedTTLDays()
		if concurrency <= 0 {
			concurrency = loaded.VerifyConcurrency()
		}
	}
	if concurrency <= 0 {
		concurrency = config.DefaultVerifyConcurrency
	}

	// Dry-run is a preview: it must not migrate the registry nor create one. The
	// read-only open refuses a missing file and an older schema explicitly,
	// so a preview can never silently upgrade the database it is describing.
	// --apply is the only path that opens the writable handle.
	var registryStore *store.Store
	if apply {
		registryStore, err = store.Open(dbPath)
		if err != nil {
			return fmt.Errorf("artifact verify: open registry %q: %w", dbPath, err)
		}
	} else {
		registryStore, err = store.OpenReadOnly(dbPath)
		if err != nil {
			return fmt.Errorf("artifact verify: cannot open registry read-only (dry-run does not create or migrate it, "+
				"upgrade older databases first): %w", err)
		}
	}
	defer registryStore.Close()

	ctx := cmd.Context()
	var titleID int64
	if cmd.Flags().Changed("title") && opts.title != "0" {
		titleID, err = registryStore.ResolveArtifactTitleID(ctx, opts.title)
		if err != nil {
			return fmt.Errorf("artifact verify: %w", err)
		}
	}
	if strings.TrimSpace(opts.after) != "" && order != store.ArtifactOrderID {
		// Due is a single-round priority view whose ORDER BY is not an id order; a
		// cursor over it would starve every row below the first examined id. Refuse
		// instead of silently ignoring the flag.
		return invalidArgument("artifact verify: --after requires --order id" +
			" (due has no resume cursor)")
	}
	cursor, err := artifactVerifyParseCursor(opts.after)
	if err != nil {
		return invalidArgument("artifact verify: %w", err)
	}
	filter.TMDBID, filter.AfterID = titleID, cursor
	artifacts, err := registryStore.ListArtifactsFiltered(ctx, filter)
	if err != nil {
		return fmt.Errorf("artifact verify: %w", err)
	}
	// Candidates is the size of the *filtered* table before --limit, so coverage
	// can say "20 of 764 this pass" instead of only "20".
	candidates := len(artifacts)
	if opts.limit > 0 {
		filter.Limit = 0
		all, countErr := registryStore.ListArtifactsFiltered(ctx, filter)
		if countErr != nil {
			warnings = append(warnings, fmt.Sprintf("cannot count candidates (%v), coverage.candidates counts this pass only", countErr))
		} else {
			candidates = len(all)
		}
	}

	probeServer := play.NewServer(nil)
	probeServer.Client = newArtifactProbeClient(opts.timeout)
	// The sample budget is the playback one (sources.yaml playback.sample_bytes):
	// first-segment verification must read the same amount the play-time probe
	// reads, or the two verdicts would disagree about the same segment.
	sampleBytes := sources.Playback.SampleBytes
	if sampleBytes <= 0 {
		sampleBytes = config.DefaultPlaybackSampleBytes
	}
	verifier := &artifactVerifier{
		files: files,
		probe: func(ctx context.Context, target string) (play.PlaylistCheck, error) {
			return probeServer.VerifyURL(ctx, target, depth, sampleBytes)
		},
		depth:       depth,
		now:         time.Now,
		concurrency: concurrency,
		timeout:     opts.timeout,
	}

	started := time.Now()
	if opts.budget > 0 {
		verifier.deadline = started.Add(opts.budget)
	}
	items := verifier.verify(ctx, artifacts)
	elapsed := time.Since(started)
	// verify() preserves input order, so row i belongs to items[i]. Carrying the
	// previous verified_at here means the failure event can say "this used to
	// play" without a second query.
	for i := range items {
		if i < len(artifacts) {
			items[i].PreviousVerifiedAt = artifacts[i].VerifiedAt
		}
	}

	now := verifier.now()
	report := &artifactVerifyReport{
		DryRun:      !apply,
		Kind:        strings.TrimSpace(opts.kind),
		TitleID:     titleID,
		Limit:       opts.limit,
		Concurrency: concurrency,
		TimeoutMS:   opts.timeout.Milliseconds(),
		TTLDays:     verifyTTLDays,
		Total:       len(items),
		ElapsedMS:   elapsed.Milliseconds(),
		Items:       items,
		Warnings:    warnings,
		Note: "verified and failed count this pass. stale and never_verified refer to the initial state. " +
			"stale_after projects freshness after writes. " +
			"verified_pct = verified/(total-skipped)*100.",
	}
	if len(items) == 0 {
		report.Warnings = append(report.Warnings,
			"no matching artifacts (check --kind, --title, --season, --episodes and --after)")
	}
	// A proof belongs to the address that was probed. Before counting and writing,
	// re-read every file that is about to be recorded as verified: if it was
	// rewritten (another work, another episode, another host) or removed between the
	// probe and now, the row keeps its previous evidence and is reported. Comparing
	// the exact target line matters — a redacted form would call every /hls URL
	// equal.
	if apply {
		for i := range items {
			item := &items[i]
			if !item.Verified {
				continue
			}
			changed, detail := verifier.files.contentChangedSince(item)
			if changed {
				item.ContentChanged = true
				*item = artifactVerifyFail(*item, artifactVerifyContentChanged, detail)
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"artifact %d changed after the probe (%s), verified_at unchanged",
					item.ArtifactID, detail))
				continue
			}
			applied, markErr := registryStore.MarkArtifactVerifiedChecked(ctx, artifacts[i], now)
			switch {
			case markErr != nil:
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"artifact %d passed but writing verified_at failed: %v", item.ArtifactID, markErr))
			case !applied:
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"artifact %d registration changed during verification, verified_at unchanged", item.ArtifactID))
			default:
				item.Applied = true
				report.verifiedWrites++
			}
		}
	}

	report.Depth = string(depth)
	report.Coverage = artifactVerifyCoverage{
		Order:      artifactVerifyOrderLabel(order),
		Candidates: candidates,
		BudgetMS:   opts.budget.Milliseconds(),
	}
	for i := range items {
		item := &items[i]
		switch item.Entry {
		case artifactEntryStable:
			report.Entries.Stable++
		default:
			if !item.Skipped {
				report.Entries.Other++
			}
		}
		switch {
		case item.Skipped:
			report.Skipped++
			switch item.SkipReason {
			case artifactSkipBudget:
				report.Skips.Budget++
				report.Coverage.BudgetHit = true
			case artifactSkipCanceled:
				report.Skips.Canceled++
				report.Coverage.Canceled = true
			case artifactSkipManifestOnly:
				report.Skips.ManifestOnly++
			case artifactSkipIdentityUnverified:
				report.Skips.IdentityUnverified++
			default:
				report.Skips.Kind++
			}
		case item.Verified:
			report.Verified++
			report.Coverage.Examined++
		default:
			report.Failed++
			report.Coverage.Examined++
			report.Failures.add(item.Failure)
		}
		if i < len(artifacts) {
			report.Coverage.NeverVerified, report.Coverage.OldestVerifiedAt, report.Coverage.NewestVerifiedAt =
				artifactVerifyObservedWindow(artifacts[i], report.Coverage.NeverVerified,
					report.Coverage.OldestVerifiedAt, report.Coverage.NewestVerifiedAt)
		}
	}
	report.Coverage.CycleComplete, report.Coverage.Next =
		artifactVerifyNextCursor(order, artifacts, items, opts.limit)
	report.Coverage.CursorMode = "none"
	if order == store.ArtifactOrderID {
		report.Coverage.CursorMode = "id"
	} else if opts.limit > 0 {
		report.Warnings = append(report.Warnings,
			"order=due has no resume cursor. Use --order id and --after with coverage.next")
	}
	if denominator := report.Total - report.Skipped; denominator > 0 {
		report.VerifiedPct = float64(report.Verified) * 100 / float64(denominator)
	}
	report.Stale, report.NeverVerified, report.StaleAfter =
		artifactVerifyTTLCounts(artifacts, items, verifyTTLDays, now.Unix())

	// The only writes of this command. Neither branch can delete a file, change
	// artifact.path or move a title state.
	if apply {
		for i := range items {
			item := &items[i]
			if item.Skipped || item.Verified {
				// Only a failure verdict writes a verify_failed event.
				continue
			}
			if err := registryStore.AppendEvent(ctx, events.TopicArtifactVerifyFailed,
				artifactVerifyFailedPayload{
					ArtifactID:         item.ArtifactID,
					TMDBID:             item.TMDBID,
					Path:               item.Path,
					Kind:               item.Kind,
					EP:                 item.EP,
					URL:                item.URL,
					Failure:            item.Failure,
					Status:             item.Status,
					Detail:             item.Detail,
					PreviousVerifiedAt: item.PreviousVerifiedAt,
				}); err != nil {
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"artifact %d: cannot record failure event (%s): %v", item.ArtifactID, item.Failure, err))
			} else {
				report.failureEvents++
			}
		}
	}

	if global.json {
		if err := encodeJSON(cmd.OutOrStdout(), report); err != nil {
			return err
		}
		return nil
	}
	if err := renderArtifactVerifyReport(cmd, report, opts.verbose); err != nil {
		return err
	}
	if apply && (report.verifiedWrites < report.Verified || report.failureEvents < report.Failed) {
		return reportedError{fmt.Errorf("artifact verify: some results were not recorded")}
	}
	return nil
}

// renderArtifactVerifyReport writes the human report. The last line is always
// the machine-greppable summary.
func renderArtifactVerifyReport(cmd *cobra.Command, report *artifactVerifyReport, verbose bool) error {
	out := cmd.OutOrStdout()
	scope := "playlist only"
	if report.Depth == string(play.VerifyFirstSegment) {
		scope = "playlist and first segment sample"
	}
	fmt.Fprintf(out, "depth=%s (%s, probe only, no full playback check)\n", report.Depth, scope)
	mode := "dry-run"
	if report.DryRun {
		fmt.Fprintln(out, "dry-run: nothing written (use --apply to record results)")
	} else {
		mode = "apply"
		fmt.Fprintf(out, "applied: verified_at writes=%d, artifact.verify_failed events=%d\n", report.verifiedWrites, report.failureEvents)
	}
	if verbose {
		budgetText := "none"
		if report.Coverage.BudgetMS > 0 {
			budgetText = (time.Duration(report.Coverage.BudgetMS) * time.Millisecond).String()
		}
		fmt.Fprintf(out, "artifact verify: mode=%s kind=%s title=%d limit=%d concurrency=%d timeout=%s ttl_days=%d depth=%s order=%s budget=%s\n",
			mode, doctorText(report.Kind), report.TitleID, report.Limit, report.Concurrency,
			time.Duration(report.TimeoutMS)*time.Millisecond, report.TTLDays,
			report.Depth, report.Coverage.Order, budgetText)
	}

	for _, item := range report.Items {
		if item.Verified && !verbose && (report.DryRun || item.Applied) {
			continue
		}
		verdict := "verified"
		switch {
		case item.Skipped:
			verdict = "skipped"
		case !item.Verified:
			verdict = "failed"
		}
		fmt.Fprintf(out, "  %-8s artifact=%d tmdb=%s", verdict, item.ArtifactID, doctorTMDB(item.TMDBID))
		if item.registeredSeason > 0 && item.registeredEpisode > 0 {
			fmt.Fprintf(out, " S%02dE%02d", item.registeredSeason, item.registeredEpisode)
		}
		if verbose && item.Entry != "" {
			fmt.Fprintf(out, " entry=%s", item.Entry)
		}
		if item.Skipped && item.SkipReason != "" {
			fmt.Fprintf(out, " skip=%s", item.SkipReason)
		}
		if item.Failure != "" {
			fmt.Fprintf(out, " class=%s", item.Failure)
		}
		if verbose && item.Depth != "" {
			fmt.Fprintf(out, " depth=%s", item.Depth)
			if item.Stage != "" {
				fmt.Fprintf(out, " stage=%s", item.Stage)
			}
			if item.Media != "" {
				fmt.Fprintf(out, "/%s", item.Media)
			}
			if item.Segments > 0 {
				fmt.Fprintf(out, " segs=%d", item.Segments)
			}
		}
		if verbose {
			fmt.Fprintf(out, " %s", item.Path)
			if item.URL != "" && item.URL != item.Path {
				fmt.Fprintf(out, " -> %s", item.URL)
			}
		}
		if item.Detail != "" {
			fmt.Fprintf(out, "  (%s)", item.Detail)
		} else if item.Applied {
			fmt.Fprintf(out, "  (verified_at written)")
		}
		fmt.Fprintln(out)
		if item.Failure != "" && item.TMDBID != nil && *item.TMDBID > 0 && item.registeredSeason > 0 && item.registeredEpisode > 0 {
			fmt.Fprintf(out, "    Retry: rk artifact verify --title %d --season %d --episodes %d --depth %s\n", *item.TMDBID, item.registeredSeason, item.registeredEpisode, strings.ReplaceAll(report.Depth, "_", "-"))
		}
	}

	for _, warning := range report.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: artifact verify: %s\n", warning)
	}
	if verbose || report.Limit > 0 || report.Coverage.BudgetHit || report.Coverage.Canceled || report.Coverage.Next != "" {
		fmt.Fprintf(out, "verify: coverage order=%s candidates=%d examined=%d never_verified=%d oldest_verified_at=%s newest_verified_at=%s "+
			"budget_hit=%v canceled=%v next=%s cycle_complete=%v cursor_mode=%s\n",
			report.Coverage.Order, report.Coverage.Candidates, report.Coverage.Examined,
			report.Coverage.NeverVerified, doctorEpoch(report.Coverage.OldestVerifiedAt),
			doctorEpoch(report.Coverage.NewestVerifiedAt), report.Coverage.BudgetHit, report.Coverage.Canceled,
			doctorText(report.Coverage.Next), report.Coverage.CycleComplete, doctorText(report.Coverage.CursorMode))

	}
	fmt.Fprintf(out, "checked=%d verified=%d failed=%d skipped=%d verified_pct=%.1f\n",
		report.Total, report.Verified, report.Failed, report.Skipped, report.VerifiedPct)
	return nil
}

// doctorEpoch renders an optional unix timestamp for the human report.
func doctorEpoch(value *int64) string {
	if value == nil {
		return "-"
	}
	return time.Unix(*value, 0).Format(time.RFC3339)
}
