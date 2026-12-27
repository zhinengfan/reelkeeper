package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// newRulesCmd builds the "rk rules" command group.
func newRulesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "Validate, edit and restore rules",
		Long:  "Preview a replacement with rk rules apply. Add --apply to back up and replace the file.\nUse rk rules rollback --list to find backups or --to <backup> to restore one.",
	}
	cmd.AddCommand(
		newRulesValidateCmd(),
		newRulesListCmd(),
		newRulesAddCmd(),
		newRulesApplyCmd(),
		newRulesRollbackCmd(),
	)
	return cmd
}

// newRulesValidateCmd builds "rk rules validate".
func newRulesValidateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate",
		Short: "Validate rule files and regular expressions",
		Long:  "Check YAML, corrections, routing, limits, hooks, selection and playback settings.\nMissing selection files use defaults. Warnings, including an invalid playback.serve_url, do not change the exit status.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRulesValidate(cmd)
		},
	}
}

var selectionKinds = []string{selector.KindCMS, selector.KindBT, selector.KindPan}

func selectionIssue(file string, err error) rules.Issue {
	message := err.Error()
	if inner := errors.Unwrap(err); inner != nil {
		message = inner.Error()
	}
	return rules.Issue{File: file, Severity: rules.SeverityError, Message: message}
}

// rulesValidateReport is the --json document of "rk rules validate".
type rulesValidateReport struct {
	OK       bool          `json:"ok"`
	Dir      string        `json:"dir"`
	Errors   int           `json:"errors"`
	Warnings int           `json:"warnings"`
	Issues   []rules.Issue `json:"issues"`
}

// validateRulesDir is the single validator behind both `rk rules validate` and
// `rk rules apply`: the seven documents in dir, with the same composition of
// rules.ValidateDir + config loaders. Apply stages a candidate directory and
// calls this, so a candidate cannot pass a weaker check than a hand-edited file.
func validateRulesDir(dir string) []rules.Issue {
	issues := rules.ValidateDir(dir)

	if sources, err := config.LoadSources(filepath.Join(dir, rules.SourcesFile)); err != nil {
		issues = append(issues, rules.Issue{
			File: rules.SourcesFile, Severity: rules.SeverityError, Message: err.Error(),
		})
	} else if err := sources.Services.Validate(); err != nil {
		issues = append(issues, rules.Issue{File: rules.SourcesFile, Severity: rules.SeverityError, Message: err.Error()})
	} else if warning := resolveServeURL("", sources.PlaybackSettings()).rejection("rules validate"); warning != "" {
		issues = append(issues, rules.Issue{File: rules.SourcesFile, Severity: rules.SeverityWarning, Message: warning})
	}
	if _, err := events.LoadSubscribers(filepath.Join(dir, rules.HooksFile)); err != nil {
		issues = append(issues, rules.Issue{
			File: rules.HooksFile, Severity: rules.SeverityError, Message: err.Error(),
		})
	}
	for _, kind := range selectionKinds {
		if _, err := config.LoadSelectionForOrDefault(dir, kind); err != nil {
			issues = append(issues, selectionIssue(config.SelectionFileFor(kind), err))
		}
	}
	return issues
}

// runRulesValidate executes "rk rules validate".
func runRulesValidate(cmd *cobra.Command) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)

	issues := validateRulesDir(dir)

	warnings := len(issues) - rules.ErrorCount(issues)
	report := rulesValidateReport{
		OK:       !rules.HasErrors(issues),
		Dir:      dir,
		Errors:   rules.ErrorCount(issues),
		Warnings: warnings,
		Issues:   issues,
	}

	if global.json {
		if err := encodeJSON(cmd.OutOrStdout(), report); err != nil {
			return err
		}
	} else {
		out := cmd.OutOrStdout()
		for _, issue := range issues {
			fmt.Fprintln(cmd.ErrOrStderr(), issue.String())
		}
		if report.OK {
			fmt.Fprintf(out, "rules validate: OK (%s, %d warning(s))\n", dir, warnings)
		}
	}
	if !report.OK {
		return invalidArgument("rules validate: %d error(s) found", report.Errors)
	}
	return nil
}

// rulesListItem is one row of "rk rules list".
type rulesListItem struct {
	Pattern   string `json:"pattern"`
	Year      int    `json:"year,omitempty"`
	TMDBID    int64  `json:"tmdb_id"`
	MediaType string `json:"media_type"`
	Note      string `json:"note,omitempty"`
	AddedBy   string `json:"added_by"`
	AddedAt   string `json:"added_at,omitempty"`
	Hits      int64  `json:"hits"`
}

// newRulesListCmd builds "rk rules list".
func newRulesListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List title corrections and hit counts",
		Long:  "Show rules from corrections.yaml with hit counts from the registry.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRulesList(cmd)
		},
	}
}

// runRulesList executes "rk rules list".
func runRulesList(cmd *cobra.Command) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)

	engine, err := rules.Load(dir)
	if err != nil {
		return invalidArgument("rules list: load rules from %q: %w", dir, err)
	}
	printWarnings(cmd.ErrOrStderr(), "rk rules list", engine.Warnings())

	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		return fmt.Errorf("rules list: open registry: %w", err)
	}
	defer registryStore.Close()

	hits, err := registryStore.CorrectionHitCounts(cmd.Context())
	if err != nil {
		return fmt.Errorf("rules list: %w", err)
	}

	corrections := engine.Corrections()
	items := make([]rulesListItem, 0, len(corrections))
	for _, correction := range corrections {
		items = append(items, rulesListItem{
			Pattern:   correction.Pattern,
			Year:      correction.Year,
			TMDBID:    correction.TMDBID,
			MediaType: correction.EffectiveMediaType(),
			Note:      correction.Note,
			AddedBy:   correction.AddedBy,
			AddedAt:   correction.AddedAt,
			Hits:      hits[correction.Pattern],
		})
	}

	if global.json {
		return encodeJSON(cmd.OutOrStdout(), items)
	}
	out := cmd.OutOrStdout()
	if len(items) == 0 {
		fmt.Fprintln(out, "No title corrections.")
		return nil
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "PATTERN\tTMDB\tYEAR\tTYPE\tHITS\tBY\tADDED\tNOTE")
	for _, item := range items {
		year := "-"
		if item.Year > 0 {
			year = fmt.Sprintf("%d", item.Year)
		}
		addedAt := item.AddedAt
		if addedAt == "" {
			addedAt = "-"
		}
		fmt.Fprintf(table, "%s\t%d\t%s\t%s\t%d\t%s\t%s\t%s\n",
			item.Pattern, item.TMDBID, year, item.MediaType, item.Hits, item.AddedBy, addedAt, item.Note)
	}
	return table.Flush()
}

// rulesAddOptions holds the flags of "rk rules add".
type rulesAddOptions struct {
	pattern   string
	tmdbID    int64
	year      int
	note      string
	addedBy   string
	mediaType string
}

// newRulesAddCmd builds "rk rules add".
func newRulesAddCmd() *cobra.Command {
	opts := &rulesAddOptions{}
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Append a title correction",
		Long:  "Match a Go regular expression against the original title and use the specified TMDB ID without a lookup.\n\n  rk rules add --pattern '^Signal$' --tmdb 65432 --year 2016 --note 'Korean series'",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRulesAdd(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.pattern, "pattern", "", "Go regular expression for the original title (required)")
	cmd.Flags().Int64Var(&opts.tmdbID, "tmdb", 0, "Positive TMDB ID (required)")
	cmd.Flags().IntVar(&opts.year, "year", 0, "Require this release year")
	cmd.Flags().StringVar(&opts.note, "note", "", "Reason for this correction")
	cmd.Flags().StringVar(&opts.addedBy, "by", rules.AddedByHuman, "Rule author (ai or human)")
	cmd.Flags().StringVar(&opts.mediaType, "type", rules.MediaTypeTV, "Media type (tv or movie)")
	return cmd
}

// runRulesAdd executes "rk rules add".
func runRulesAdd(cmd *cobra.Command, opts *rulesAddOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)

	correction := rules.Correction{
		Pattern:   opts.pattern,
		Year:      opts.year,
		TMDBID:    opts.tmdbID,
		MediaType: opts.mediaType,
		Note:      opts.note,
		AddedBy:   opts.addedBy,
		AddedAt:   rules.Today(),
	}
	path := filepath.Join(dir, rules.CorrectionsFile)
	if err := rules.AppendCorrectionFile(path, correction); err != nil {
		return fmt.Errorf("rules add: %w", err)
	}

	if global.json {
		return encodeJSON(cmd.OutOrStdout(), map[string]any{
			"file":       path,
			"written":    true,
			"correction": correction,
		})
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "correction written to %s\n", path)
	fmt.Fprintf(out, "  pattern:  %s\n", correction.Pattern)
	fmt.Fprintf(out, "  tmdb_id:  %d\n", correction.TMDBID)
	if correction.Year > 0 {
		fmt.Fprintf(out, "  year:     %d\n", correction.Year)
	}
	fmt.Fprintf(out, "  media:    %s\n", correction.MediaType)
	fmt.Fprintf(out, "  added_by: %s   added_at: %s\n", correction.AddedBy, correction.AddedAt)
	return nil
}
