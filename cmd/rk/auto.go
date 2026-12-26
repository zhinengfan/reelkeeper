package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/discover"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/match"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// autoDiscoverLimit is how many candidates one `rk auto --discover` round pulls
// per source. It matches the `rk discover pull` default so both commands see the
// same ranking depth.
const autoDiscoverLimit = 20

// autoSourceTimeout bounds one CMS / PanSou probe during a round.
const autoSourceTimeout = 20 * time.Second

// defaultAutoInterval is the serve timer cadence. 0 disables it.
const defaultAutoInterval = 15 * time.Minute

// autoOptions holds the flags of "rk auto".
type autoOptions struct {
	discover     bool
	matchLimit   int
	advanceLimit int
	dryRun       bool
	// download is the explicit opt-in for the download executor. Default false
	// keeps every existing round (and the serve timer at download-interval 0)
	// completely free of Prowlarr/qB calls and new download jobs.
	download     bool
	sourcesPath  string
	mediaRoot    string
	serveURL     string
	tmdbBase     string
	episodeBatch int
	// maintainLimit is the per-round favorites-first catch-up budget. 0
	// disables the pass.
	maintainLimit int
}

// newAutoCmd builds "rk auto".
func newAutoCmd(global *globalOptions) *cobra.Command {
	opts := &autoOptions{}
	cmd := &cobra.Command{
		Use:   "auto",
		Short: "Discover, match, source and publish titles",
		Long: "Run one automation round.\n" +
			"  1. Use --discover to import chart entries as Discovered.\n" +
			"  2. Advance titles through Matched, Sourced, Materialized and Available.\n" +
			"  3. Record timing and counts in automation.run.\n\n" +
			"Failures count against individual titles. Other titles continue.\n" +
			"Each pass advances a title once until progress stops or a limit is reached.\n" +
			"Use an absolute NAS-local --media-root. SMB can miss inotify events.\n" +
			"rk serve resolves playback when a player opens the strm.\n" +
			"Pan transfers require transfer.qas and a mount.\n" +
			"--download enables BT execution. Saving requires authorization and an allowed route.\n" +
			"Advance jobs once without waiting. Favorites alone never authorize downloads.\n\n" +
			"hooks.yaml subscribers receive a POST for each transition.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAuto(cmd, global, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.discover, "discover", false, "Import charts before matching (Douban, TMDB, Bangumi, Mikan)")
	cmd.Flags().IntVar(&opts.matchLimit, "match-limit", 20, "Match limit per round (0 for unlimited)")
	cmd.Flags().IntVar(&opts.advanceLimit, "advance-limit", 50, "Transition limit checked between passes (0 for unlimited)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Preview without writing state, events or files")
	cmd.Flags().BoolVar(&opts.download, "download", false,
		"Enable BT planning and one bounded job pass (off by default, no qB/Prowlarr calls)")
	cmd.Flags().StringVar(&opts.sourcesPath, "sources", "",
		sourcesHelp)
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "",
		"NAS-local absolute media root (default fntv.media_root)")
	cmd.Flags().StringVar(&opts.serveURL, "serve-url", "", serveURLHelp)
	cmd.Flags().StringVar(&opts.tmdbBase, "tmdb-base", "", "TMDB API base URL")
	cmd.Flags().IntVar(&opts.maintainLimit, "maintain-limit", defaultMaintainLimit,
		"Fill gaps in this many titles across registered seasons, reserving a slot for non-favorites (0 disables)")
	cmd.Flags().IntVar(&opts.episodeBatch, "episode-batch", 0,
		"Episodes to publish per pass (0 for unlimited, remaining episodes stay Sourced)")
	return cmd
}

// runAuto executes one `rk auto` round.
func runAuto(cmd *cobra.Command, global *globalOptions, opts *autoOptions) error {
	if opts.matchLimit < 0 {
		return invalidArgument("auto: --match-limit %d must be >= 0", opts.matchLimit)
	}
	if opts.advanceLimit < 0 {
		return invalidArgument("auto: --advance-limit %d must be >= 0", opts.advanceLimit)
	}
	if opts.episodeBatch < 0 {
		return invalidArgument("auto: --episode-batch %d must be >= 0", opts.episodeBatch)
	}
	if opts.maintainLimit < 0 {
		return invalidArgument("auto: --maintain-limit %d must be >= 0", opts.maintainLimit)
	}
	ctx := cmd.Context()
	// One round id for the whole invocation: the pipeline passes and the
	// optional executor advance below share it, so `rk auto --download` is one
	// group of structured lines in the log.
	ctx = rklog.WithRound(ctx, rklog.NewID("round"))

	stack, err := newAutoStack(global, autoBuildOptions{
		sourcesPath:   opts.sourcesPath,
		mediaRoot:     opts.mediaRoot,
		serveURL:      opts.serveURL,
		dryRun:        opts.dryRun,
		download:      opts.download,
		tmdbBase:      opts.tmdbBase,
		episodeBatch:  opts.episodeBatch,
		maintainLimit: opts.maintainLimit,
		timeout:       autoSourceTimeout,
		warnf: func(format string, args ...any) {
			fmt.Fprintf(cmd.ErrOrStderr(), "warn: "+format+"\n", args...)
		},
	})
	if err != nil {
		return fmt.Errorf("auto: %w", err)
	}
	defer stack.Close()

	if opts.dryRun && opts.discover {
		// a dry-run must show which discovery rows would run, so
		// a KR configuration can be checked before the first real round. stderr
		// keeps --json on stdout machine-readable.
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: discovery preview: %s\n", stack.discover.Summary())
	}

	report, err := stack.Run(ctx, pipeline.Options{
		Discover:     opts.discover,
		MatchLimit:   opts.matchLimit,
		AdvanceLimit: opts.advanceLimit,
		DryRun:       opts.dryRun,
	})
	if err != nil {
		return fmt.Errorf("auto: %w", err)
	}
	// Explicit --download advances at most the policy's max_tasks_per_round once
	// per round. The serve timer uses a separate ticker, never this call.
	partial := report.Failed > 0 || len(report.ErrorMessages) > 0 || report.Maintain != nil && report.Maintain.Failed > 0
	if opts.download && !opts.dryRun {
		advance, advanceErr := advanceDownloadsOnce(ctx, stack, 0)
		if advanceErr != nil {
			return fmt.Errorf("auto: advance downloads: %w", advanceErr)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: downloads advanced=%d errors=%d\n",
			advance.Advanced, len(advance.Errors))
		partial = partial || len(advance.Errors) > 0
		for _, message := range advance.Errors {
			fmt.Fprintf(cmd.ErrOrStderr(), "warn: download: %s\n", message)
		}
	}
	if err := renderAutoReport(cmd, report, global.json); err != nil {
		return err
	}
	if partial && !global.json && !opts.dryRun {
		return reportedError{errors.New("auto: partial failure")}
	}
	return nil
}

// advanceDownloadsOnce is the single bounded executor call an explicit `rk
// auto --download` round makes. A nil runner is a no-op (BT channel unsupported
// or dry run), so a misconfigured deployment can never advance a job silently.
func advanceDownloadsOnce(ctx context.Context, stack *autoStack, limit int) (download.RunReport, error) {
	if stack == nil || stack.downloadRunner == nil {
		return download.RunReport{}, nil
	}
	return stack.downloadRunner.RunDue(ctx, limit)
}

// renderAutoReport writes the human table or the --json document.
func renderAutoReport(cmd *cobra.Command, report *pipeline.RunReport, asJSON bool) error {
	if asJSON {
		return encodeJSON(cmd.OutOrStdout(), report)
	}
	out := cmd.OutOrStdout()
	mode := ""
	if report.DryRun {
		mode = "  (dry-run, no changes)"
	}
	fmt.Fprintf(out, "auto: discovered=%d matched=%d sourced=%d materialized=%d available=%d failed=%d skipped=%d deferred=%d visited=%d passes=%d %dms%s\n",
		report.Discovered, report.Matched, report.Sourced, report.Materialized,
		report.Available, report.Failed, report.Skipped, report.Deferred, report.Visited,
		report.Passes, report.DurationMS, mode)
	// "why did nothing happen" is a table, not prose. A permission block
	// is fixed in rules.yaml, an empty candidate set needs other sources, and the
	// two must not be confused.
	if len(report.Reasons) > 0 {
		fmt.Fprintf(out, "auto: reasons %s\n", reasonDistribution(report.Reasons))
	}
	if maintain := report.Maintain; maintain != nil {
		fmt.Fprintf(out, "auto: refresh limit=%d favorites=%d others=%d deferred=%d added=%d complete=%d no-source=%d repair=%d failed=%d metadata=%d cooling=%d\n",
			maintain.Limit, maintain.Favorites, maintain.Others, maintain.Deferred,
			maintain.Filled, maintain.AlreadyComplete, maintain.NoSource,
			maintain.NeedsRepair, maintain.Failed, maintain.MetadataChecked, maintain.Cooling)
		if len(maintain.Reasons) > 0 {
			fmt.Fprintf(out, "auto: refresh reasons %s\n", reasonDistribution(maintain.Reasons))
		}
		for _, source := range maintain.Sources {
			fmt.Fprintf(out, "  %s %s failures=%d", source.Source, source.Reason, source.Failures)
			if source.RetryAt != nil {
				fmt.Fprintf(out, " next=%s", source.RetryAt.Format(time.RFC3339))
			}
			if source.RecoveredAt != nil {
				fmt.Fprintf(out, " recovered=%s", source.RecoveredAt.Format(time.RFC3339))
			}
			fmt.Fprintln(out)
		}
		for _, row := range maintain.Rows {
			if row.Action == maintainActionComplete {
				continue
			}
			mark := "·"
			switch row.Action {
			case "applied":
				mark = "✓"
			case "needs-repair", "failed":
				mark = "✗"
			}
			favorite := ""
			if row.Favorited {
				favorite = " favorite"
			}
			line := fmt.Sprintf("  %s %d %s%s S%02d %s added=%d missing=%d", mark, row.TMDBID, row.Name, favorite, row.Season, row.Action, row.Filled, row.StillMissing)
			if row.Reason != "" {
				line += " [" + row.Stage + "/" + row.Reason + "]"
			}
			if row.RetryAt != nil {
				line += " next=" + row.RetryAt.Format(time.RFC3339)
			}
			if len(row.RepairEpisodes) > 0 {
				line += fmt.Sprintf(" missing-files=%v", row.RepairEpisodes)
			}
			if row.Detail != "" {
				line += "  " + row.Detail
			}
			if row.Next != "" && !strings.Contains(row.Detail, row.Next) {
				line += ". " + row.Next
			}
			fmt.Fprintln(out, line)
		}
	}

	for _, step := range report.Steps {
		if step.Action == lifecycle.ActionNoop && step.From == step.To && step.Err == nil && step.DeliveryError == "" && !step.Skipped {
			continue
		}
		marker := "·"
		switch {
		case step.Skipped:
			marker = "↷"
		case step.Err != nil || step.Action == lifecycle.ActionBlocked:
			marker = "✗"
		case step.Action == lifecycle.ActionDryRun:
			marker = "?"
		case step.To != step.From:
			marker = "✓"
		}
		line := fmt.Sprintf("  %s %d %s→%s %s", marker, step.TMDBID, step.From, step.To, step.Action)
		if step.Reason != "" {
			line += " [" + step.Reason + "]"
		}
		if step.DeliveryError != "" {
			// The move committed but the event never reached the sink: mark the
			// line so the ✓ does not hide the loss.
			line += " [delivery failed]"
		}
		if step.Skipped {
			line += "  (already failed this round)"
		} else if step.Detail != "" {
			line += "  " + step.Detail
		}
		fmt.Fprintln(out, line)
	}
	for _, message := range report.ErrorMessages {
		fmt.Fprintf(cmd.ErrOrStderr(), "error: %s\n", message)
	}
	return nil
}

// reasonDistribution renders the per-reason counts in a stable order.
func reasonDistribution(reasons map[string]int) string {
	keys := make([]string, 0, len(reasons))
	for reason := range reasons {
		keys = append(keys, reason)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, reason := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, reasons[reason]))
	}
	return strings.Join(parts, " ")
}

// autoBuildOptions is what the stack needs from configuration. Both `rk auto`
// and the `rk serve` timer build the same stack from it.
type autoBuildOptions struct {
	reports          *saveReports
	sourcesPath      string
	mediaRoot        string // Empty = read fntv.media_root from sources.yaml.
	serveURL         string
	resolvedServeURL writeSetting
	cmsFetchSeason   int
	cmsFetchSite     string
	backfill         bool
	dryRun           bool
	// download is the explicit opt-in. newAutoStack only builds a runner when
	// true and the round is not a dry run; the serve timer sets it from
	// --download-interval so the same gate applies to both entry points.
	download bool
	// downloadSavePath / downloadCategory optionally override the YAML values.
	downloadSavePath string
	downloadCategory string
	timeout          time.Duration
	tmdbBase         string
	// episodeBatch caps how many strm files one materialization writes. 0 = no
	// cap, the production default: writing 16 small files is local disk I/O, not
	// 16 CMS queries.
	episodeBatch int
	// maintainLimit is the per-round favorites-first catch-up budget. 0
	// disables the pass; `rk auto` passes --maintain-limit, the serve timer passes
	// defaultMaintainLimit.
	maintainLimit int
	warnf         func(format string, args ...any)
	// infof reports non-warning wiring decisions (e.g. whether the pan download
	// channel was assembled). nil is valid and means "stay quiet": an embedding
	// caller only sees warnings unless it opts in.
	infof           func(format string, args ...any)
	exclusiveCreate bool
	// rootGuard is the planned media-root identity. The reconcile passes the same
	// guard it planned with, so the materializer re-checks it after the slow L1
	// verification and immediately before each publish. nil means "capture a
	// fresh guard at write time" (hand-built materializers / normal rounds).
	rootGuard *libraryfile.RootGuard
}

// autoStack is one fully wired round: store, lifecycle engine, discovery,
// optional webhook bus.
type autoStack struct {
	syncController *saveController
	store          *store.Store
	aux            *lifecycle.RegistryStore
	engine         *lifecycle.Engine
	bus            *events.Bus

	// panDownloader is non-nil exactly when lifecycle.WithDownloader received
	// it. Keeping the pointer here makes the wiring observable in startup logs
	// and tests without exporting anything from internal/lifecycle.
	panDownloader  *pan.Downloader
	downloadRunner downloadOps
	reports        *saveReports
	// panHandoff is non-nil when `transfer.qas` is configured: it is the same
	// downloader, wrapped with the share → mount handoff and the
	// post-registration staging cleanup. The engine receives this one instead, so
	// a PanSou share locator can be landed and a landed copy can be cleaned.
	panHandoff *pan.HandoffDownloader

	// finder and materializer are the same instances installed into the engine.
	// They are kept so `rk episode backfill` can run the source step and the
	// write step with the exact adapters a round uses — including a read-only copy
	// of the finder for --dry-run (episodeRows = nil). nil means that half of the
	// pipeline is not wired (no sources.yaml / no media root).
	finder       *autoSourceFinder
	materializer *autoMaterializer

	discover DiscoverBuilder
	// matcher is the same instance installed into the lifecycle engine. autoStack
	// keeps it so Run can clear its per-round failure cache.
	matcher *autoMatcher
	// librarySync is the per-round 飞牛 favorites/progress sync.
	// `rk serve` installs it before the first tick; `rk auto` deliberately leaves
	// it nil — a single explicit round never makes an implicit 飞牛 call the
	// operator did not ask for.
	librarySync *roundLibrarySync
	// maintainLimit is the round's favorites-first catch-up budget; 0
	// disables the pass.
	maintainLimit int
	maintenance   maintenanceState
	// sourcesUnion / selectionRules / playbackRules are the documents the playback
	// resolver needs. `rk queue resolve playback_unhealthy retry` re-checks one
	// scope without starting a serve loop, and it must use the same site table and
	// the same rules the player request would.
	cmsSites       []config.CMSSource
	selectionRules *selector.Rules
	playbackRules  config.PlaybackRules
	warnf          func(format string, args ...any)
}

// DiscoverBuilder is the discovery half of a round. The stack keeps the parsed
// flags so a dry-run can pull through a nil store (internal/discover's own
// dry-run contract) instead of duplicating the fetch logic.
type DiscoverBuilder struct {
	opts   *discoverPullOptions
	global *globalOptions
	store  *store.Store
	warnf  func(format string, args ...any)
	// cache/gates are rebound at the start of each auto round so CMS discovery
	// shares admission and positive results with the finder and L1 verifier.
	cache *cms.ResultCache
	gates *cms.SiteGateRegistry
	// plan is the sources.yaml discover: source list. nil means the
	// document has no discover: section, so the built-in `all` order is used
	// unchanged.
	plan *discoverPlan
	// planErr is a deferred discover: configuration error. It is
	// set instead of aborting newAutoStack, so a broken discovery configuration
	// never takes `rk serve` down; the round that really discovers reports it in
	// RunReport.Errors.
	planErr error
}

// logEpisodeLimits prints the episode-limit safety-net lines once per round. The
// effective number alone no longer says where it came from: the default-value marker
// means rules.yaml never named the key, while the "(rules.yaml)" marker means the operator did.
// Keeping the marker next to the number lets an operator tell "the net is on by
// default" from "I configured this" without reading the file.
func logEpisodeLimits(infof func(string, ...any), limits config.LimitRules) {
	source := func(explicit bool) string {
		if explicit {
			return "(rules.yaml)"
		}
		return "(default)"
	}
	if limits.MaxEpisodesPerTitle > 0 {
		// this is the only content number left. It is not a
		// default truncation value; it is the ceiling any expansion must stay
		// under, counted in first-season episodes.
		infof("limits.max_episodes_per_title=%d%s (season 1, publish the first %d and mark the rest missing)",
			limits.MaxEpisodesPerTitle, source(limits.Explicit.MaxEpisodesPerTitle), limits.MaxEpisodesPerTitle)
	} else {
		infof("limits.max_episodes_per_title=0%s (unlimited)",
			source(limits.Explicit.MaxEpisodesPerTitle))
	}
}

// logDownloadPermission prints the effective disk-landing permission once per
// round. The default is the interesting case: a deployment that copied
// configs/rules.example.yaml has `action: download` rules and still must not
// download, so the line says both halves explicitly.
func logDownloadPermission(infof func(string, ...any), download rules.DownloadRules) {
	if !download.Auto || len(download.Kinds) == 0 {
		infof("download.auto=false, streaming only. " +
			"Download rules require download.auto and download.kinds")
		return
	}
	infof("download.auto=true, kinds=%s. Downloads require action: download and a matching preferred channel",
		strings.Join(download.Kinds, "+"))
}

// newAutoStack wires the round. Every dependency except rules.yaml degrades:
// a missing sources.yaml only removes the source step, a missing hooks.yaml only
// removes webhook delivery.
func newAutoStack(global *globalOptions, opts autoBuildOptions) (*autoStack, error) {
	warnf := opts.warnf
	if warnf == nil {
		warnf = func(string, ...any) {}
	}
	infof := opts.infof
	if infof == nil {
		infof = func(string, ...any) {}
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = autoSourceTimeout
	}
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")

	ruleEngine, err := rules.Load(dir)
	if err != nil {
		return nil, invalidArgument("load rules from %q: %w", dir, err)
	}
	for _, warning := range ruleEngine.Warnings() {
		warnf("%s", warning)
	}

	// rules.yaml carries the per-title episode cap (a safety net
	// that applies to every source, not just discovery). internal/rules ignores
	// the limits: block, so the round reads it through config.LoadRules and fails
	// the wiring on a value that cannot mean what it says (e.g. a negative cap).
	limits, err := config.LoadRules(filepath.Join(dir, rules.RulesFile))
	if err != nil {
		return nil, err
	}
	maxEpisodes := limits.Limits.MaxEpisodesPerTitle
	logEpisodeLimits(infof, limits.Limits)
	// the disk-landing permission is a policy the operator must be able
	// to read back without opening rules.yaml. Logging it next to the episode cap
	// keeps "what will this round actually be allowed to touch" in one place.
	logDownloadPermission(infof, ruleEngine.Rules().Download)
	// the write-time verification settings live next to the cap, in
	// rules.yaml (verify:). They are read here, once per round, so a bad value
	// fails the wiring instead of silently disabling the check.
	verifyBeforeWrite := limits.VerifyBeforeWrite()
	verifyConcurrency := limits.VerifyConcurrency()

	// the same selection rules `rk episode fetch` uses. An absent
	// selection.cms.yaml is valid (built-in defaults); a malformed one fails the
	// round instead of silently scoring with something else.
	selectionRules, err := config.LoadSelectionOrDefault(dir)
	if err != nil {
		return nil, invalidArgument("load %s from %q: %w", config.SelectionFile, dir, err)
	}
	cmsOnly := opts.backfill || opts.cmsFetchSeason > 0
	var panSelectionRules *selector.Rules
	if !cmsOnly {
		panSelectionRules, err = config.LoadSelectionForOrDefault(dir, selector.KindPan)
		if err != nil {
			return nil, invalidArgument("load %s from %q: %w", config.SelectionFileFor(selector.KindPan), dir, err)
		}
	}
	// sources.yaml is optional: matching works without a single source, and a
	// deployment may legitimately configure it later.
	sourcesPath := resolveSourcesPath(global, opts.sourcesPath)
	sources, loadErr := config.LoadSources(sourcesPath)
	if loadErr != nil {
		warnf("sources.yaml unavailable, source lookup disabled: %v", loadErr)
		sources = &config.Sources{}
	}

	mediaRoot := strings.TrimSpace(opts.mediaRoot)
	if mediaRoot == "" {
		mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
	}
	playbackRules := sources.PlaybackSettings()
	serveURL := opts.resolvedServeURL
	if serveURL.Source == "" {
		serveURL = resolveServeURL(opts.serveURL, playbackRules)
	}
	if opts.backfill && !opts.dryRun && !serveURL.Valid {
		return nil, invalidArgument("L0 preflight failed: %s", serveURL.rejection("episode backfill")+serveURL.applyHint(context.Background(), dbPath, mediaRoot, ""))
	}
	var registryStore *store.Store
	readOnly := opts.dryRun && (opts.cmsFetchSeason > 0 || opts.backfill)
	if readOnly {
		registryStore, err = store.OpenReadOnly(dbPath)
	} else {
		registryStore, err = store.Open(dbPath)
	}
	if err != nil {
		return nil, fmt.Errorf("open registry %q: %w", dbPath, registryReadError(err))
	}
	stack := &autoStack{
		store:         registryStore,
		reports:       opts.reports,
		maintainLimit: opts.maintainLimit,
		maintenance:   maintenanceState{dir: dir, now: time.Now},
		warnf:         warnf,
	}

	var aux *lifecycle.RegistryStore
	if !readOnly {
		aux, err = lifecycle.OpenRegistry(dbPath)
		if err != nil {
			registryStore.Close()
			return nil, fmt.Errorf("open registry aux handle: %w", err)
		}
		stack.aux = aux
	}

	// the automatic discovery list comes from sources.yaml discover:.
	// No section → plan stays nil and DiscoverFunc keeps the built-in `all` order.
	discoverOpts := &discoverPullOptions{
		source:    discoverSourceAll,
		mediaType: discover.MediaTV,
		limit:     autoDiscoverLimit,
		tmdbBase:  opts.tmdbBase,
		tmdbKey:   tmdbKey(dir, sources, opts.tmdbBase),
	}
	builder := DiscoverBuilder{
		global: global,
		store:  registryStore,
		warnf:  warnf,
		opts:   discoverOpts,
	}
	if !cmsOnly && len(sources.Discover) > 0 {
		plan, planErr := buildDiscoverPlan(sources.Discover, sources.CMS, discoverOpts, warnf)
		if planErr != nil {
			// Unified rule: no discover: problem is fatal at wiring
			// time. `rk serve` must stay up (it is the TV's only playback entry) and
			// a plain `rk auto` must still match/fetch/materialize; only the
			// discovery step of a round that really discovers fails.
			warnf("discover: invalid configuration: %v", planErr)
			plan = &discoverPlan{}
			builder.planErr = planErr
		}
		builder.plan = plan
	} else if !cmsOnly && loadErr != nil && config.HasDiscoverSection(sourcesPath) {
		// Same rule for a document that does not load: a discover: section that
		// fails validation must not silently fall back to the built-in `all` order
		// (that is exactly how a misspelled field used to turn into "trending ran
		// instead"). The unvalidated document may still be a legitimate "no
		// discover: section" deployment — that case keeps the built-in behaviour.
		warnf("discover: cannot load sources.yaml discovery settings: %v", loadErr)
		builder.plan = &discoverPlan{}
		builder.planErr = invalidArgument("load sources.yaml: %w", loadErr)
	}
	stack.discover = builder

	var panSites []pan.Site
	var panErr error
	if !cmsOnly {
		panSites, panErr = pan.LoadSites(sourcesPath)
	}
	if panErr != nil {
		warnf("cannot parse pan[], skipping pan search: %v", panErr)
		panSites = nil
	}

	if mediaRoot != "" {
		if !filepath.IsAbs(mediaRoot) {
			stack.Close()
			return nil, invalidArgument("--media-root %q must be an absolute NAS-local path", mediaRoot)
		}
		mediaRoot = filepath.Clean(mediaRoot)
	}

	// One TMDB client serves matching (search) and episode listing (/tv/{id},
	// /tv/{id}/season/1): the key, base URL and timeout must not diverge between
	// the two halves of a round.
	tmdbClient := tmdb.New(tmdb.Config{BaseURL: opts.tmdbBase, APIKey: discoverOpts.tmdbKey})
	stack.matcher = &autoMatcher{matcher: match.New(ruleEngine, tmdbClient, registryStore)}
	stack.cmsSites = append([]config.CMSSource(nil), sources.CMS...)
	stack.selectionRules = selectionRules
	stack.playbackRules = playbackRules

	episodeBatch := opts.episodeBatch
	if episodeBatch < 0 {
		episodeBatch = 0
	}
	engineOpts := []lifecycle.Option{
		lifecycle.WithMatcher(stack.matcher),
		lifecycle.WithUserStates(aux),
		lifecycle.WithArtifacts(aux),
		lifecycle.WithSourceRows(aux),
		// Minimal observability: every landed Step gets one structured
		// line, so a round is reconstructable from the log alone.
		lifecycle.WithLogger(rklog.Default()),
	}
	finderCMS := sources.CMS
	if opts.cmsFetchSeason > 0 {
		finderCMS, err = cmsSitesForFetch(sources.CMS, opts.cmsFetchSite, sourcesPath)
		if err != nil {
			stack.Close()
			return nil, err
		}
	}
	if len(finderCMS) > 0 || len(panSites) > 0 {
		finder, finderErr := newAutoSourceFinder(finderCMS, panSites, selectionRules, panSelectionRules, timeout, warnf)
		if finderErr != nil {
			stack.Close()
			return nil, finderErr
		}
		// The finder needs TMDB (what should the show have?) and the episode
		// table (what did it get?). Both are optional in the struct so unit
		// tests keep building a finder by hand.
		finder.season = max(1, opts.cmsFetchSeason)
		finder.episodeList = tmdbClient
		finder.episodeRows = registryStore
		stack.finder = finder
		if !cmsOnly && !opts.dryRun {
			finder.health = &stack.maintenance
		}
		finder.maxEpisodes = maxEpisodes
		engineOpts = append(engineOpts, lifecycle.WithSourceFinder(finder))
	} else {
		warnf("no usable sources in sources.yaml, stopping at Matched")
	}
	if mediaRoot != "" {
		mat := &autoMaterializer{
			mediaRoot:         mediaRoot,
			strmPolicy:        libraryfile.StrmPolicy{ZeroModeRoot: sources.FNTv.StrmZeroModeRoot},
			serveURL:          serveURL,
			episodeBatch:      episodeBatch,
			episodeRows:       registryStore,
			maxEpisodes:       maxEpisodes,
			sites:             cmsSiteKeys(sources.CMS),
			verifyConcurrency: verifyConcurrency,
			exclusiveCreate:   opts.exclusiveCreate,
			rootGuard:         opts.rootGuard,
			warnf:             warnf,
			infof:             infof,
		}
		if verifyBeforeWrite {
			// L1 is on by default. The verifier is the playback
			// server's own resolver+parser, so "verified" and "playable through
			// /hls" are the same judgment, not two that can drift apart.
			// A nil store keeps the lookup nil so the verifier degrades to
			// "no date" instead of calling a method on a nil receiver.
			var airDates play.EpisodeAirDateLookup
			if registryStore != nil {
				airDates = registryStore.EpisodeAirDate
			}
			mat.verifier = newPlayEpisodeVerifier(sources.CMS, selectionRules, sources.PlaybackSettings(), airDates, cms.PurposeBackground)
			infof("L1 verification enabled before publication "+
				"(lookup, playlist and first segment, concurrency=%d, record artifact.verified_at)", verifyConcurrency)
		} else {
			infof("L1 verification disabled, artifact.verified_at remains NULL. " +
				"rk doctor will report unverified files")
		}
		stack.materializer = mat
		engineOpts = append(engineOpts, lifecycle.WithMaterializer(stack.materializer))
	} else {
		warnf("no media root, set --media-root or fntv.media_root to publish strm files")
	}

	// Pan download channel. It is installed only when pan[] is configured AND
	// both roots are known; otherwise the nil-downloader behaviour stays exactly
	// as it was (every pan source stops at ErrNoDownloader).
	if len(panSites) > 0 {
		mountRoot, distinctMounts := panDownloaderMountRoot(panSites)
		switch {
		case mountRoot == "":
			warnf("%d pan sources lack mount_root. "+
				"Pan downloads blocked (%v)", len(panSites), lifecycle.ErrNoDownloader)
		case mediaRoot == "":
			warnf("pan mount_root=%q needs --media-root or fntv.media_root. "+
				"Pan downloads blocked (%v)", mountRoot, lifecycle.ErrNoDownloader)
		default:
			if len(distinctMounts) > 1 {
				warnf("multiple pan mount_root values (%s). "+
					"Only the first mount %q is used, sources outside it will fail",
					strings.Join(distinctMounts, ", "), mountRoot)
			}
			stack.panDownloader = pan.NewDownloader(mountRoot, mediaRoot)
			engineOpts = append(engineOpts, lifecycle.WithDownloader(stack.panDownloader))
			infof("Pan downloads enabled, mount_root=%s media_root=%s (mp4). "+
				"Automatic copies require pan permission and action: download",
				mountRoot, mediaRoot)

			// the share → mount handoff (QAS) sits in front of the copy.
			// It is a separate switch from the copy channel: without it a pan
			// locator that is still a PanSou share link cannot be landed at all.
			handoff, handoffWarnings := newPanHandoffDownloader(sources.Transfer.QAS, stack.panDownloader)
			for _, warning := range handoffWarnings {
				warnf("%s", warning)
			}
			if handoff != nil {
				stack.panHandoff = handoff
				engineOpts = append(engineOpts, lifecycle.WithDownloader(handoff),
					lifecycle.WithTransferPreparer(handoff), lifecycle.WithStagingAuditor(handoff))
				infof("QAS %s enabled, save_root=%s mount_subdir=%s. "+
					"Transfer shares to the mount before copying without saving a QAS task. "+
					"Retain cloud copies after registration",
					sources.Transfer.QAS.Base, sources.Transfer.QAS.SaveRoot,
					firstNonEmptyString(strings.TrimSpace(sources.Transfer.QAS.MountSubdir), "(mount root)"))
			}
		}
	} else if panErr == nil {
		infof("No pan sources, downloads disabled")
	}
	if !cmsOnly && sources.Transfer.QAS.Configured() && stack.panHandoff == nil && panErr == nil && len(panSites) == 0 {
		warnf("transfer.qas requires pan sources, transfers disabled")
	}

	// Webhook delivery. Without hooks.yaml there is simply no
	// subscriber; the event rows are still written by store.TransitionTitle.
	hooksPath := filepath.Join(dir, rules.HooksFile)
	if _, statErr := os.Stat(hooksPath); !readOnly && statErr == nil {
		bus, busErr := events.NewFromHooksFile(registryStore, hooksPath, events.BusConfig{})
		if busErr != nil {
			warnf("cannot load hooks.yaml, webhooks disabled: %v", busErr)
		} else {
			stack.bus = bus
			engineOpts = append(engineOpts, lifecycle.WithEventSink(bus))
		}
	}

	// Download wiring. Strictly opt-in: without --download (or with
	// --dry-run) nothing is built, so no planner can create a job and no HTTP
	// client can touch Prowlarr/qB. A completely absent bt[] section degrades to
	// the existing BT channel-unsupported behaviour; a bt[] section that exists
	// but is misconfigured is a loud error because the operator asked for it.
	if opts.download && opts.dryRun {
		warnf("--dry-run disables --download, no Prowlarr/qB calls or jobs")
	}
	if opts.download && !opts.dryRun {
		runner, wiring, buildErr := buildDownloadRunner(downloadWiringDeps{
			DataDir:     dir,
			Policy:      ruleEngine,
			Store:       registryStore,
			SourcesPath: sourcesPath,
			MediaRoot:   mediaRoot,
			SavePath:    opts.downloadSavePath,
			Category:    opts.downloadCategory,
			Timeout:     timeout,
		})
		switch {
		case errors.Is(buildErr, errNoBTSource):
			warnf("no bt[] sources, channel_unsupported (no qB calls)")
		case buildErr != nil:
			stack.Close()
			return nil, fmt.Errorf("auto: enable BT downloads: %w", buildErr)
		default:
			stack.downloadRunner = runner
			stack.reports = &saveReports{}
			infof("%s. Explicit saves create requested jobs without calling qB here", wiring.Summary)
		}
	}

	if stack.reports != nil {
		engineOpts = append(engineOpts, lifecycle.WithLandingReports(stack.reports))
	}
	stack.engine = lifecycle.New(registryStore, ruleEngine, engineOpts...)
	return stack, nil
}

// panDownloaderMountRoot picks the rclone mount root used as the default of
// pan.Downloader. lifecycle.DownloadRequest carries only a locator (no mount),
// so one downloader cannot hold one root per pan[] entry: the first entry that
// declares a mount_root wins, and the caller reports a disagreement loudly.
func panDownloaderMountRoot(sites []pan.Site) (root string, distinct []string) {
	distinct = make([]string, 0, len(sites))
	for _, site := range sites {
		mount := strings.TrimSpace(site.MountRoot)
		if mount == "" {
			continue
		}
		if root == "" {
			root = mount
		}
		seen := false
		for _, known := range distinct {
			if filepath.Clean(known) == filepath.Clean(mount) {
				seen = true
				break
			}
		}
		if !seen {
			distinct = append(distinct, mount)
		}
	}
	return root, distinct
}

func (s *autoStack) bindRoundState(cache *cms.ResultCache, gates *cms.SiteGateRegistry) {
	for key, status := range s.maintenance.sources {
		if sourcePaused(status, s.maintenance.now()) {
			gates.PauseBackground(key)
		}
	}
	if s.finder != nil {
		s.finder.cache, s.finder.gates = cache, gates
	}
	if s.materializer != nil {
		if verifier, ok := s.materializer.verifier.(*playEpisodeVerifier); ok {
			verifier.server.UseCMSRoundState(cache, gates)
		}
	}
	s.discover.cache, s.discover.gates = cache, gates
}

func (s *autoStack) releaseVerifierRoundState() {
	if s.materializer != nil {
		if verifier, ok := s.materializer.verifier.(*playEpisodeVerifier); ok {
			verifier.server.UseCMSRoundState(nil, nil)
		}
	}
}

// Run executes one round. A dry-run pulls discovery through a nil store and
// skips the engine entirely, so nothing is written.
//
// The matcher's failure cache is cleared here, not at construction: a serve
// process builds one stack and runs dozens of rounds, and a transient TMDB error
// in round N must not make round N+1 skip the title.
func (s *autoStack) Run(ctx context.Context, opts pipeline.Options) (*pipeline.RunReport, error) {
	var planErrors []string
	if s.downloadRunner != nil && !opts.DryRun {
		report, err := s.reports.plan(ctx, s.downloadRunner, time.Now())
		if err != nil {
			return nil, fmt.Errorf("plan saves: %w", err)
		}
		planErrors = report.Errors
	}
	if s.matcher != nil {
		s.matcher.beginRound()
	}
	// U3: background search/detail answers and station gates live for one auto
	// round only. Finder, CMS discovery and the L1 verifier share this scope; the
	// playback server owns a separate long-lived cache and gate registry.
	cache := cms.NewResultCache(cms.DefaultResultCacheCapacity)
	gates := cms.NewSiteGateRegistry()
	defer func() {
		s.releaseVerifierRoundState()
		gates.Close()
	}()
	s.bindRoundState(cache, gates)
	runner := pipeline.New(pipeline.Config{
		Store:    s.store,
		Engine:   s.engine,
		Discover: s.discover.DiscoverFunc(opts.DryRun),
		// Favorites-first catch-up: favorites first, bounded, after the advance
		// passes. A dry round keeps its promise (the pass reports what it would
		// fill and writes nothing).
		Maintain: newMaintainFunc(s, maintainOptions{limit: s.maintainLimit, dryRun: opts.DryRun}),
		Now:      time.Now,
	})
	result, err := runner.RunOnce(ctx, opts)
	if result != nil {
		result.ErrorMessages = append(result.ErrorMessages, planErrors...)
	}
	return result, err
}

// Close releases the bus, the aux handle and the registry, in that order: the
// bus may still be writing webhook.failed rows when it drains.
func (s *autoStack) Close() {
	if s == nil {
		return
	}
	if s.bus != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := s.bus.Close(ctx); err != nil {
			s.warnf("close event bus: %v", err)
		}
		cancel()
	}
	if s.aux != nil {
		_ = s.aux.Close()
	}
	if s.store != nil {
		_ = s.store.Close()
	}
}

// DiscoverConfigured reports whether sources.yaml carried a discover: section.
// `rk serve` uses it as the default of --auto-discover: rows in
// the file mean the deployment wants automatic discovery, so the production
// compose no longer needs a flag. A section that failed to build also counts as
// configured (the plan exists together with planErr), so the round reports the
// configuration error instead of quietly doing nothing.
func (s *autoStack) discoverConfigured() bool {
	return s != nil && s.discover.plan != nil
}

// sources builds this round's source list. A configured plan carries its own
// per-row Options; without one the built-in `all` order is rebuilt with the
// same helper, same order and same shared Options as always.
func (b DiscoverBuilder) sources() ([]discover.Source, error) {
	if b.plan != nil {
		if b.planErr != nil {
			return nil, b.planErr
		}
		if len(b.plan.entries) == 0 {
			return nil, errNoRunnableDiscoverSource
		}
		built := make([]discover.Source, 0, len(b.plan.entries))
		for _, entry := range b.plan.entries {
			if source, ok := entry.source.(*discover.CMSSource); ok {
				source.ShareRoundState(b.cache, b.gates)
			}
			built = append(built, discoverSourceEntry{Source: entry.source, options: entry.options})
		}
		return built, nil
	}
	names, err := parseDiscoverSources(b.opts)
	if err != nil {
		return nil, err
	}
	built := make([]discover.Source, 0, len(names))
	for _, name := range names {
		source, buildErr := newDiscoverSource(name, b.opts, b.global, false)
		if buildErr != nil {
			return nil, buildErr
		}
		if cmsSource, ok := source.(*discover.CMSSource); ok {
			cmsSource.ShareRoundState(b.cache, b.gates)
		}
		built = append(built, source)
	}
	return built, nil
}

// Summary renders the discovery sources a round would run, on one line, for the
// `rk serve` startup log and `rk auto --dry-run`. It contains
// source names plus region/class/tag/limit only — never a credential.
func (b DiscoverBuilder) Summary() string {
	if b.planErr != nil {
		return "invalid: " + b.planErr.Error()
	}
	if b.plan != nil {
		return b.plan.summary()
	}
	names, err := parseDiscoverSources(b.opts)
	if err != nil {
		return "invalid: " + err.Error()
	}
	if len(names) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s limit=%d", name, autoDiscoverLimit))
	}
	return strings.Join(parts, " → ") + "(built-in all order)"
}

// DiscoverFunc builds the discovery callback. dryRun passes a nil store, which
// is internal/discover's own dry-run mode: fetch and report, write nothing.
func (b DiscoverBuilder) DiscoverFunc(dryRun bool) pipeline.DiscoverFunc {
	return func(ctx context.Context) (pipeline.Discovery, error) {
		result := pipeline.Discovery{}
		var target *store.Store
		if !dryRun {
			if b.store == nil {
				return result, pipeline.ErrNoStore
			}
			target = b.store
		}

		built, err := b.sources()
		if err != nil {
			return result, err
		}

		run, runErr := discover.New(target, built...).Run(ctx, discover.Options{Limit: autoDiscoverLimit})
		if run == nil {
			return result, runErr
		}
		result.New = run.New
		for _, outcome := range run.Outcomes {
			if outcome.Status != discover.OutcomeNew {
				continue
			}
			result.Added = append(result.Added, pipeline.DiscoveredTitle{
				TMDBID: outcome.TMDBID,
				Name:   strings.TrimSpace(outcome.Candidate.Title),
				Source: outcome.Candidate.Source,
			})
		}
		for _, failure := range run.Failures {
			if failure.Kind == discover.FailureKindStore {
				// Candidate-level store failure: reported through
				// Discovery.Failures into the round report (RunReport.Errors and
				// the automation.run payload); stderr is only a copy.
				result.Failures = append(result.Failures, failure.Err.Error())
				if b.warnf != nil {
					b.warnf("discover candidate write failed (%s): %v", failure.Source, failure.Err)
				}
				continue
			}
			if b.warnf != nil {
				b.warnf("discover source %s failed: %v", failure.Source, failure.Err)
			}
		}
		return result, runErr
	}
}

// autoTitleYear reads the nullable year column as 0 = unknown.
func autoTitleYear(title *registry.Title) int {
	if title == nil || title.Year == nil {
		return 0
	}
	return *title.Year
}

// autoDisplayName is the name used for CMS search and the media directory:
// Chinese title first, English as the fallback.
func autoDisplayName(title *registry.Title) string { return libraryfile.DisplayName(title) }

// autoOrigin reads the nullable country code (KR / CN / US …) as "" if unknown.
func autoOrigin(title *registry.Title) string {
	if title == nil || title.Origin == nil {
		return ""
	}
	return strings.TrimSpace(*title.Origin)
}

// autoMatcher adapts internal/match to lifecycle.Matcher.
//
// It remembers the titles whose TMDB call failed during this round: a round runs
// several passes, and re-calling a dead API once per pass turns one outage into
// hundreds of requests. The cache is scoped to ONE round: autoStack.Run calls
// beginRound before every round, so the next round always re-requests instead of
// poisoning the title until the process restarts.
//
// A cached hit returns lifecycle.ErrMatchSkipped. The engine marks the step as
// Skipped, so it is reported separately and never counted as a failure.
type autoMatcher struct {
	matcher *match.Matcher
	failed  map[int64]string
}

// beginRound drops the per-round failure cache. Called once by autoStack.Run
// before the pipeline starts its passes.
func (a *autoMatcher) beginRound() {
	a.failed = nil
}

// Match implements lifecycle.Matcher.
func (a *autoMatcher) Match(ctx context.Context, title *registry.Title) (*lifecycle.MatchResult, error) {
	if title == nil {
		return nil, errors.New("match: nil title")
	}
	if a.failed == nil {
		a.failed = make(map[int64]string)
	}
	if reason, ok := a.failed[title.TMDBID]; ok {
		return nil, fmt.Errorf("title %d: match skipped after an earlier failure in this round: %s: %w",
			title.TMDBID, reason, lifecycle.ErrMatchSkipped)
	}
	raw := autoDisplayName(title)
	if raw == "" {
		return nil, fmt.Errorf("title %d has no name to match", title.TMDBID)
	}
	if err := a.matcher.SetMediaType(title.MediaType); err != nil {
		return nil, err
	}
	outcome, err := a.matcher.Run(ctx, raw, autoTitleYear(title))
	if err != nil {
		a.failed[title.TMDBID] = err.Error()
		return nil, err
	}
	if outcome == nil {
		return nil, errors.New("match returned no outcome")
	}
	result := &lifecycle.MatchResult{
		TMDBID:       outcome.TmdbID,
		Kind:         outcome.Kind,
		Detail:       fmt.Sprintf("source=%s score=%.3f", outcome.Source, outcome.Score),
		Transitioned: outcome.Transitioned,
	}
	if outcome.Source == match.SourceQueued {
		result.Queued = true
		result.QueueID = outcome.QueueID
		result.Detail = fmt.Sprintf("queued kind=%s score=%.3f", outcome.Kind, outcome.Score)
	}
	return result, nil
}

// autoSourceFinder probes the configured CMS sites and PanSou instances for one
// title. BT is deliberately absent: materializing a torrent needs a completed
// download, which is `rk episode fetch --source bt --wait`, not a pipeline step.
// PanSou hits are scored with selection.pan.yaml, so `rk auto` and
// `rk episode fetch --source pan` agree on which links are worth keeping.
type autoSourceFinder struct {
	health       *maintenanceState
	backfill     *backfillPlan
	sites        []config.CMSSource
	panSites     []pan.Site
	panUsable    map[string]bool // pan[].key → an rclone mount covers it
	selection    *selector.Rules // selection.cms.yaml; nil = built-in defaults
	panSelection *selector.Rules // selection.pan.yaml; nil = built-in pan defaults
	timeout      time.Duration
	warnf        func(format string, args ...any)
	cache        *cms.ResultCache
	gates        *cms.SiteGateRegistry

	// season is the only season this finder materializes. 0 means
	// "1", so a finder built without it still behaves.
	season int
	// episodeList answers "which episodes should this show have?" from TMDB.
	// nil = not wired (unit tests, a build without TMDB): the finder then records
	// one source for S01E01, exactly the no-TMDB behaviour.
	episodeList episodeLister
	// episodeRows persists the episode table and is also the
	// source of the persisted broadcast dates. nil = not wired.
	episodeRows airDateStore
	// maxEpisodes is limits.max_episodes_per_title (the one
	// remaining hard ceiling, counted in first-season episodes). 0 = unlimited.
	// It trims the expected episode list before any source lookup, so a
	// 828-episode variety show costs 60 source rows, 60 strm files and no
	// 828-way scoring pass.
	maxEpisodes int
}

// episodeLister is the TMDB half of the episode-list contract. *tmdb.Client
// implements it; a test can substitute a stub without touching the network.
type episodeLister interface {
	EpisodesOfSeason(ctx context.Context, tmdbID int64, season int) ([]tmdb.Episode, error)
}

// episodeTableStore is the episode table as the finder needs it.
// *store.Store implements it.
type episodeTableStore interface {
	UpsertEpisode(ctx context.Context, episode *registry.Episode) error
	AdvanceEpisodeState(ctx context.Context, tmdbID int64, season, episode int, state string) error
}

// episodeRowStatePtr stores an episode-level state in the TEXT column. The
// column's vocabulary is internal/store's (lower-case); registry.State is only
// the title-state type, so this cast is the one place the two meet.
func episodeRowStatePtr(state string) *registry.State {
	value := registry.State(state)
	return &value
}

// newAutoSourceFinder keeps only alive CMS sites and resolves which pan entries
// are actually mounted. selection / panSelection are the same rule documents
// `rk episode fetch` reads, so both commands score with one engine.
func newAutoSourceFinder(sites []config.CMSSource, panSites []pan.Site, selection, panSelection *selector.Rules, timeout time.Duration, warnf func(string, ...any)) (*autoSourceFinder, error) {
	if panSelection == nil {
		panSelection = selector.DefaultRulesFor(selector.KindPan)
	}
	finder := &autoSourceFinder{
		panSites:     panSites,
		panUsable:    make(map[string]bool, len(panSites)),
		selection:    selection,
		panSelection: panSelection,
		timeout:      timeout,
		warnf:        warnf,
	}
	for _, site := range sites {
		if !site.Alive {
			continue
		}
		if len(site.EndpointList()) == 0 {
			continue
		}
		finder.sites = append(finder.sites, site)
	}

	if len(panSites) == 0 {
		return finder, nil
	}
	mounts, err := pan.DetectMounts()
	if err != nil && warnf != nil {
		if errors.Is(err, pan.ErrMountsUnsupported) {
			warnf("cannot verify rclone mounts outside Linux, saving links only")
		} else {
			warnf("cannot read /proc/mounts, saving links only (%v)", err)
		}
	}
	for _, site := range panSites {
		finder.panUsable[site.Key] = panSiteMounted(site, mounts)
	}
	return finder, nil
}

// panSiteMounted reports whether a configured pan[] entry has a usable mount.
func panSiteMounted(site pan.Site, mounts []pan.Mount) bool {
	if len(mounts) == 0 {
		return false
	}
	if strings.TrimSpace(site.MountRoot) == "" {
		// No declared mount point: any rclone mount makes the link readable in
		// principle, which is as much as we can verify without transfer support.
		return true
	}
	return mountCovers(mounts, site.MountRoot)
}

// FindSources implements lifecycle.SourceFinder.
func (f *autoSourceFinder) FindSources(ctx context.Context, req lifecycle.SourceRequest) (*lifecycle.SourceResult, error) {
	result := &lifecycle.SourceResult{}
	name := autoDisplayName(req.Title)
	if name == "" {
		return result, errors.New("source lookup: title has no name")
	}
	// the year comes from the match step via SourceRequest.Year.
	// Falling back to the title row keeps older callers (and finders wired before
	// the field existed) working; both channels carry the same value today.
	year := req.Year
	if year == 0 {
		year = autoTitleYear(req.Title)
	}
	now := time.Now().Unix()
	var problems []string
	// cmsHits keeps every site's items together with the site that returned
	// them, because the locator must name the winner's site.
	var cmsHits []cmsSearchHit
	// notes are non-fatal observations (e.g. which candidate the scorer chose and
	// why); they never turn a lookup into a failure.
	var notes []string

	// the routing decision is the single policy of the round, so the
	// finder probes exactly the channels the materialize step would accept. A
	// channel the decision refuses is neither searched (no external call) nor
	// recorded (no source row the next step must throw away), and the reason is
	// reported so "no candidate" stays distinguishable from "not permitted".
	//
	// req.Unrestricted is the manual-repair escape hatch (rk episode backfill): it
	// probes every configured channel, exactly as before the permission existed.
	route := req.Route
	wantCMS := req.Unrestricted || route.Allows(rules.SourceKindCMS)
	wantPan := req.Unrestricted || route.Allows(rules.SourceKindPan)
	if !req.Unrestricted {
		for _, kind := range []string{rules.SourceKindCMS, rules.SourceKindPan} {
			if route.Allows(kind) {
				continue
			}
			result.Skipped = append(result.Skipped, lifecycle.SourceSkip{
				Kind:   kind,
				Reason: routeSkipReason(route, kind),
			})
		}
	}
	if !wantCMS && !wantPan {
		// Every channel this finder can probe is refused by the policy. Report that
		// instead of opening sockets to prove the same thing.
		notes = append(notes, "no channel is permitted by the current routing rule ("+routeSummaryText(route)+")")
		result.Detail = strings.Join(notes, "; ")
		return result, nil
	}

	// The episode list TMDB says this show has, plus the episode table that
	// records it. A TMDB failure degrades to "S01E01 only" with a loud problem
	// line rather than failing the whole source step.
	season := f.season
	if season <= 0 {
		season = 1
	}
	episodes, verified := f.expectedEpisodes(ctx, req.Title, season, &problems, &notes)
	if verified {
		// the target episode list is the one this finder just computed from
		// TMDB. Publishing it on the result is what lets the backfill command report
		// "target / have / missing" without a second TMDB lookup or a second
		// capacity-capping implementation. The unverified fallback (S01E01) is
		// deliberately not published: it is a degradation marker, not a target.
		result.TargetEpisodes = make([]lifecycle.EpisodeRef, 0, len(episodes))
		for _, episode := range episodes {
			if episode.Number <= 0 {
				continue
			}
			result.TargetEpisodes = append(result.TargetEpisodes, lifecycle.EpisodeRef{
				Season: season, Episode: episode.Number, Name: episode.Name,
			})
		}
	}

	if wantCMS {
		for i, probe := range f.searchCMS(ctx, name, season) {
			if probe.err != nil {
				problems = append(problems, f.sites[i].Key+": "+probe.err.Error())
			}
			cmsHits = append(cmsHits, probe.hits...)
		}
	}

	// One locator per episode, scored against every site that really carries that
	// episode. The sites are searched once each (above); the per-episode decision
	// is local scoring, so 16 episodes over 3 sites costs 3 CMS queries, not 48.
	if len(cmsHits) > 0 {
		result.Sources = append(result.Sources, f.cmsEpisodeSources(ctx, req, cmsHits, episodes, season, now, &notes, &problems)...)
	}

	// pan hits are pooled across sites and scored with
	// selection.pan.yaml, exactly like `rk episode fetch --source pan`. Rank (not
	// Pick) because a PanSou hit is a whole-show share: every acceptable link is
	// worth keeping, best first.
	type panHit struct {
		site pan.Site
		link pan.Result
	}
	panHits := make([]panHit, 0, len(f.panSites)*5)
	// only the permitted landing channels are searched. PanSou is an
	// external service: refusing to query it is part of "the default deployment
	// only streams".
	if wantPan {
		for _, site := range f.panSites {
			client := pan.New(pan.Config{Base: site.Base, Timeout: f.timeout, Types: site.CloudTypes()})
			results, err := client.Search(ctx, name, 5)
			if err != nil {
				problems = append(problems, "pan:"+site.Key+": "+err.Error())
				continue
			}
			for _, link := range results {
				panHits = append(panHits, panHit{site: site, link: link})
			}
		}
	}
	if len(panHits) > 0 {
		panCandidates := make([]selector.Candidate, 0, len(panHits))
		for _, hit := range panHits {
			panCandidates = append(panCandidates, pan.CandidateFor(hit.site.Key, hit.link))
		}
		rows, selErr := selector.Rank(panCandidates, selector.Query{Title: name, Year: year}, f.panSelection)
		switch {
		case selErr != nil:
			// Loud, and kept in Detail: links came back but none passed the pan
			// rules, which is a rule problem, not "nothing shared".
			problems = append(problems, "pan: "+selErr.Error())
		default:
			for _, row := range rows {
				hit := panHits[row.Index]
				alive := f.panUsable[hit.site.Key]
				checkedAt := now
				result.Sources = append(result.Sources, lifecycle.SourceCandidate{
					Kind:      "pan",
					Locator:   hit.link.URL,
					Alive:     &alive,
					CheckedAt: &checkedAt,
				})
			}
			if filtered := len(panHits) - len(rows); filtered > 0 {
				notes = append(notes, fmt.Sprintf("filtered %d pan links (selection.pan.yaml)", filtered))
			}
			if len(rows) > 0 {
				notes = append(notes, fmt.Sprintf("accepted %d pan links (best score %d: %s)",
					len(rows), rows[0].Score, candidateReasonText(rows[0].Reasons)))
			}
		}
	}

	if len(result.Sources) == 0 {
		detail := strings.Join(append(append([]string{}, problems...), notes...), "; ")
		if detail != "" {
			return result, fmt.Errorf("source lookup: %s", detail)
		}
		return result, nil
	}
	if detail := strings.Join(append(append([]string{}, problems...), notes...), "; "); detail != "" {
		result.Detail = detail
	}
	return result, nil
}

// targetYearsOfEpisodes returns the distinct calendar years the given episodes
// air, in ascending order. It is the auto path's year evidence (CMS year vs
// same-name-different-work): Query.Year is the show's premiere year, which for a
// long-running show is not the year of the season being sourced. An empty result
// means "no date evidence" — the engine then falls back to the premiere year.
func targetYearsOfEpisodes(episodes []tmdb.Episode) []int {
	years := make([]int, 0, 2)
	seen := make(map[int]struct{}, 2)
	for _, episode := range episodes {
		airDate, ok := cms.NormalizeAirDate(episode.AirDate)
		if !ok || len(airDate) < 4 {
			continue
		}
		year, err := strconv.Atoi(airDate[:4])
		if err != nil || year < 1900 || year > 2200 {
			continue
		}
		if _, duplicate := seen[year]; duplicate {
			continue
		}
		seen[year] = struct{}{}
		years = append(years, year)
	}
	sort.Ints(years)
	return years
}

// routeSkipReason explains, for a channel the routing decision refused, which
// half of the policy did it: a landing channel needs download.auto + the right
// download.kinds, a differently-kind channel needs to be in the rule's prefer.
func routeSkipReason(route rules.RouteDecision, kind string) string {
	if rules.IsDownloadKind(kind) && !route.Download {
		return lifecycle.SkipPermission
	}
	return lifecycle.SkipPolicy
}

// routeSummaryText renders the decision in one greppable line. It is what a
// skipped-channel note and a materialize detail quote, so both halves of the
// round describe the same policy the same way.
func routeSummaryText(route rules.RouteDecision) string {
	parts := []string{fmt.Sprintf("rule=%d", route.RuleIndex), "action=" + route.Action}
	if route.Download {
		parts = append(parts, "download="+strings.Join(route.DownloadKinds, "+"))
	} else {
		parts = append(parts, "stream-only")
		if route.Denial != "" {
			parts = append(parts, "denied="+route.Denial)
		}
	}
	if len(route.Prefer) > 0 {
		parts = append(parts, "prefer="+strings.Join(route.Prefer, "+"))
	}
	if route.MinQuality != "" {
		parts = append(parts, "min_quality="+route.MinQuality)
	}
	return strings.Join(parts, " ")
}

// cmsQualityFromRemarks extracts the quality token a CMS remarks field advertises
// ("更新至16集", "4K", "1080P"). Unknown stays empty; it is a hint, not a fact.
func cmsQualityFromRemarks(remarks string) string {
	upper := strings.ToUpper(remarks)
	switch {
	case strings.Contains(upper, "2160"), strings.Contains(upper, "4K"):
		return "2160p"
	case strings.Contains(upper, "1080"):
		return "1080p"
	case strings.Contains(upper, "720"):
		return "720p"
	default:
		return ""
	}
}

// expectedEpisodes resolves the season's expected episode list from TMDB and
// writes it into the episode table. When TMDB cannot say how many episodes the
// show has — no client wired, API key missing, season not announced yet — it
// falls back to a single S01E01, so a deployment without TMDB keeps working
// while the note / problem line says the count is unknown: a documented
// degradation, not a silent one. The second return value reports whether the
// list came from TMDB; the episode list is never empty.
func (f *autoSourceFinder) expectedEpisodes(ctx context.Context, title *registry.Title, season int, problems, notes *[]string) (episodes []tmdb.Episode, verified bool) {
	fallback := []tmdb.Episode{{Number: 1}}
	if f.episodeList == nil || title == nil || title.TMDBID <= 0 {
		return fallback, false
	}
	if !strings.EqualFold(strings.TrimSpace(title.MediaType), "tv") {
		// A movie has no season to list. Asking TMDB for /tv/{id}/season/1 would
		// 404 once per movie per round; the single-episode fallback stands.
		return fallback, false
	}

	episodes, err := f.episodeList.EpisodesOfSeason(ctx, title.TMDBID, season)
	if err != nil {
		message := fmt.Sprintf("tmdb: season %d lookup failed, using episode 1 only: %v", season, err)
		*problems = append(*problems, message)
		if f.warnf != nil {
			f.warnf("%s", message)
		}
		return fallback, false
	}
	if len(episodes) == 0 {
		message := fmt.Sprintf("tmdb: season %d has no episode list, using episode 1 only", season)
		*notes = append(*notes, message)
		if f.warnf != nil {
			f.warnf("%s", message)
		}
		return fallback, false
	}

	return f.registerEpisodes(ctx, title, season, episodes, problems, notes), true
}

func (f *autoSourceFinder) registerEpisodes(ctx context.Context, title *registry.Title, season int, episodes []tmdb.Episode, problems, notes *[]string) []tmdb.Episode {
	expected := episodes
	if f.maxEpisodes > 0 && len(episodes) > f.maxEpisodes {
		expected = episodes[:f.maxEpisodes]
		message := fmt.Sprintf("%s: TMDB lists %d episodes, limits.max_episodes_per_title=%d, capped at %d of %d episodes (first %d only, mark the rest missing)",
			autoDisplayName(title), len(episodes), f.maxEpisodes, f.maxEpisodes, len(episodes), f.maxEpisodes)
		*notes = append(*notes, message)
		if f.warnf != nil {
			f.warnf("%s", message)
		}
	}

	if f.backfill != nil {
		for _, episode := range episodes {
			e := f.backfill.episodes[episode.Number]
			if date := normalizedEpisodeAirDate(episode.AirDate); date != "" {
				e.AirDate = &date
			}
			f.backfill.episodes[episode.Number] = e
		}
	}
	if f.episodeRows != nil {
		written := 0
		for i, episode := range episodes {
			row := &registry.Episode{TMDBID: title.TMDBID, Season: season, Episode: episode.Number}
			dateOnly := false
			if p := f.backfill; p != nil {
				existing := p.episodes[episode.Number].Episode != 0
				if p.withdrawn[episode.Number] && !existing {
					continue
				}
				if date := normalizedEpisodeAirDate(episode.AirDate); date != "" {
					row.AirDate = &date
				}
				dateOnly = existing && p.skip(episode.Number) != ""
				if dateOnly && row.AirDate == nil {
					continue
				}
			}
			state := store.EpisodeStateDiscovered
			if !dateOnly {
				if f.backfill != nil && f.backfill.have[episode.Number] {
					state = store.EpisodeStateMaterialized
				} else if i >= len(expected) {
					state = store.EpisodeStateMissing
				}
				row.State = episodeRowStatePtr(state)
				if name := strings.TrimSpace(episode.Name); name != "" {
					row.Name = &name
				}
				if episode.RuntimeMinutes > 0 {
					row.RuntimeMinutes = &episode.RuntimeMinutes
				}
			}
			err := f.episodeRows.UpsertEpisode(ctx, row)
			if err == nil && state == store.EpisodeStateMissing {
				// Upsert preserves existing state. Advance marks unattempted rows
				// missing while retaining progress on sourced or materialized rows.
				err = f.episodeRows.AdvanceEpisodeState(ctx, title.TMDBID, season, episode.Number, state)
			}
			if err != nil {
				*problems = append(*problems, fmt.Sprintf("write episode rows for %s: %v",
					lifecycle.EpisodeRef{Season: season, Episode: episode.Number}, err))
				break
			}
			written++
		}
		if written > 0 {
			*notes = append(*notes, fmt.Sprintf("registered %d episodes (S%02d)", written, season))
		}

		if f.backfill != nil {
			return expected
		}
		refreshed := refreshEpisodeAirDates(ctx, f.episodeRows, title.TMDBID, season, episodes,
			airDateRefreshOptions{Limit: airDateRefreshLimit, Apply: true})
		if refreshed.Filled > 0 {
			*notes = append(*notes, fmt.Sprintf("updated %d air dates (S%02d)",
				refreshed.Filled, season))
		}
		if refreshed.Deferred > 0 {
			*notes = append(*notes, fmt.Sprintf("deferred %d air dates beyond budget %d",
				refreshed.Deferred, airDateRefreshLimit))
		}
		if refreshed.WithoutDate > 0 {
			*notes = append(*notes, fmt.Sprintf("TMDB omitted %d air dates, date matching unavailable for those episodes",
				refreshed.WithoutDate))
		}
		for _, message := range refreshed.Errors {
			*problems = append(*problems, "update episode air dates: "+message)
		}
	}
	return expected
}

// airDateRefreshLimit bounds how many episode rows one round fills with a
// broadcast date (the variety-show date coordinate).
//
// It is deliberately a separate budget, not limits.max_episodes_per_title: the
// cap decides how many episodes a round *materializes*, while the date refresh
// decides how many rows it *annotates*. Reusing the cap would leave an old
// library's episodes 61..N without dates — exactly the episodes whose strm files
// already exist and whose playback needs the coordinate. 400 rows is a few
// hundred local UPDATEs against an already-fetched TMDB list, so it costs no
// extra network and stays bounded on a 828-episode variety show.
const airDateRefreshLimit = 400

// normalizedEpisodeAirDate is the one place a TMDB date becomes the persisted
// shape. tmdb says "2015-10-10"; the registry stores "20151010" (the same form
// cms.ParseEpisodeName reports), and an unusable value is dropped rather than
// stored, because the locator would compare it as a string.
func normalizedEpisodeAirDate(raw string) string {
	value, ok := cms.NormalizeAirDate(raw)
	if !ok {
		return ""
	}
	return value
}

// refreshEpisodeAirDates annotates one season's episode rows with their
// broadcast date (the variety-show date coordinate).
//
// It is the on-demand half of the coordinate: `rk episode dates` and `rk auto`
// both call it, so a library written before the column existed can be filled in
// without a materialization round. episodes is an already-fetched TMDB list (the
// caller owns the request budget); rows beyond airDateRefreshLimit are left for
// the next call, which is why the result says how many are still missing. A row
// that does not exist yet is created as `discovered` with only the date — the
// episode table is "what this show should have", and knowing when it aired is
// enough to register it.
func refreshEpisodeAirDates(ctx context.Context, table airDateStore, tmdbID int64, season int, episodes []tmdb.Episode, opts airDateRefreshOptions) airDateRefreshResult {
	result := airDateRefreshResult{}
	limit := opts.Limit
	if limit <= 0 {
		limit = airDateRefreshLimit
	}
	for _, episode := range episodes {
		airDate := normalizedEpisodeAirDate(episode.AirDate)
		if airDate == "" || episode.Number <= 0 {
			result.WithoutDate++
			continue
		}
		// Idempotency: a row that already carries this date is not rewritten, so
		// the report means "rows this call changed" and a re-run says 0 changed
		// instead of pretending to have repaired the same rows again.
		existing, readErr := table.EpisodeAirDate(ctx, tmdbID, season, episode.Number)
		if readErr != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v",
				lifecycle.EpisodeRef{Season: season, Episode: episode.Number}, readErr))
			continue
		}
		if existing == airDate {
			result.Unchanged++
			continue
		}
		if result.Filled >= limit {
			result.Deferred++
			continue
		}
		if !opts.Apply {
			// Dry run (`rk episode dates` without --apply): report what would be
			// written without touching the row.
			result.Filled++
			result.DryRun = true
			continue
		}
		row := &registry.Episode{
			TMDBID:  tmdbID,
			Season:  season,
			Episode: episode.Number,
			AirDate: &airDate,
			State:   episodeRowStatePtr(store.EpisodeStateDiscovered),
		}
		if err := table.UpsertEpisode(ctx, row); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v",
				lifecycle.EpisodeRef{Season: season, Episode: episode.Number}, err))
			continue
		}
		result.Filled++
	}
	return result
}

// airDateRefreshOptions is the refresh's budget and side-effect switch. Limit is
// per title and per call; Apply=false makes the whole thing a report.
type airDateRefreshOptions struct {
	Limit int
	Apply bool
}

// airDateStore is the slice of the store the date refresh needs: read the current
// value (so a re-run changes nothing) and write the new one. *store.Store is the
// only implementation; keeping it here instead of widening episodeTableStore
// means the source finder's narrower interface stays narrow.
type airDateStore interface {
	episodeTableStore
	EpisodeAirDate(ctx context.Context, tmdbID int64, season, episode int) (string, error)
}

// airDateRefreshResult is what one refresh did, in the shape both the round log
// and `rk episode dates --json` report.
type airDateRefreshResult struct {
	// Filled counts rows written (inserted or updated) this call.
	Filled int `json:"filled"`
	// Deferred counts episodes with a date that the limit pushed to a later call.
	Deferred int `json:"deferred"`
	// WithoutDate counts TMDB episodes that carry no air_date (unaired, or TMDB
	// does not say); they cannot be located by date and stay unknown.
	WithoutDate int `json:"without_date"`
	// Errors are per-episode write failures, reported instead of swallowed.
	Errors []string `json:"errors,omitempty"`
	// Unchanged counts rows that already carried the date (a re-run).
	Unchanged int `json:"unchanged,omitempty"`
	// DryRun marks a report that did not write (Filled counts would-be rows).
	DryRun bool `json:"dry_run,omitempty"`
}

// cmsEpisodeSources scores every episode against the sites that can serve it and
// returns one SourceCandidate per episode.
//
// Different episodes may come from different sites: a site that carries 1–10 and
// another that carries 8–16 combine into a full season, which is the whole point
// of aggregating across sites. The locator is siteKey|vodID and the strm records
// ep=N, so playback resolves each episode independently.
func (f *autoSourceFinder) cmsEpisodeSources(
	ctx context.Context,
	req lifecycle.SourceRequest,
	hits []cmsSearchHit,
	episodes []tmdb.Episode,
	season int,
	now int64,
	notes, problems *[]string,
) []lifecycle.SourceCandidate {
	name := autoDisplayName(req.Title)
	year := req.Year
	if year == 0 {
		year = autoTitleYear(req.Title)
	}
	query := selector.Query{
		Title: name,
		Year:  year,
		Area:  selector.AreaForOrigin(autoOrigin(req.Title)),
		// The broadcast years of the episodes this round wants. TMDB's season
		// list is already in hand, so a long-running show's current
		// season is accepted on evidence; without dates the year anchor stays the
		// premiere year and a later CMS entry is refused instead of guessed.
		TargetYears: targetYearsOfEpisodes(episodes),
	}

	if season > 1 && f.backfill != nil {
		titles := play.SeasonSearchTitles(name, season)
		if len(titles) > 0 {
			query.Title, query.Aliases = titles[0], titles[1:]
		}
	}
	numbers := make([]int, 0, len(episodes))
	for _, episode := range episodes {
		if episode.Number > 0 {
			numbers = append(numbers, episode.Number)
		}
	}
	if len(numbers) == 0 {
		numbers = []int{1}
	}
	// The TMDB count caps every site: a site claiming 40 episodes of a 16-episode
	// show is advertising a different edit, not more episodes.
	tmdbTotal := len(numbers)
	if f.backfill != nil {
		tmdbTotal = max(tmdbTotal, numbers[len(numbers)-1])
	}

	// §2.4: how many episodes each site entry really carries. Unverified counts
	// degrade to the TMDB total with a loud warning instead of failing.
	type scoredHit struct {
		hit      cmsSearchHit
		capacity int
	}
	scored := make([]scoredHit, 0, len(hits))
	for _, hit := range hits {
		capacity, verified := cmsEpisodeCapacity(hit.item, tmdbTotal)
		if !verified {
			message := fmt.Sprintf("%s|%d unknown episode count (vod_remarks=%q, no play_url episodes), using TMDB count %d",
				hit.site.Key, hit.item.VodID, hit.item.VodRemarks, tmdbTotal)
			*notes = append(*notes, message)
			if f.warnf != nil {
				f.warnf("%s", message)
			}
		}
		scored = append(scored, scoredHit{hit: hit, capacity: capacity})
	}

	type pick struct {
		hit     cmsSearchHit
		score   int
		reasons []string
	}
	chosen := make(map[int]pick, len(numbers))
	var missing []int
	var firstSelectionErr error
	for _, number := range numbers {
		if f.backfill != nil && f.backfill.skip(number) != "" {
			continue
		}
		pool := make([]selector.Candidate, 0, len(scored))
		poolHits := make([]cmsSearchHit, 0, len(scored))
		for _, site := range scored {
			if site.capacity < number {
				continue // this site does not carry that episode yet
			}
			pool = append(pool, cmsSelectCandidate(site.hit))
			poolHits = append(poolHits, site.hit)
		}
		if len(pool) == 0 {
			missing = append(missing, number)
			continue
		}
		// Rank, not Pick: the question per episode is "which of these sites should
		// serve it", and two sites carrying the same show are a normal, healthy
		// state — refusing to choose between them (Pick's require_unique) would
		// throw away the episode. Rank still applies every filter and the minimum
		// score, and its order is score first, so the best site wins and a tie is
		// broken deterministically by sources.yaml order. A genuinely wrong entry
		// (the 第二季 that is really a different show) loses on title tier, and an
		// episode nobody carries has an empty pool and is skipped below.
		rows, selErr := selector.Rank(pool, query, f.selection)
		if selErr != nil {
			// One table per distinct failure is enough: 16 identical copies of the
			// same "季不同" table would bury the detail.
			if firstSelectionErr == nil {
				firstSelectionErr = selErr
			}
			missing = append(missing, number)
			continue
		}
		if len(rows) == 0 {
			missing = append(missing, number)
			continue
		}
		winner := rows[0]
		chosen[number] = pick{hit: poolHits[winner.Index], score: winner.Score, reasons: winner.Reasons}
	}

	if firstSelectionErr != nil {
		// Loud, and kept in Detail / the no_source payload: a title with no
		// acceptable CMS entry must not silently look like "no results"; the
		// error text carries the scored table.
		*problems = append(*problems, "cms: "+firstSelectionErr.Error())
	}

	sources := make([]lifecycle.SourceCandidate, 0, len(chosen))
	topScore := -1
	var topReasons []string
	for _, number := range numbers {
		pick, ok := chosen[number]
		if !ok {
			continue
		}
		episode, chosenSeason := number, season
		alive, checkedAt, priority := true, now, pick.score
		sources = append(sources, lifecycle.SourceCandidate{
			Kind:      "cms",
			Quality:   cmsQualityFromRemarks(pick.hit.item.VodRemarks),
			Locator:   pick.hit.site.Key + "|" + strconv.FormatInt(pick.hit.item.VodID, 10),
			Season:    &chosenSeason,
			Episode:   &episode,
			Alive:     &alive,
			Priority:  &priority,
			CheckedAt: &checkedAt,
		})
		if pick.score > topScore {
			topScore, topReasons = pick.score, pick.reasons
		}
		if f.episodeRows != nil {
			if markErr := f.episodeRows.AdvanceEpisodeState(ctx, req.Title.TMDBID, season, number, store.EpisodeStateSourced); markErr != nil && !errors.Is(markErr, store.ErrNotFound) {
				*notes = append(*notes, fmt.Sprintf("mark S%02dE%02d sourced: %v", season, number, markErr))
			}
		}
	}

	if len(sources) > 0 {
		*notes = append(*notes, fmt.Sprintf("CMS selected %d/%d episodes from %s, best score=%d (%s)",
			len(sources), len(numbers), cmsEpisodeSummary(sources),
			topScore, candidateReasonText(topReasons)))
	}
	if len(missing) > 0 {
		sort.Ints(missing)
		message := fmt.Sprintf("%s: no eligible source for episodes %s, continuing",
			name, formatEpisodeNumbers(missing))
		*notes = append(*notes, message)
		if f.warnf != nil && f.backfill == nil {
			f.warnf("%s", message)
		}
		if f.episodeRows != nil {
			for _, number := range missing {
				// ErrNotFound means TMDB never gave an expected list (the fallback
				// path), so there is no episode row to mark: not a problem.
				if markErr := f.episodeRows.AdvanceEpisodeState(ctx, req.Title.TMDBID, season, number, store.EpisodeStateMissing); markErr != nil && !errors.Is(markErr, store.ErrNotFound) {
					*notes = append(*notes, fmt.Sprintf("mark S%02dE%02d missing: %v", season, number, markErr))
				}
			}
		}
	}
	return sources
}

// cmsEpisodeCapacity reports how many episodes one CMS entry can actually serve,
// capped by tmdbTotal.
//
// Two independent witnesses are available and the smaller one wins, because
// either can be stale in the direction that hurts:
//
//   - vod_remarks says "更新至8集" but the play URLs carry 16 → 8 matters, the
//     site does not consider the rest released;
//   - vod_remarks says "全16集" but the play URLs carry 8 → 8 matters, ep 9
//     would 404 at playback time.
//
// verified=false means neither witness carried a number; the caller then uses the
// TMDB total and warns, never 0.
func cmsEpisodeCapacity(item cms.Item, tmdbTotal int) (capacity int, verified bool) {
	fromRemarks, remarksOK := cms.EpisodeCountFromRemarks(item.VodRemarks)
	fromPlay := cms.MaxEpisodes(cms.ParseLines(item.PlayFrom, item.PlayURL))

	switch {
	case remarksOK && fromPlay > 0:
		capacity, verified = minIntValue(fromRemarks, fromPlay), true
	case remarksOK:
		capacity, verified = fromRemarks, true
	case fromPlay > 0:
		capacity, verified = fromPlay, true
	default:
		capacity, verified = tmdbTotal, false
	}
	if tmdbTotal > 0 && (capacity <= 0 || capacity > tmdbTotal) {
		capacity = tmdbTotal
	}
	if capacity < 0 {
		capacity = 0
	}
	return capacity, verified
}

// cmsEpisodeSummary renders which site serves which episodes, e.g.
// "siteA×10(1-10), siteB×6(11-16)". It is the one-line answer to "did the
// episodes really come from more than one site?" in Detail / the no_source
// payload.
func cmsEpisodeSummary(sources []lifecycle.SourceCandidate) string {
	bySite := make(map[string][]int)
	for _, source := range sources {
		if source.Episode == nil {
			continue
		}
		site, _, ok := parseCMSLocator(&source.Locator)
		if !ok {
			continue
		}
		bySite[site] = append(bySite[site], *source.Episode)
	}
	sites := make([]string, 0, len(bySite))
	for site := range bySite {
		sites = append(sites, site)
	}
	sort.Strings(sites)
	parts := make([]string, 0, len(sites))
	for _, site := range sites {
		episodes := bySite[site]
		sort.Ints(episodes)
		parts = append(parts, fmt.Sprintf("%s×%d(%s)", site, len(episodes), formatEpisodeNumbers(episodes)))
	}
	return strings.Join(parts, ", ")
}

// formatEpisodeNumbers renders a sorted episode list compactly: "1-10" for a
// run, "1,3,5-7" for a gapped one.
func formatEpisodeNumbers(episodes []int) string {
	if len(episodes) == 0 {
		return ""
	}
	runs := make([]string, 0, len(episodes))
	start, previous := episodes[0], episodes[0]
	flush := func() {
		if start == previous {
			runs = append(runs, strconv.Itoa(start))
			return
		}
		runs = append(runs, strconv.Itoa(start)+"-"+strconv.Itoa(previous))
	}
	for _, number := range episodes[1:] {
		if number == previous+1 {
			previous = number
			continue
		}
		flush()
		start, previous = number, number
	}
	flush()
	return strings.Join(runs, ",")
}

// minIntValue returns the smaller of two ints.
func minIntValue(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var (
	errStrmPathsOccupied = errors.New("target occupied, no overwrite")
	errStrmPreflight     = errors.New("L0 preflight failed")
	errStrmVerification  = errors.New("L1 stable URL verification failed")
	errStrmValidation    = errors.New("L0/L1 validation failed")
	errStrmRoot          = errors.New("media root unavailable")
	errStrmPublish       = errors.New("write strm")
	errStrmNoSource      = errors.New("no materializable source")
)

// autoMaterializer writes CMS sources into the media library as strm files.
//
// Only kind=cms is materializable today: a pan link needs the transfer step
// (quark-auto-save, not deployed) and a torrent needs a finished download. Rather
// than advancing those titles to Materialized without a file, it returns an
// error, which the engine reports as a blocked step and the report counts as
// failed.
type autoMaterializer struct {
	backfill  *backfillPlan
	mediaRoot string
	serveURL  writeSetting
	// episodeBatch caps how many strm files one call writes. 0 =
	// no cap. A capped call reports the episodes it did not reach through
	// MaterializeResult.Remaining, which keeps the title in Sourced for the next
	// round instead of marking a half-written season Materialized.
	episodeBatch int
	// episodeRows marks the episode table as materialized. nil is
	// valid: the file write does not depend on it.
	episodeRows episodeTableStore
	// maxEpisodes is limits.max_episodes_per_title (the one hard
	// ceiling). 0 = no cap. The finder already trimmed the requested episodes;
	// this field only lets the Detail say "capped at 60 of 828 episodes" by
	// reading the real total from the episode table (which keeps every episode,
	// tail as missing).
	maxEpisodes int
	// sites is the alive CMS site table of the current sources.yaml (L0). A
	// locator naming a site that is no longer here would be written as a
	// dead reference: production had 29 such strm files after a site was removed
	// from the config. nil means "not wired" (a hand-built materializer), which
	// skips the check instead of rejecting every episode.
	sites map[string]struct{}
	// verifier is the L1 structural check. nil means the check is
	// off (rules.yaml verify.before_write: false): the file is written and
	// artifact.verified_at stays NULL.
	verifier episodeVerifier
	// verifyConcurrency caps how many L1 checks run at once. 0 = 1 so a
	// hand-built materializer can never fan out by accident.
	verifyConcurrency int
	strmPolicy        libraryfile.StrmPolicy
	exclusiveCreate   bool
	// rootGuard is the planned root identity when the caller has one. It is
	// re-checked after L1 and before every publish, so a mount swapped during the
	// network check cannot receive a file.
	rootGuard *libraryfile.RootGuard
	warnf     func(format string, args ...any)
	// infof reports the L1 cost summary (count, elapsed, median). nil is valid.
	infof func(format string, args ...any)
}

// autoWithdrawnSet indexes the request's withdrawn episodes for the job filter.
func autoWithdrawnSet(refs []lifecycle.EpisodeRef) map[lifecycle.EpisodeRef]struct{} {
	if len(refs) == 0 {
		return nil
	}
	set := make(map[lifecycle.EpisodeRef]struct{}, len(refs))
	for _, ref := range refs {
		ref.Name = ""
		set[ref] = struct{}{}
	}
	return set
}

// episodeVerifier is the L1 structural check: "would /hls serve a real playlist
// for this episode?". *playEpisodeVerifier implements it, so the write-time
// judgment cannot drift from the play-time one.
type episodeVerifier interface {
	// Verify checks playlist structure for the recorded CMS source and episode.
	Verify(ctx context.Context, tmdbID int64, siteKey string, vodID int64, season, ep int) (time.Duration, error)
}

// stableEpisodeVerifier is the L1 check for a strm that names the work
// (the address the player really requests). A verifier that implements it is
// preferred: it proves the aggregate entry can resolve and play the episode,
// while the site/vod form can only prove that one site's line answers.
type stableEpisodeVerifier interface {
	VerifyStable(ctx context.Context, title *registry.Title, season, ep int) (time.Duration, error)
}

// playEpisodeVerifier is the production adapter: internal/play resolution plus
// the documented m3u8 judgment (`Parse` requires #EXTM3U as the first tag).
type playEpisodeVerifier struct {
	server *play.Server
	sites  map[string]cms.Config
	// airDates is the same registry lookup the player uses, kept here so Verify
	// can resolve the coordinate before handing it to the locator.
	airDates play.EpisodeAirDateLookup
}

// newPlayEpisodeVerifier builds the verifier from the alive cms[] rows of
// sources.yaml. The site table is the same one /hls resolves against, so a
// verification cannot pass against a site the server does not serve.
func newPlayEpisodeVerifier(sites []config.CMSSource, selection *selector.Rules, playback config.PlaybackRules, airDates play.EpisodeAirDateLookup, purpose cms.Purpose) *playEpisodeVerifier {
	table := make(map[string]cms.Config, len(sites))
	list := make([]cms.Config, 0, len(sites))
	for _, site := range sites {
		if !site.Alive || len(site.EndpointList()) == 0 {
			continue
		}
		cfg := cmsConfigFromSite(site)
		table[site.Key] = cfg
		list = append(list, cfg)
	}
	server := play.NewServer(nil)
	server.CMSPurpose = purpose
	server.Sites = list
	server.Selection = selection
	server.Playback = playback
	// Same coordinate source as the player's request: the write-time check must
	// locate date-named variety-show lines with the persisted date, not with a guess.
	server.EpisodeAirDate = airDates
	return &playEpisodeVerifier{server: server, sites: table, airDates: airDates}
}

// Verify locates the registered coordinate using the selected source.
func (v *playEpisodeVerifier) Verify(ctx context.Context, tmdbID int64, siteKey string, vodID int64, season, ep int) (time.Duration, error) {
	cfg, ok := v.sites[siteKey]
	if !ok {
		return 0, fmt.Errorf("site %q is not enabled in sources.yaml cms[]", siteKey)
	}
	airDate := ""
	if v.airDates != nil && tmdbID > 0 {
		if date, err := v.airDates(ctx, tmdbID, season, ep); err == nil {
			airDate = date
		}
	}
	return v.server.VerifyEpisodePlaylist(ctx, cfg, vodID, season, ep, airDate)
}

func (m *autoMaterializer) strmContent(title *registry.Title, job materializeJob) string {
	return buildStableStrmURL(m.serveURL.Value, title.TMDBID, title.MediaType, job.ref.Season, job.ref.Episode)
}

// stableCheckIndex returns the index of the one job whose L1 check runs through
// the stable address, or -1 when no stable check applies.
//
// Every strm names /hls?tmdb=&type=&season=&ep=, so L1 must prove
// that address can resolve — not only that one site's line answers. Doing that
// per episode would mean one CMS list search per episode per site (the source
// step already searches once per site); the aggregate address differs between
// episodes by the ep coordinate. The first job checks the aggregate path;
// others use a single-site probe unless it or the first job fails, when each
// affected episode is checked through the aggregate resolver before writing.
func (m *autoMaterializer) stableCheckIndex(jobs []materializeJob) int {
	if len(jobs) == 0 {
		return -1
	}
	if _, ok := m.verifier.(stableEpisodeVerifier); !ok {
		return -1
	}
	return 0
}

// VerifyStable implements stableEpisodeVerifier: one full stable selection for
// (title, season, ep), i.e. exactly what /hls?tmdb= will do when the TV asks for
// this episode.
func (v *playEpisodeVerifier) VerifyStable(ctx context.Context, title *registry.Title, season, ep int) (time.Duration, error) {
	started := time.Now()
	selected, err := v.server.SelectStable(ctx, workRefFromTitle(title), season, ep)
	if err != nil {
		return time.Since(started), err
	}
	if selected == nil {
		return time.Since(started), fmt.Errorf("stable selection returned no line")
	}
	return time.Since(started), nil
}

// cmsSiteKeys is the set of site keys a strm may reference: the alive cms[]
// rows. A site kept in the document with alive: false is deliberately excluded —
// loadPlaySites drops it too, so a strm pointing at it would 404 on the TV.
func cmsSiteKeys(sites []config.CMSSource) map[string]struct{} {
	keys := make(map[string]struct{}, len(sites))
	for _, site := range sites {
		if !site.Alive || strings.TrimSpace(site.Key) == "" {
			continue
		}
		keys[site.Key] = struct{}{}
	}
	return keys
}

// parseCMSLocator splits "siteKey|vodID".
func parseCMSLocator(locator *string) (string, int64, bool) {
	if locator == nil {
		return "", 0, false
	}
	parts := strings.SplitN(strings.TrimSpace(*locator), "|", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", 0, false
	}
	vodID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || vodID <= 0 {
		return "", 0, false
	}
	return parts[0], vodID, true
}

// Materialize implements lifecycle.Materializer.
//
// one strm per episode. req.Episodes is the exact list the engine
// wants written (the per-episode source rows minus the episodes that already
// have an artifact), and req.Existing is what must not be touched again — a
// rewritten file gets a new mtime, which makes 飞牛 rescan the whole show for
// nothing (§2.6).
func (m *autoMaterializer) Materialize(ctx context.Context, req lifecycle.MaterializeRequest) (*lifecycle.MaterializeResult, error) {
	result := &lifecycle.MaterializeResult{}
	name := autoDisplayName(req.Title)
	year := autoTitleYear(req.Title)
	yearText := ""
	if year > 0 {
		yearText = strconv.Itoa(year)
	}
	dir := filepath.Join(m.mediaRoot, "tv", mediaDirName(name, yearText))
	now := time.Now().Unix()
	var skipped []string

	// One source per episode: req.Sources is ordered by priority
	// (lifecycle.advanceSourced), so the first row for an episode wins. Different
	// episodes may legitimately point at different sites — that is the multi-site
	// aggregation the source step produces.
	byEpisode := make(map[lifecycle.EpisodeRef]materializeJob)
	cmsRows := 0
	for _, source := range req.Sources {
		kind := ""
		if source.Kind != nil {
			kind = strings.TrimSpace(*source.Kind)
		}
		if kind != "cms" {
			skipped = append(skipped, firstNonEmptyString(kind, "unknown"))
			continue
		}
		siteKey, vodID, ok := parseCMSLocator(source.Locator)
		if !ok {
			skipped = append(skipped, "cms with malformed locator")
			continue
		}
		if source.Season == nil || *source.Season <= 0 || source.Episode == nil || *source.Episode <= 0 {
			skipped = append(skipped, "cms without episode coordinates")
			continue
		}
		cmsRows++
		ref := lifecycle.EpisodeRef{Season: *source.Season, Episode: *source.Episode}
		if _, dup := byEpisode[ref]; dup {
			continue
		}
		byEpisode[ref] = materializeJob{ref: ref, siteKey: siteKey, vodID: vodID}
	}
	if cmsRows == 0 {
		sort.Strings(skipped)
		return result, fmt.Errorf("%w (cms only; got %s): pan transfer is not implemented and bt needs a finished download", errStrmNoSource,
			firstNonEmptyString(strings.Join(skipped, ","), "none"))
	}

	existing := make(map[lifecycle.EpisodeRef]struct{}, len(req.Existing))
	for _, ref := range req.Existing {
		existing[ref] = struct{}{}
	}

	// jobs is the ordered work list. The engine already removed episodes that
	// have an artifact row; re-checking here keeps a hand-built request (and a
	// race with another writer) from rewriting a file.
	jobs := make([]materializeJob, 0, len(req.Episodes))
	for _, ref := range req.Episodes {
		if _, done := existing[ref]; done {
			continue
		}
		source, ok := byEpisode[ref]
		if !ok {
			skipped = append(skipped, ref.String()+" has no cms source")
			continue
		}
		jobs = append(jobs, source)
	}

	// the engine already removed withdrawn episodes from req.Episodes,
	// but a marker written since the engine's snapshot can still leave one in
	// jobs. Filter them before L0/L1 so nothing is probed or written for a
	// withdrawn coordinate.
	if withdrawn := autoWithdrawnSet(req.Withdrawn); len(withdrawn) > 0 || req.StillWithdrawn != nil {
		kept := jobs[:0]
		for _, job := range jobs {
			if _, skip := withdrawn[job.ref]; skip {
				result.Withdrawn = append(result.Withdrawn, job.ref)
				continue
			}
			if req.StillWithdrawn != nil {
				blocked, err := req.StillWithdrawn(job.ref.Season, job.ref.Episode)
				if err != nil {
					return result, fmt.Errorf("withdrawal guard for %s: %w", job.ref, err)
				}
				if blocked {
					result.Withdrawn = append(result.Withdrawn, job.ref)
					continue
				}
			}
			kept = append(kept, job)
		}
		jobs = kept
	}

	if m.episodeBatch > 0 && len(jobs) > m.episodeBatch {
		// Report what this call is not writing; the engine turns Remaining > 0
		// into "stay Sourced" so the next round continues (§2.6).
		result.Remaining = len(jobs) - m.episodeBatch
		jobs = jobs[:m.episodeBatch]
	}

	// L0 static checks, cost 0, before anything touches the disk.
	// serve_url is a whole-target property: if it is loopback, every strm this
	// round would be a dead reference, so it fails the call instead of writing a
	// single file. The title stays in Sourced (the engine reports a blocked step;
	// nothing marks it Failed), exactly like a failed source lookup.
	if len(jobs) > 0 {
		if name == "" || req.Title.TMDBID <= 0 {
			return result, fmt.Errorf("%w: L0 requires a TMDB ID and searchable title", errStrmPreflight)
		}
		if !m.serveURL.Valid {
			result.Detail = "L0 validation failed, nothing written: " + m.serveURL.Reason
			return result, fmt.Errorf("%w: %s", errStrmPreflight, m.serveURL.rejection("auto"))
		}
	}
	var rejected []string
	if len(jobs) > 0 {
		upperBound := m.seasonUpperBound(ctx, req)
		kept := jobs[:0]
		for _, job := range jobs {
			reason := m.l0Reason(job.ref, job.siteKey, upperBound)
			if reason == "" {
				kept = append(kept, job)
				continue
			}
			if m.backfill != nil {
				m.backfill.record(job.ref.Episode, "unverified", reason)
			}
			rejected = append(rejected, job.ref.String()+" "+reason)
			result.Unverified = append(result.Unverified, job.ref)
			m.markEpisodeUnverified(ctx, req.Title.TMDBID, job.ref)
		}
		jobs = kept
	}

	guard := m.rootGuard
	if len(jobs) > 0 && guard == nil {
		var err error
		guard, err = libraryfile.NewRootGuard(m.mediaRoot)
		allowNewRoot := !m.exclusiveCreate && !req.Exclusive && m.strmPolicy.ZeroModeRoot != m.mediaRoot && errors.Is(err, os.ErrNotExist)
		if err != nil && !allowNewRoot {
			return result, fmt.Errorf("%w: %w", errStrmRoot, err)
		}
	}

	// L1 structural check, before the first file is written. Every
	// remaining episode is resolved through internal/play (the same path /hls
	// uses) and the playlist must parse as HLS. Failures are collected, not fatal
	// for the other episodes: one dead site must not cost the whole season.
	l1 := m.verifyJobs(ctx, req.Title, jobs)
	if l1.rejected != nil {
		for _, failure := range l1.rejected {
			rejected = append(rejected, failure.ref.String()+" "+failure.reason)
			result.Unverified = append(result.Unverified, failure.ref)
			m.markEpisodeUnverified(ctx, req.Title.TMDBID, failure.ref)
		}
		jobs = l1.passed
	}

	// When every aggregate check fails, leave the batch unchanged and report the
	// failure; no individual episode was verified as playable.
	if l1.stableFailure != "" {
		for _, job := range jobs {
			result.Unverified = append(result.Unverified, job.ref)
		}
		// The episode rows keep their prior state (whatever it was — discovered,
		// sourced, or an earlier round's unverified; the forward-only state
		// machine never rewinds) even though every episode is now probed
		// individually before this branch: a total failure is usually
		// systemic (every site down, or the title unfindable), and painting the
		// whole season `unverified` from one outage would skew the counts without
		// per-episode information. The partial case is different:
		// each rejected episode there failed its own probe and is marked
		// `unverified` above — the write-time refusal meaning ("had a source row,
		// failed the write-time verification, no file written"). The title stays
		// Sourced either way, so the next round retries.
		result.Detail = "L1 playback verification failed, nothing written: " + l1.stableFailure
		return result, fmt.Errorf("%w: %s", errStrmVerification, l1.stableFailure)
	}

	if len(jobs) == 0 && len(rejected) > 0 {
		sort.Strings(rejected)
		reasons := summarizeRejections(rejected, 5)
		result.Detail = fmt.Sprintf("L0/L1 validation failed, none of %d episodes written: %s", len(rejected), reasons)
		return result, fmt.Errorf("%w, nothing written: %s", errStrmValidation, reasons)
	}

	sites := make(map[string]struct{})
	created := 0
	for _, job := range jobs {
		result.Failed = &job.ref
		if err := ctx.Err(); err != nil {
			return result, err
		}
		// Final guard immediately before the file exists on disk: the callback reads
		// the persisted marker, not the snapshot taken before the L1 probe. The
		// artifact INSERT is guarded as well, so the remaining window cannot create
		// a registered file.
		if req.StillWithdrawn != nil {
			blocked, guardErr := req.StillWithdrawn(job.ref.Season, job.ref.Episode)
			if guardErr != nil {
				return result, fmt.Errorf("withdrawal guard for %s: %w", job.ref, guardErr)
			}
			if blocked {
				result.Withdrawn = append(result.Withdrawn, job.ref)
				continue
			}
		}
		path := filepath.Join(dir, strmFileName(name, job.ref.Season, job.ref.Episode))
		if m.backfill != nil {
			reason, err := m.backfill.recheck(ctx, job.ref.Episode)
			if err != nil {
				return result, err
			}
			if reason != "" {
				m.backfill.record(job.ref.Episode, "skipped", "pre-write check: "+reason)
				continue
			}
			conflict, err := m.backfill.pathConflict(ctx, path)
			if err != nil {
				return result, err
			}
			if conflict {
				m.backfill.fail(job.ref.Episode, store.ErrArtifactConflict, false)
				continue
			}
		}
		content := m.strmContent(req.Title, job) + "\n"
		if guard == nil {
			if err := os.MkdirAll(m.mediaRoot, 0755); err != nil {
				return result, fmt.Errorf("%w: %w", errStrmRoot, err)
			}
			var err error
			guard, err = libraryfile.NewRootGuard(m.mediaRoot)
			if err != nil {
				return result, fmt.Errorf("%w: %w", errStrmRoot, err)
			}
		}
		outcome, err := m.strmPolicy.Create(guard, path, content)
		if err != nil {
			return result, fmt.Errorf("%w %q: %w", errStrmPublish, path, err)
		}
		if !outcome.Created {
			if m.backfill != nil {
				m.backfill.fail(job.ref.Episode, store.ErrArtifactConflict, false)
			}
			result.Refused = append(result.Refused, lifecycle.MaterializeRefusal{
				Episode: job.ref,
				Reason:  outcome.Reason + claimedBy(outcome.Existing),
			})
			continue
		}
		created++

		tmdbID := req.Title.TMDBID
		seasonCopy, episodeCopy := job.ref.Season, job.ref.Episode
		pathCopy := path
		kindCopy := "strm"
		writtenAt := now
		artifact := registry.Artifact{
			TMDBID:    &tmdbID,
			Season:    &seasonCopy,
			Episode:   &episodeCopy,
			Path:      &pathCopy,
			Kind:      &kindCopy,
			WrittenAt: &writtenAt,
		}
		if req.Title.MediaType == "movie" {
			artifact.Season = nil
			artifact.Episode = nil
		}
		if m.verifier != nil {
			// L1 passed for every remaining job (failures were filtered out
			// above), so "this plays" is recorded as a fact with a timestamp.
			verifiedAt := now
			artifact.VerifiedAt = &verifiedAt
		}
		if req.Register != nil {
			if err := req.Register(artifact); err != nil {
				return result, fmt.Errorf("%s published but registration failed: %w", job.ref, err)
			}
		} else {
			result.Artifacts = append(result.Artifacts, artifact)
		}
		sites[job.siteKey] = struct{}{}
	}
	result.Failed = nil

	siteList := make([]string, 0, len(sites))
	for site := range sites {
		siteList = append(siteList, site)
	}
	sort.Strings(siteList)

	if m.episodeRows != nil && m.backfill == nil {
		for _, ref := range req.Existing {
			if ref.Episode <= 0 {
				continue
			}
			if markErr := m.episodeRows.AdvanceEpisodeState(ctx, req.Title.TMDBID, ref.Season, ref.Episode, store.EpisodeStateMaterialized); markErr != nil && !errors.Is(markErr, store.ErrNotFound) && m.warnf != nil {
				m.warnf("mark %s materialized: %v", ref, markErr)
			}
		}
	}

	// Exclusive mode must never report an empty rebuild as success: if every
	// requested path was occupied, nothing was written and the caller has to see a
	// failure.
	requireCreation := m.exclusiveCreate || (!req.Exclusive && len(result.Refused) > 0)
	if requireCreation && len(jobs) > 0 && created == 0 && m.backfill == nil {
		reasons := make([]string, 0, len(result.Refused))
		for _, refusal := range result.Refused {
			reasons = append(reasons, refusal.Episode.String()+" "+refusal.Reason)
		}
		sort.Strings(reasons)
		result.Detail = fmt.Sprintf("nothing written (%d refused): %s", len(reasons),
			firstNonEmptyString(strings.Join(reasons, "; "), "unknown"))
		return result, fmt.Errorf("exclusive strm write wrote nothing: %s", result.Detail)
	}

	switch {
	case m.backfill != nil && created == 0:
		result.Done = true
		result.Detail = "no eligible episodes after recheck"
	case created > 0:
		result.Done = true
		result.Detail = fmt.Sprintf("strm written=%d refused=%d remaining=%d into %s from %s",
			created, len(result.Refused), result.Remaining, dir, strings.Join(siteList, ","))
	case result.Remaining > 0:
		// Only possible with a batch size of 0 episodes, which the caller cannot
		// produce; keep the shape honest anyway.
		result.Done = true
		result.Detail = fmt.Sprintf("nothing written this call, remaining=%d", result.Remaining)
	default:
		// Nothing left to write. Success only when every requested episode really
		// has a file already; otherwise the request names episodes this source set
		// cannot serve, which is a failure the round must report.
		pending := 0
		for _, ref := range req.Episodes {
			if _, done := existing[ref]; !done {
				pending++
			}
		}
		if pending > 0 || (len(req.Episodes) == 0 && len(existing) == 0) {
			if len(result.Refused) > 0 {
				return result, errStrmPathsOccupied
			}
			sort.Strings(skipped)
			return result, fmt.Errorf("nothing to materialize for %q (episodes=%d existing=%d skipped=%s)",
				name, pending, len(existing), firstNonEmptyString(strings.Join(skipped, ","), "none"))
		}
		result.Done = true
		result.Detail = fmt.Sprintf("nothing to write: %d episode(s) already materialized", len(existing))
	}
	if len(result.Refused) > 0 {
		reasons := make([]string, 0, len(result.Refused))
		for _, refusal := range result.Refused {
			reasons = append(reasons, refusal.Episode.String()+" "+refusal.Reason)
		}
		sort.Strings(reasons)
		result.Detail += fmt.Sprintf(", refused %d occupied paths without changing files or records: %s",
			len(reasons), summarizeRejections(reasons, 5))
	}
	if len(rejected) > 0 {
		sort.Strings(rejected)
		result.Detail += fmt.Sprintf(", validation refused %d episode(s) (no files written, status %s): %s",
			len(rejected), store.EpisodeStateUnverified, summarizeRejections(rejected, 5))
	}
	if summary := l1.summary(); summary != "" {
		result.Detail += "; " + summary
		if m.infof != nil {
			m.infof("%s: %s", name, summary)
		}
	}
	if extra := m.episodeTableSummary(ctx, req); extra != "" {
		result.Detail += "; " + extra
	}
	if capped := m.episodeCapSummary(ctx, req); capped != "" {
		result.Detail += "; " + capped
	}
	return result, nil
}

// claimedBy appends the coordinates of a pre-existing row/path to a refusal so
// an operator can see whether the occupying file is another episode's link.
func claimedBy(inspection libraryfile.Inspection) string {
	ownership := inspection.Ownership
	if ownership.Shape == libraryfile.ShapeStable && ownership.TMDBID > 0 {
		return fmt.Sprintf(" (occupied by tmdb=%d S%02dE%02d)", ownership.TMDBID, ownership.Season, ownership.Episode)
	}
	if inspection.Reason != "" {
		return "(" + inspection.Reason + ")"
	}
	return ""
}

// summarizeRejections keeps a Detail line readable when a whole season is
// refused: the first few reasons plus a count. Printing 60 or 828 full reasons
// would bury the one sentence an operator needs.
func summarizeRejections(rejected []string, limit int) string {
	if len(rejected) == 0 {
		return ""
	}
	if len(rejected) <= limit {
		return strings.Join(rejected, "; ")
	}
	return fmt.Sprintf("%s, %d failures total (first %d shown)",
		strings.Join(rejected[:limit], "; "), len(rejected), limit)
}

// materializeJob is one episode that is a candidate for writing: the resolved
// (site, vod) locator plus the episode it serves. Hoisted out of Materialize so
// the L0/L1 helpers below can name it.
type materializeJob struct {
	ref     lifecycle.EpisodeRef
	siteKey string
	vodID   int64
}

// seasonUpperBound is the local half of L0's "episode number is inside the CMS
// capacity" check. The true CMS capacity is min(remarks,
// play_url, TMDB) computed by the source step and re-checked by L1's
// cms.MaxEpisodes call; with zero network cost the best local upper bound is the
// episode table, which the source step filled from TMDB and marked the capped
// tail as missing. 0 means "unknown" and skips the check.
func (m *autoMaterializer) seasonUpperBound(ctx context.Context, req lifecycle.MaterializeRequest) int {
	if m.episodeRows == nil || req.Title == nil {
		return 0
	}
	reader, ok := m.episodeRows.(episodeTableLister)
	if !ok {
		return 0
	}
	season := 1
	for _, ref := range req.Episodes {
		if ref.Season > 0 {
			season = ref.Season
			break
		}
	}
	episodes, err := reader.ListEpisodes(ctx, req.Title.TMDBID, season, 0)
	if err != nil || len(episodes) == 0 {
		return 0
	}
	max := 0
	for _, episode := range episodes {
		if episode.Episode > max {
			max = episode.Episode
		}
	}
	return max
}

// l0Reason is the zero-cost static check of one episode. Empty means "write it".
// A rejected episode is skipped, not turned into a failed title: one dead site
// must not cost the rest of the season.
func (m *autoMaterializer) l0Reason(ref lifecycle.EpisodeRef, siteKey string, upperBound int) string {
	if m.sites != nil {
		if _, ok := m.sites[siteKey]; !ok {
			return fmt.Sprintf("site=%q is not enabled in sources.yaml cms[]", siteKey)
		}
	}
	if ref.Episode <= 0 {
		return fmt.Sprintf("invalid episode %d", ref.Episode)
	}
	if upperBound > 0 && ref.Episode > upperBound {
		return fmt.Sprintf("episode %d exceeds known season count %d",
			ref.Episode, upperBound)
	}
	return ""
}

// markEpisodeUnverified records the write-time refusal on the episode row.
// `unverified` is a forward move from `sourced` (the source existed, the file
// did not) and never overwrites `materialized`.
func (m *autoMaterializer) markEpisodeUnverified(ctx context.Context, tmdbID int64, ref lifecycle.EpisodeRef) {
	if m.episodeRows == nil || ref.Episode <= 0 {
		return
	}
	if err := m.episodeRows.AdvanceEpisodeState(ctx, tmdbID, ref.Season, ref.Episode, store.EpisodeStateUnverified); err != nil && !errors.Is(err, store.ErrNotFound) && m.warnf != nil {
		m.warnf("mark %s %s: %v", ref, store.EpisodeStateUnverified, err)
	}
}

// l1Failure is one episode L1 refused.
type l1Failure struct {
	ref    lifecycle.EpisodeRef
	reason string
}

// l1Result is the outcome of one verification pass over a materialize batch.
type l1Result struct {
	passed    []materializeJob
	rejected  []l1Failure
	durations []time.Duration
	checked   int
	elapsed   time.Duration
	// stableFailure reports that every episode in the batch failed its aggregate
	// verification. Individual episode failures are retained in rejected.
	stableFailure string
}

// verifyJobs runs L1 over the batch with a bounded number of parallel CMS
// requests (never fire dozens at once; the budget is
// rules.yaml verify.concurrency). It is a no-op when the check is off.
func (m *autoMaterializer) verifyJobs(ctx context.Context, title *registry.Title, jobs []materializeJob) l1Result {
	result := l1Result{passed: make([]materializeJob, 0, len(jobs))}
	if m.verifier == nil || len(jobs) == 0 {
		result.passed = jobs
		return result
	}
	concurrency := m.verifyConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	type outcome struct {
		duration time.Duration
		err      error
	}
	outcomes := make([]outcome, len(jobs))
	sem := make(chan struct{}, concurrency)
	stableIndex := m.stableCheckIndex(jobs)
	var wait sync.WaitGroup
	started := time.Now()
	for i := range jobs {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := ctx.Err(); err != nil {
				outcomes[i] = outcome{err: err}
				return
			}
			var (
				duration time.Duration
				err      error
			)
			if i == stableIndex {
				stable := m.verifier.(stableEpisodeVerifier)
				duration, err = stable.VerifyStable(ctx, title, jobs[i].ref.Season, jobs[i].ref.Episode)
			} else {
				// The artifact's identity is known here (title + ref.Season); hand both
				// to the check so it verifies the same coordinate the player will
				// locate (season labels and persisted air_date included).
				duration, err = m.verifier.Verify(ctx, title.TMDBID, jobs[i].siteKey, jobs[i].vodID, jobs[i].ref.Season, jobs[i].ref.Episode)
			}
			outcomes[i] = outcome{duration: duration, err: err}
		}(i)
	}
	wait.Wait()
	// A failed first episode says nothing about the availability of later
	// episodes. Reuse the aggregate resolver for affected jobs before deciding
	// which individual files can be materialized.
	if stableIndex >= 0 {
		stable := m.verifier.(stableEpisodeVerifier)
		firstFailed := outcomes[stableIndex].err != nil
		var fallback sync.WaitGroup
		for i := range jobs {
			if i == stableIndex || (!firstFailed && outcomes[i].err == nil) {
				continue
			}
			fallback.Add(1)
			go func(i int) {
				defer fallback.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					outcomes[i] = outcome{err: ctx.Err()}
					return
				}
				duration, err := stable.VerifyStable(ctx, title, jobs[i].ref.Season, jobs[i].ref.Episode)
				outcomes[i] = outcome{duration: duration, err: err}
			}(i)
		}
		fallback.Wait()
	}
	result.elapsed = time.Since(started)
	result.checked = len(jobs)
	allFailed := stableIndex >= 0
	for _, one := range outcomes {
		if one.err == nil {
			allFailed = false
			break
		}
	}
	// allFailed is only true when the stable index exists and every outcome
	// failed, so the first episode's error is implied.
	if m.backfill != nil {
		for i, one := range outcomes {
			if one.err != nil {
				m.backfill.record(jobs[i].ref.Episode, "unverified", "L1 verification failed")
			}
		}
	}
	if allFailed {
		result.stableFailure = "L1 verification failed: " + outcomes[stableIndex].err.Error()
		return result
	}
	for i, one := range outcomes {
		if one.err != nil {
			reason := "L1 verification failed: " + one.err.Error()
			result.rejected = append(result.rejected, l1Failure{
				ref:    jobs[i].ref,
				reason: reason,
			})
			continue
		}
		result.passed = append(result.passed, jobs[i])
		result.durations = append(result.durations, one.duration)
	}
	return result
}

// summary renders the durable cost record: how many
// episodes were checked, how long the pass took, and the median per-episode cost
// (the number a later probe/budget needs).
func (r l1Result) summary() string {
	if r.checked == 0 {
		return ""
	}
	median := time.Duration(0)
	if len(r.durations) > 0 {
		sorted := append([]time.Duration(nil), r.durations...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		median = sorted[len(sorted)/2]
	}
	return fmt.Sprintf("L1 verification passed=%d/%d elapsed=%s median=%s",
		len(r.passed), r.checked,
		r.elapsed.Round(100*time.Millisecond), median.Round(time.Millisecond))
}

// episodeTableLister is the read half of the episode table used by the log /
// Detail summaries. *store.Store implements it; a fake can too.
type episodeTableLister interface {
	ListEpisodes(ctx context.Context, tmdbID int64, season, limit int) ([]registry.Episode, error)
}

// episodeCapSummary renders the cap note for the materialize Detail:
// "capped at 60 of 828 episodes". The real total comes from the episode table,
// where expectedEpisodes registered every TMDB episode and marked the tail
// missing; no second TMDB call is needed and the number cannot drift from what
// actually drove this round. Empty when there is no cap, or when the table does
// not know more episodes than the cap (a short show, or a store without rows).
func (m *autoMaterializer) episodeCapSummary(ctx context.Context, req lifecycle.MaterializeRequest) string {
	if m.maxEpisodes <= 0 || m.episodeRows == nil || req.Title == nil {
		return ""
	}
	reader, ok := m.episodeRows.(episodeTableLister)
	if !ok {
		return ""
	}
	season := 1
	for _, ref := range req.Episodes {
		if ref.Season > 0 {
			season = ref.Season
			break
		}
	}
	episodes, err := reader.ListEpisodes(ctx, req.Title.TMDBID, season, 0)
	if err != nil || len(episodes) <= m.maxEpisodes {
		return ""
	}
	return fmt.Sprintf("capped at %d of %d episodes", m.maxEpisodes, len(episodes))
}

// episodeTableSummary reports how the episode table sees the title after this
// call: how many episodes are materialized, sourced but not written, and missing
// because no site carried them ("say how many episodes are left").
// A store without episode rows (a unit test, or a title sourced before episode
// tracking existed) contributes nothing.
func (m *autoMaterializer) episodeTableSummary(ctx context.Context, req lifecycle.MaterializeRequest) string {
	if m.episodeRows == nil || req.Title == nil {
		return ""
	}
	reader, ok := m.episodeRows.(episodeTableLister)
	if !ok {
		return ""
	}
	season := 1
	for _, ref := range req.Episodes {
		if ref.Season > 0 {
			season = ref.Season
			break
		}
	}
	episodes, err := reader.ListEpisodes(ctx, req.Title.TMDBID, season, 0)
	if err != nil || len(episodes) == 0 {
		return ""
	}
	counts := make(map[string]int, 4)
	for _, episode := range episodes {
		state := ""
		if episode.State != nil {
			state = string(*episode.State)
		}
		counts[state]++
	}
	return fmt.Sprintf("episode table: S%02d total=%d materialized=%d unverified=%d sourced=%d missing=%d",
		season, len(episodes),
		counts[store.EpisodeStateMaterialized], counts[store.EpisodeStateUnverified],
		counts[store.EpisodeStateSourced], counts[store.EpisodeStateMissing])
}

// firstNonEmptyString returns the first non-empty value.
func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// newPanHandoffDownloader assembles the QAS share → mount handoff around the
// existing copy downloader.
//
// It returns nil plus a warning when the block is absent or incomplete: a
// half-configured transfer channel must not pretend to work, and the engine's
// share-locator error names the missing adapter. The token is read from the
// environment variable named by transfer.qas.token_env, never from YAML
// (the same rule as bt[].apikey_env).
func newPanHandoffDownloader(cfg config.QASTransferConfig, copy *pan.Downloader) (*pan.HandoffDownloader, []string) {
	if !cfg.Configured() {
		return nil, nil
	}
	if copy == nil {
		return nil, []string{"transfer.qas requires a pan mount_root and media root"}
	}
	tokenEnv := strings.TrimSpace(cfg.TokenEnv)
	if tokenEnv == "" {
		tokenEnv = "QAS_TOKEN"
	}
	token := strings.TrimSpace(os.Getenv(tokenEnv))
	if token == "" {
		return nil, []string{fmt.Sprintf("transfer.qas disabled, environment variable %s is empty. "+
			"Share links will fail with channel_unsupported", tokenEnv)}
	}
	client, err := pan.NewQAS(pan.QASConfig{
		BaseURL: strings.TrimSpace(cfg.Base),
		Token:   token,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return nil, []string{"invalid transfer.qas, transfers disabled: " + err.Error()}
	}
	handoff, err := pan.NewHandoff(pan.HandoffConfig{
		Client:      client,
		SaveRoot:    strings.TrimSpace(cfg.SaveRoot),
		MountRoot:   copy.MountRoot,
		MountSubdir: strings.TrimSpace(cfg.MountSubdir),
		TaskPrefix:  strings.TrimSpace(cfg.TaskPrefix),
	})
	if err != nil {
		return nil, []string{"invalid transfer.qas, transfers disabled: " + err.Error()}
	}
	return &pan.HandoffDownloader{Handoff: handoff, Copy: copy}, nil
}
