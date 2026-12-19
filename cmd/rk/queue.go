package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/queue"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// newQueueCmd builds the "rk queue" command group.
func newQueueCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "queue",
		Short: "Review and resolve pending decisions",
		Long:  "List pending items with rk queue pending. Use rk queue resolve to record a decision and its author.\nUse rk match confirm for ambiguous matches. Preview bulk closures with rk queue prune.",
	}
	cmd.AddCommand(
		newQueuePendingCmd(),
		newQueueResolveCmd(),
		newQueuePruneCmd(),
	)
	return cmd
}

// queuePendingOptions holds the flags of "rk queue pending".
type queuePendingOptions struct {
	kind  string
	limit int
}

// newQueuePendingCmd builds "rk queue pending".
func newQueuePendingCmd() *cobra.Command {
	opts := &queuePendingOptions{}
	cmd := &cobra.Command{
		Use:   "pending",
		Short: "List pending decisions by kind and ID",
		Long:  "Show counts and date ranges by kind, then items in ascending ID order. --limit applies only to items.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runQueuePending(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.kind, "kind", "",
		"Filter by kind: "+strings.Join(queue.Kinds(), " | "))
	cmd.Flags().IntVar(&opts.limit, "limit", defaultQueuePendingLimit, "Maximum items (0 for all)")
	return cmd
}

// defaultQueuePendingLimit keeps `rk queue pending` readable on a production
// backlog: 20 detail rows is a page, not the whole 2428-row queue.
const defaultQueuePendingLimit = 20

// runQueuePending executes "rk queue pending".
func runQueuePending(cmd *cobra.Command, opts *queuePendingOptions) error {
	global := globalFlags(cmd)
	dbPath := filepath.Join(resolveDataDir(global), "registry.db")

	registryStore, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("queue pending: open registry %q: %w", dbPath, err)
	}
	defer registryStore.Close()

	ctx := cmd.Context()
	report, err := queue.Report(ctx, registryStore, opts.kind, opts.limit)
	if err != nil {
		return err
	}

	if global.json {
		return encodeJSON(cmd.OutOrStdout(), report)
	}

	out := cmd.OutOrStdout()
	if report.Total == 0 {
		fmt.Fprintln(out, "No pending decisions.")
		return nil
	}

	scope := "all kinds"
	if report.Kind != "" {
		scope = "kind=" + report.Kind
	}
	fmt.Fprintf(out, "Pending: %d (%s), showing %d\n", report.Total, scope, len(report.Items))
	fmt.Fprintln(out, "  By kind:")
	for _, summary := range report.Kinds {
		fmt.Fprintf(out, "    %-16s %6d   oldest %s   newest %s\n",
			summary.Kind, summary.Pending,
			formatQueueTime(summary.OldestAt), formatQueueTime(summary.NewestAt))
	}
	if report.Truncated {
		remaining := report.Total - int64(len(report.Items))
		noun := "items"
		if remaining == 1 {
			noun = "item"
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: %d more %s. Use --limit 0 or filter with --kind <kind>\n", remaining, noun)
	}

	fmt.Fprintln(out, "  Items:")
	for _, item := range report.Items {
		fmt.Fprintf(out, "  #%d  kind=%s  created_at=%s\n", item.ID, item.Kind, formatQueueTime(item.CreatedAt))
		fmt.Fprintf(out, "    payload: %s\n", item.Payload)
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: #%d: %s\n", item.ID, queueNextHint(item))
	}
	return nil
}

// queueNextHint prints the command that actually closes one item, with the
// real flag names of this build. match_ambiguous keeps pointing at
// `rk match confirm` (actionsByKind stays nil on purpose);
// no_match points there too for the real fix and at `resolve --action ignore`
// for "this is noise", which is the one action its action table accepts.
func queueNextHint(item queue.Item) string {
	switch item.Kind {
	case queue.KindMatchAmbiguous:
		return fmt.Sprintf("rk match confirm %d --tmdb <TMDB_ID>", item.ID)
	case queue.KindNoMatch:
		return fmt.Sprintf("rk queue resolve %d --action ignore or "+
			"rk match confirm %d --tmdb <TMDB_ID> to save an alias and correction",
			item.ID, item.ID)
	default:
		return fmt.Sprintf("rk queue resolve %d --action <action>", item.ID)
	}
}

// formatQueueTime renders an epoch second for humans. 0 or negative means the
// row never got a created_at; showing "-" is honest, showing 1970 is not.
func formatQueueTime(epoch int64) string {
	if epoch <= 0 {
		return "-"
	}
	return time.Unix(epoch, 0).Format("2006-01-02 15:04")
}

// queueResolveOptions holds the flags of "rk queue resolve".
type queueResolveOptions struct {
	action string
	note   string
	by     string
}

// newQueueResolveCmd builds "rk queue resolve".
func newQueueResolveCmd() *cobra.Command {
	opts := &queueResolveOptions{}
	cmd := &cobra.Command{
		Use:   "resolve <id>",
		Short: "Resolve a pending decision",
		Long:  "Choose an action by kind. Resolved items cannot be changed.\n\n  no_match            ignore or use rk match confirm to set a TMDB ID\n  no_source           retry (return to Matched) or ignore\n  scan_failed         retry (trigger FNTV scan) or ignore\n  download_stuck      retry (return to Sourced) or abandon\n  match_ambiguous     use rk match confirm\n  playback_unhealthy  retry or ignore\n\nPlayback retries must verify the first segment. A manifest alone leaves the item pending.\nSite retries check the original endpoint, stream and episode. Public outages cannot be retried locally. Use ignore after recovery.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runQueueResolve(cmd, args, opts)
		},
	}
	cmd.Flags().StringVar(&opts.action, "action", "", "Action allowed for this kind")
	cmd.Flags().StringVar(&opts.note, "note", "", "Note to record with the decision")
	cmd.Flags().StringVar(&opts.by, "by", rules.AddedByHuman,
		"Decision author (ai or human)")
	return cmd
}

var queueScanTrigger queue.ScanTrigger = func(context.Context, string) (int, error) {
	return 0, errors.New("Scan trigger unavailable. Item remains pending. FNTV still detects new local files")
}

// runQueueResolve executes "rk queue resolve".
func runQueueResolve(cmd *cobra.Command, args []string, opts *queueResolveOptions) error {
	id, err := parseQueueResolveID(args[0])
	if err != nil {
		return err
	}

	global := globalFlags(cmd)
	dbPath := filepath.Join(resolveDataDir(global), "registry.db")

	registryStore, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("queue resolve: open registry %q: %w", dbPath, err)
	}
	defer registryStore.Close()

	ctx := cmd.Context()
	result, err := queue.Resolve(ctx, registryStore, queue.ResolveOptions{
		ID:       id,
		Action:   opts.action,
		Note:     opts.note,
		By:       opts.by,
		Scan:     queueScanTrigger,
		Playback: queuePlaybackCheck(global),
	})
	if err != nil {
		return err
	}

	if global.json {
		return encodeJSON(cmd.OutOrStdout(), result)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "resolved: #%d  kind=%s  action=%s  by=%s\n",
		result.ID, result.Kind, result.Action, result.By)
	if result.TMDBID > 0 {
		fmt.Fprintf(out, "  title:  tmdb_id=%d  %s -> %s\n",
			result.TMDBID, result.FromState, result.ToState)
	}
	if result.ScanTriggered {
		fmt.Fprintf(out, "  scan:   triggered  libraries=%d\n", result.Libraries)
	}
	if result.Note != "" {
		fmt.Fprintf(out, "  note:   %s\n", result.Note)
	}
	if result.Resolution != "" {
		fmt.Fprintf(out, "  resolution: %s\n", result.Resolution)
	}
	return nil
}

// parseQueueResolveID parses the positional queue id of "rk queue resolve".
func parseQueueResolveID(raw string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, invalidArgument("queue resolve: queue id %q must be a positive integer", raw)
	}
	return id, nil
}

// queuePruneOptions holds the flags of "rk queue prune".
type queuePruneOptions struct {
	kind      string
	olderThan time.Duration
	apply     bool
	dryRun    bool
	by        string
	note      string
}

// newQueuePruneCmd builds "rk queue prune".
func newQueuePruneCmd() *cobra.Command {
	opts := &queuePruneOptions{}
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Close pending decisions in bulk (preview by default)",
		Long:  "At least one filter is required, even for a dry run. Use --kind, --older-than or both. Add --apply to mark matching items resolved and record the author and filters. Only decision_queue changes.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runQueuePrune(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.kind, "kind", "",
		"Filter by kind: "+strings.Join(queue.Kinds(), " | ")+" (default all)")
	cmd.Flags().DurationVar(&opts.olderThan, "older-than", 0,
		"Only items older than this duration (e.g. 168h for a week, 0 for any age)")
	cmd.Flags().BoolVar(&opts.apply, "apply", false, "Mark matching items resolved")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Preview without writing (default)")
	cmd.Flags().StringVar(&opts.by, "by", rules.AddedByHuman, "Decision author (ai or human)")
	cmd.Flags().StringVar(&opts.note, "note", "", "Note to record with the decision")
	return cmd
}

// runQueuePrune executes "rk queue prune".
func runQueuePrune(cmd *cobra.Command, opts *queuePruneOptions) error {
	// Flag clash is a usage error: report it before touching the database so a
	// typo cannot look like a successful dry-run.
	if opts.apply && opts.dryRun {
		return invalidArgument("queue prune: %w", queue.ErrPruneFlagClash)
	}

	global := globalFlags(cmd)
	dbPath := filepath.Join(resolveDataDir(global), "registry.db")

	registryStore, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("queue prune: open registry %q: %w", dbPath, err)
	}
	defer registryStore.Close()

	ctx := cmd.Context()
	result, err := queue.Prune(ctx, registryStore, queue.PruneOptions{
		Kind:      opts.kind,
		OlderThan: opts.olderThan,
		Apply:     opts.apply,
		By:        opts.by,
		Note:      opts.note,
	})
	if err != nil {
		return err
	}

	if global.json {
		return encodeJSON(cmd.OutOrStdout(), result)
	}

	out := cmd.OutOrStdout()
	mode := "dry-run"
	if result.Apply {
		mode = "applied"
	}
	scope := "kind=all"
	if result.Kind != "" {
		scope = "kind=" + result.Kind
	}
	if result.CutoffAt != nil {
		scope += fmt.Sprintf("  older_than=%s  cutoff=%s",
			opts.olderThan, time.Unix(*result.CutoffAt, 0).Format("2006-01-02 15:04"))
	}
	fmt.Fprintf(out, "queue prune: %s  scope: %s\n", mode, scope)
	fmt.Fprintf(out, "  matched=%d  closed=%d\n", result.Matched, result.Closed)
	fmt.Fprintf(out, "  remaining_in_scope=%d  pending_total=%d\n", result.Remaining, result.PendingTotal)
	if !result.Apply {
		fmt.Fprintln(cmd.ErrOrStderr(), "hint: use --apply to close matching items")
	}
	return nil
}

// queuePlaybackCheck is the integration seam for playback_unhealthy + retry.
//
// A retry is only worth anything if it produces playback-strength evidence, so:
//
//	title — the aggregate resolver (`VerifyStable`) runs one whole selection for
//	        that episode, exactly as the player's request would; only a sampled *
//	        and verified* first segment closes the item.
//	site  — `VerifyEpisodeSegmentTarget` reproduces the failing line (endpoint +
//	        line name inside the current detail) and samples its first segment; a
//	        duplicate or vanished line name, or another mirror answering, keeps the
//	        item pending.
//
// A re-check that cannot run returns an error and the item stays pending. The
// shared-outage scope is refused earlier (queue.Resolve), because it has no local
// target at all.
func queuePlaybackCheck(global *globalOptions) queue.PlaybackCheck {
	return func(ctx context.Context, scope queue.PlaybackScope) (queue.PlaybackOutcome, error) {
		switch scope.Scope {
		case "title":
			if scope.TMDBID <= 0 || scope.Episode <= 0 {
				return queue.PlaybackOutcome{}, fmt.Errorf("cannot retry playback without a TMDB ID and episode")
			}
			server, err := newQueuePlaybackServer(global)
			if err != nil {
				return queue.PlaybackOutcome{}, err
			}
			defer server.close()
			title, err := server.store.GetTitle(ctx, scope.TMDBID)
			if err != nil {
				return queue.PlaybackOutcome{}, fmt.Errorf("read title %d: %w", scope.TMDBID, err)
			}
			season := scope.Season
			if season <= 0 {
				season = 1
			}
			duration, verifyErr := server.verifier.VerifyStable(ctx, title, season, scope.Episode)
			if verifyErr != nil {
				return queue.PlaybackOutcome{
					Detail: fmt.Sprintf("playback check failed (%s): %v", duration, verifyErr),
				}, verifyErr
			}
			// The write-time verifier only reports "the address resolved and the
			// playlist parsed" (L1). That is not playback evidence, so the item stays
			// pending with an honest note instead of a claimed fix.
			return queue.PlaybackOutcome{
				Verified: false,
				Detail: fmt.Sprintf("manifest passed (%s) but first segment unverified. Play the episode or check with rk episode fetch before closing",
					duration),
			}, nil
		case "site":
			// The re-check must reproduce the *failing line*: same site, same
			// endpoint, same line, same episode. A target that does not name an
			// endpoint and a line (a failure that names no line, or an item written
			// before these fields existed) cannot be reproduced, and re-resolving
			// "some line of this vod" would be the second selection this design
			// forbids.
			target := play.SegmentTarget{
				VodID:    scope.VodID,
				Season:   scope.Season,
				Episode:  scope.Episode,
				Endpoint: scope.Endpoint,
				Line:     scope.Line,
			}
			if !target.Complete() {
				return queue.PlaybackOutcome{}, fmt.Errorf("%w: original endpoint or stream name missing (%s). "+
					"Item remains pending. Play the episode or "+
					"run rk source check --site %s and close with --action ignore",
					queue.ErrPlaybackNoTarget, target.String(), firstNonEmptyString(scope.Site, "?"))
			}
			if scope.Site == "" {
				return queue.PlaybackOutcome{}, fmt.Errorf("cannot retry playback without a site")
			}
			server, err := newQueuePlaybackServer(global)
			if err != nil {
				return queue.PlaybackOutcome{}, err
			}
			defer server.close()
			cfg, ok := server.sites[scope.Site]
			if !ok {
				return queue.PlaybackOutcome{}, fmt.Errorf("site %q is missing or disabled in sources.yaml", scope.Site)
			}
			season := scope.Season
			if season <= 0 {
				season = 1
			}
			target.Season = season
			if scope.TMDBID > 0 {
				if date, dateErr := server.store.EpisodeAirDate(ctx, scope.TMDBID, season, scope.Episode); dateErr == nil {
					target.AirDate = date
				}
			}
			evidence, evidenceErr := server.server.VerifyEpisodeSegmentTarget(ctx, cfg, target)
			if evidenceErr != nil {
				return queue.PlaybackOutcome{
					Detail: fmt.Sprintf("playback check failed: %v", evidenceErr),
				}, evidenceErr
			}
			detail := fmt.Sprintf("%s sampled=%t verified=%t (%s)",
				target.String(), evidence.Sampled, evidence.Verified, evidence.Detail)
			if !evidence.IdentityMatched {
				// The target could not be reproduced: keep the item pending and say
				// exactly why (line gone / other mirror / episode not on that line).
				return queue.PlaybackOutcome{
					Verified: false,
					Detail:   firstNonEmptyString(evidence.Reason, "original playback target unavailable") + ". " + detail,
				}, nil
			}
			return queue.PlaybackOutcome{Verified: evidence.Verified, Detail: detail}, nil
		default:
			return queue.PlaybackOutcome{}, fmt.Errorf("no local retry target for scope %q", scope.Scope)
		}
	}
}

// queuePlaybackServer is the resolver a queue retry uses: the same verifier the
// write-time L1 check builds (sites + selection rules + playback rules + the
// persisted broadcast-date lookup), so "retry passed" means the player's request
// would have passed too.
type queuePlaybackServer struct {
	store    *store.Store
	close    func()
	server   *play.Server
	verifier *playEpisodeVerifier
	sites    map[string]cms.Config
}

// newQueuePlaybackServer builds the resolver from sources.yaml + selection rules
// without opening a listener. The returned close closes the registry handles the
// assembly opened; callers use one server per Resolve call.
func newQueuePlaybackServer(global *globalOptions) (*queuePlaybackServer, error) {
	stack, err := newAutoStack(global, autoBuildOptions{
		timeout: autoSourceTimeout,
		warnf:   func(string, ...any) {},
		infof:   func(string, ...any) {},
	})
	if err != nil {
		return nil, fmt.Errorf("set up playback check: %w", err)
	}
	verifier := newPlayEpisodeVerifier(stack.cmsSites, stack.selectionRules, stack.playbackRules, stack.store.EpisodeAirDate, cms.PurposePlayback)
	return &queuePlaybackServer{
		store:    stack.store,
		close:    stack.Close,
		server:   verifier.server,
		verifier: verifier,
		sites:    verifier.sites,
	}, nil
}
