package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/match"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// newMatchCmd builds the "rk match" command group.
func newMatchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "match",
		Short: "Match titles to TMDB and review pending matches",
	}
	cmd.AddCommand(
		newMatchRunCmd(),
		newMatchPendingCmd(),
		newMatchConfirmCmd(),
	)
	return cmd
}

// matchRunOptions holds the flags of "rk match run".
type matchRunOptions struct {
	title     string
	year      int
	mediaType string
	limit     int
	tmdbBase  string
}

// newMatchRunCmd builds "rk match run".
func newMatchRunCmd() *cobra.Command {
	opts := &matchRunOptions{}
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Match a title or a batch of discovered titles",
		Long:  "Match --title or process Discovered titles up to --limit.\nCheck corrections.yaml and aliases before searching TMDB with TMDB_API_KEY. Queue uncertain matches for review.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMatchRun(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.title, "title", "", "Original title (omit for batch mode)")
	cmd.Flags().IntVar(&opts.year, "year", 0, "Release year (0 for any year)")
	cmd.Flags().StringVar(&opts.mediaType, "type", rules.MediaTypeTV, "Media type (tv or movie)")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "Maximum titles in batch mode (0 for all)")
	cmd.Flags().StringVar(&opts.tmdbBase, "tmdb-base", "", "TMDB API base URL")
	return cmd
}

// matchRunItem is one line of the --json output.
type matchRunItem struct {
	RawTitle string `json:"raw_title"`
	match.Outcome
}

// runMatchRun executes "rk match run".
func runMatchRun(cmd *cobra.Command, opts *matchRunOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)

	engine, err := rules.Load(dir)
	if err != nil {
		return invalidArgument("match run: load rules from %q: %w", dir, err)
	}
	printWarnings(cmd.ErrOrStderr(), "rk match run", engine.Warnings())

	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		return fmt.Errorf("match run: open registry: %w", err)
	}
	defer registryStore.Close()

	matcher := match.New(engine, tmdb.New(metadataConfig(global, opts.tmdbBase)), registryStore)
	if err := matcher.SetMediaType(opts.mediaType); err != nil {
		return fmt.Errorf("match run: %w", err)
	}

	ctx := cmd.Context()
	var items []matchRunItem
	if strings.TrimSpace(opts.title) != "" {
		outcome, err := matcher.Run(ctx, opts.title, opts.year)
		if err != nil {
			return fmt.Errorf("match run: %w", err)
		}
		items = append(items, matchRunItem{RawTitle: strings.TrimSpace(opts.title), Outcome: *outcome})
	} else {
		titles, err := registryStore.ListTitlesByState(ctx, registry.StateDiscovered, opts.limit)
		if err != nil {
			return fmt.Errorf("match run: list Discovered titles: %w", err)
		}
		for _, title := range titles {
			raw := titleRawName(title)
			if raw == "" {
				continue
			}
			if err := matcher.SetMediaType(title.MediaType); err != nil {
				return fmt.Errorf("match run: title %d: %w", title.TMDBID, err)
			}
			year := 0
			if title.Year != nil {
				year = *title.Year
			}
			outcome, err := matcher.Run(ctx, raw, year)
			if err != nil {
				return fmt.Errorf("match run: match %q: %w", raw, err)
			}
			items = append(items, matchRunItem{RawTitle: raw, Outcome: *outcome})
		}
	}

	if global.json {
		writer := cmd.OutOrStdout()
		if strings.TrimSpace(opts.title) != "" && len(items) == 1 {
			return encodeJSON(writer, items[0])
		}
		return encodeJSON(writer, map[string]any{"count": len(items), "results": items})
	}

	out := cmd.OutOrStdout()
	for _, item := range items {
		switch item.Source {
		case match.SourceQueued:
			fmt.Fprintf(out, "queued: %q  kind=%s  queue_id=%d  score=%.3f",
				item.RawTitle, item.Kind, item.QueueID, item.Score)
			if item.Candidates > 0 {
				fmt.Fprintf(out, "  candidates=%d", item.Candidates)
			}
			fmt.Fprintln(out)
			fmt.Fprintf(cmd.ErrOrStderr(), "hint: rk match confirm %d --tmdb <TMDB_ID>\n", item.QueueID)
		default:
			fmt.Fprintf(out, "match: %q -> tmdb_id=%d  source=%s  score=%.3f\n",
				item.RawTitle, item.TmdbID, item.Source, item.Score)
		}
	}
	if len(items) == 0 {
		fmt.Fprintln(out, "No discovered titles to match.")
	}
	return nil
}

// titleRawName picks the best raw name of a registry title.
func titleRawName(title registry.Title) string {
	if title.NameZH != nil && strings.TrimSpace(*title.NameZH) != "" {
		return strings.TrimSpace(*title.NameZH)
	}
	if title.NameEN != nil {
		return strings.TrimSpace(*title.NameEN)
	}
	return ""
}

// pendingItem is the decoded view of one decision_queue row.
type pendingItem struct {
	ID         int64                  `json:"id"`
	Kind       string                 `json:"kind"`
	RawTitle   string                 `json:"raw_title,omitempty"`
	Year       int                    `json:"year,omitempty"`
	MediaType  string                 `json:"media_type,omitempty"`
	Candidates []match.QueueCandidate `json:"candidates,omitempty"`
	CreatedAt  int64                  `json:"created_at,omitempty"`
}

// newMatchPendingCmd builds "rk match pending".
func newMatchPendingCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pending",
		Short: "List matches awaiting confirmation",
		RunE: func(cmd *cobra.Command, _ []string) error {
			global := globalFlags(cmd)
			dir := resolveDataDir(global)
			registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
			if err != nil {
				return fmt.Errorf("match pending: open registry: %w", err)
			}
			defer registryStore.Close()

			decisions, err := registryStore.PullDecisions(cmd.Context(), "", 0)
			if err != nil {
				return fmt.Errorf("match pending: %w", err)
			}
			items := make([]pendingItem, 0, len(decisions))
			for _, decision := range decisions {
				if decision.Kind == nil || (*decision.Kind != registry.KindNoMatch && *decision.Kind != registry.KindMatchAmbiguous) {
					continue
				}
				item := pendingItem{ID: decision.ID, Kind: *decision.Kind}
				if decision.CreatedAt != nil {
					item.CreatedAt = *decision.CreatedAt
				}
				if payload, err := match.DecodeQueuePayload(decision.Payload); err == nil {
					item.RawTitle = payload.RawTitle
					item.Year = payload.Year
					item.MediaType = payload.MediaType
					item.Candidates = payload.Candidates
				}
				items = append(items, item)
			}

			if global.json {
				return encodeJSON(cmd.OutOrStdout(), items)
			}
			out := cmd.OutOrStdout()
			if len(items) == 0 {
				fmt.Fprintln(out, "No pending matches.")
				return nil
			}
			for _, item := range items {
				fmt.Fprintf(out, "#%d  kind=%s  title=%q", item.ID, item.Kind, item.RawTitle)
				if item.Year > 0 {
					fmt.Fprintf(out, "  year=%d", item.Year)
				}
				if len(item.Candidates) > 0 {
					fmt.Fprintf(out, "  candidates=%d", len(item.Candidates))
					for _, candidate := range item.Candidates {
						fmt.Fprintf(out, "\n    - %d  %s (%d)  score=%.3f  %s",
							candidate.ID, candidate.Name, candidate.Year, candidate.Score, candidate.Reason)
					}
				}
				fmt.Fprintln(out)
			}
			return nil
		},
	}
}

// matchConfirmOptions holds the flags of "rk match confirm".
type matchConfirmOptions struct {
	tmdbID    int64
	note      string
	addedBy   string
	mediaType string
}

// newMatchConfirmCmd builds "rk match confirm".
func newMatchConfirmCmd() *cobra.Command {
	opts := &matchConfirmOptions{}
	cmd := &cobra.Command{
		Use:   "confirm <queue-id>",
		Short: "Confirm a match and save an alias and correction",
		Long:  "Mark the title as Matched, save its alias and append a rule to corrections.yaml for future matches.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMatchConfirm(cmd, args, opts)
		},
	}
	cmd.Flags().Int64Var(&opts.tmdbID, "tmdb", 0, "TMDB ID to use (required)")
	cmd.Flags().StringVar(&opts.note, "note", "", "Note to save with the rule")
	cmd.Flags().StringVar(&opts.addedBy, "by", rules.AddedByHuman, "Rule author (ai or human)")
	cmd.Flags().StringVar(&opts.mediaType, "type", "", "Override the queued media type (tv or movie)")
	return cmd
}

// runMatchConfirm executes "rk match confirm".
func runMatchConfirm(cmd *cobra.Command, args []string, opts *matchConfirmOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)

	queueID, err := parseQueueID(args[0])
	if err != nil {
		return err
	}

	engine, err := rules.Load(dir)
	if err != nil {
		return invalidArgument("match confirm: load rules from %q: %w", dir, err)
	}
	printWarnings(cmd.ErrOrStderr(), "rk match confirm", engine.Warnings())

	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		return fmt.Errorf("match confirm: open registry: %w", err)
	}
	defer registryStore.Close()

	matcher := match.New(engine, nil, registryStore)
	outcome, err := matcher.Confirm(cmd.Context(), match.ConfirmOptions{
		QueueID:   queueID,
		TMDBID:    opts.tmdbID,
		Note:      opts.note,
		AddedBy:   opts.addedBy,
		MediaType: opts.mediaType,
	})
	if err != nil {
		return fmt.Errorf("match confirm: %w", err)
	}

	if global.json {
		return encodeJSON(cmd.OutOrStdout(), outcome)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "confirmed: queue #%d  %q -> tmdb_id=%d\n", outcome.QueueID, outcome.RawTitle, outcome.TmdbID)
	fmt.Fprintf(out, "  title:      %s (state=%s)\n", createdLabel(outcome.TitleCreated), outcome.TitleState)
	fmt.Fprintf(out, "  alias:      %s\n", writtenLabel(outcome.AliasWritten))
	fmt.Fprintf(out, "  correction: %s  pattern=%s\n", writtenLabel(outcome.CorrectionAdded), outcome.CorrectionPattern)
	return nil
}

// createdLabel renders the title action in human output.
func createdLabel(created bool) string {
	if created {
		return "created"
	}
	return "updated"
}

// writtenLabel renders a boolean write action.
func writtenLabel(written bool) string {
	if written {
		return "written"
	}
	return "skipped"
}

// parseQueueID parses the positional queue id.
func parseQueueID(raw string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, invalidArgument("match confirm: queue id %q must be a positive integer", raw)
	}
	return id, nil
}

// globalFlags reads the persistent flags through cobra so command files do not
// need a package-level global.
func globalFlags(cmd *cobra.Command) *globalOptions {
	if cmd == nil {
		return &globalOptions{}
	}
	config, _ := cmd.Flags().GetString("config")
	jsonOutput, _ := cmd.Flags().GetBool("json")
	return &globalOptions{config: config, json: jsonOutput}
}

// resolveDataDir resolves the global --config flag to a data directory.
// A YAML path is treated as a file inside the directory.
func resolveDataDir(global *globalOptions) string {
	raw := ""
	if global != nil {
		raw = strings.TrimSpace(global.config)
	}
	if raw == "" {
		return defaultDataDir
	}
	cleaned := filepath.Clean(raw)
	if info, err := os.Stat(cleaned); err == nil && info.IsDir() {
		return cleaned
	}
	switch strings.ToLower(filepath.Ext(cleaned)) {
	case ".yaml", ".yml":
		return filepath.Dir(cleaned)
	default:
		return cleaned
	}
}

// encodeJSON writes an indented JSON document to w.
func encodeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode JSON: %w", err)
	}
	return nil
}

// printWarnings writes load-time rule warnings to stderr.
func printWarnings(w io.Writer, prefix string, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "warn: %s: %s\n", prefix, warning)
	}
}
