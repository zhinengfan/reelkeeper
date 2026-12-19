package main

// Rule iteration: preview → validate → apply → rollback. The whole point is
// that an Agent produces a candidate document, looks at a diff, has it
// validated by the same validator `rk rules validate` uses, and only then
// replaces one file. Nothing here talks to a running `rk serve`: the
// documents are the state and the next process start (or the next `rk auto`)
// reads them — the "Agent offline" property: once applied, decisions run
// without the Agent.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// rulesApplyOptions holds the flags of "rk rules apply".
type rulesApplyOptions struct {
	file   string
	by     string
	apply  bool
	dryRun bool
}

// newRulesApplyCmd builds "rk rules apply".
func newRulesApplyCmd() *cobra.Command {
	opts := &rulesApplyOptions{}
	cmd := &cobra.Command{
		Use:   "apply --file <candidate>",
		Short: "Preview or apply a replacement rule file",
		Long:  "Use the same filename as the rule file to replace. Preview the diff and validate the staged configuration by default.\n\nAdd --apply to back up the current file in .rules-backups, replace it atomically and record the change in rules-history.jsonl. Changes take effect on restart or the next rk auto run.\n\nUse rk rules rollback --list to find a backup and rk rules rollback --to <backup> to restore it.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRulesApply(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.file, "file", "", "Path to a candidate with a recognized rule filename (required)")
	cmd.Flags().StringVar(&opts.by, "by", rules.AddedByHuman, "Author to record in history (ai or human)")
	cmd.Flags().BoolVar(&opts.apply, "apply", false, "Write changes (cannot combine with --dry-run)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show the diff and validation results without writing (default)")
	return cmd
}

// runRulesApply executes the command.
func runRulesApply(cmd *cobra.Command, opts *rulesApplyOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)

	// Default is preview; --apply is the only way to write, and the two are
	// mutually exclusive (same shape as `rk doctor` / `rk queue prune`).
	apply := opts.apply
	if apply && opts.dryRun {
		return invalidArgument("rules apply: choose either --apply or --dry-run")
	}
	if strings.TrimSpace(opts.file) == "" {
		return invalidArgument("rules apply: --file is required. Use a recognized rule filename")
	}

	plan, err := rules.PlanDocument(dir, opts.file)
	if err != nil {
		return fmt.Errorf("rules apply: %w", err)
	}

	report := rulesApplyReport{
		OK:      true,
		DryRun:  !apply,
		Applied: false,
		File:    plan.File,
		Dir:     plan.Dir,
		Exists:  plan.Exists,
		Changed: plan.Changed,
		Diff:    plan.Diff,

		CurrentSHA256:   plan.CurrentSHA256,
		CandidateSHA256: plan.CandidateSHA256,
	}
	if !plan.Changed {
		// Byte-identical candidate: nothing to validate, nothing to write.
		if global.json {
			return encodeJSON(cmd.OutOrStdout(), report)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "rules apply: %s unchanged\n", plan.File)
		return nil
	}

	// Validate the candidate exactly the way `rk rules validate` would see it:
	// stage the real directory with the candidate swapped in. Rollback uses the
	// same helper, so a bad backup is refused exactly like a bad candidate.
	issues, cleanup, err := validateStaged(plan, plan.File, plan.CandidateBytes(), plan.RestoresMissing)
	if err != nil {
		return fmt.Errorf("rules apply: %w", err)
	}
	defer cleanup()
	report.Issues = issues
	report.Errors = rules.ErrorCount(issues)
	report.Warnings = len(issues) - report.Errors

	if report.Errors > 0 {
		report.OK = false
		if global.json {
			// Report the diff and the issues: the caller needs to know what was
			// rejected, not only that something was. An encoding failure is said
			// out loud on stderr: a script must not read an empty report as "the
			// report was simply empty".
			if encErr := encodeJSON(cmd.OutOrStdout(), report); encErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "error: rules apply: encode JSON report: %v\n", encErr)
			}
		} else {
			printApplyReport(cmd, report)
		}
		return invalidArgument("rules apply: %s failed validation (errors=%d). No changes made", plan.File, report.Errors)
	}

	if !apply {
		if global.json {
			return encodeJSON(cmd.OutOrStdout(), report)
		}
		printApplyReport(cmd, report)
		return nil
	}

	result, err := rules.CommitPlan(plan, opts.by)
	report.Applied = result != nil
	if result != nil {
		report.Backup = result.Backup
		report.PreviousSHA = result.PreviousSHA
		report.WrittenSHA = result.WrittenSHA
		report.History = result.History
		report.AuditErr = result.AuditErr
	}
	if err != nil {
		report.OK = false
		if global.json {
			if encErr := encodeJSON(cmd.OutOrStdout(), report); encErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "error: rules apply: encode JSON report: %v\n", encErr)
			}
		}
		return fmt.Errorf("rules apply: %w", err)
	}
	// Re-validate what is now on disk: the file, not our intent, is the contract.
	if issues := validateRulesDir(dir); rules.HasErrors(issues) {
		report.OK = false
		report.Issues = issues
		report.Errors = rules.ErrorCount(issues)
		if global.json {
			if encErr := encodeJSON(cmd.OutOrStdout(), report); encErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "error: rules apply: encode JSON report: %v\n", encErr)
			}
		}
		return fmt.Errorf("rules apply: %s failed validation after writing (errors=%d). Restore with rk rules rollback --to %s",
			plan.File, report.Errors, result.Backup)
	}
	if global.json {
		return encodeJSON(cmd.OutOrStdout(), report)
	}
	printApplyReport(cmd, report)
	return nil
}

// rulesApplyReport is the --json document of "rk rules apply".
type rulesApplyReport struct {
	OK          bool          `json:"ok"`
	DryRun      bool          `json:"dry_run"`
	Applied     bool          `json:"applied"`
	File        string        `json:"file"`
	Dir         string        `json:"dir"`
	Exists      bool          `json:"exists"`
	Changed     bool          `json:"changed"`
	Errors      int           `json:"errors"`
	Warnings    int           `json:"warnings"`
	Issues      []rules.Issue `json:"issues,omitempty"`
	Diff        string        `json:"diff,omitempty"`
	Backup      string        `json:"backup,omitempty"`
	PreviousSHA string        `json:"previous_sha256,omitempty"`
	WrittenSHA  string        `json:"written_sha256,omitempty"`
	History     string        `json:"history,omitempty"`
	// CurrentSHA256/CandidateSHA256 let a caller detect a stale base without a
	// second command; CommitPlan refuses when the base moved.
	CurrentSHA256   string `json:"current_sha256,omitempty"`
	CandidateSHA256 string `json:"candidate_sha256,omitempty"`
	// AuditErr is set when the document was published but the history append
	// failed: Applied stays true and the rule IS in effect.
	AuditErr string `json:"audit_error,omitempty"`
}

// printApplyReport renders the human form of an apply/preview.
func printApplyReport(cmd *cobra.Command, report rulesApplyReport) {
	out := cmd.OutOrStdout()
	if report.Diff != "" {
		fmt.Fprint(out, report.Diff)
	}
	for _, issue := range report.Issues {
		fmt.Fprintln(cmd.ErrOrStderr(), issue.String())
	}
	if report.Errors > 0 {
		return
	}
	if report.DryRun || !report.Applied {
		fmt.Fprintf(out, "rules apply: dry-run, no files written: %s (errors=%d warnings=%d)\n",
			report.File, report.Errors, report.Warnings)
		fmt.Fprintln(cmd.ErrOrStderr(), "hint: use --apply to write changes")
		return
	}
	fmt.Fprintf(out, "rules apply: updated %s\n", filepath.Join(report.Dir, report.File))
	fmt.Fprintf(out, "  backup:   %s\n", report.Backup)
	if report.PreviousSHA != "" {
		fmt.Fprintf(out, "  sha256:   %s → %s\n", report.PreviousSHA, report.WrittenSHA)
	} else {
		fmt.Fprintf(out, "  sha256:   (new) → %s\n", report.WrittenSHA)
	}
	fmt.Fprintf(out, "  history:  %s\n", report.History)
	fmt.Fprintln(cmd.ErrOrStderr(), "hint: changes take effect on restart or the next rk auto run")
}

// rulesRollbackOptions holds the flags of "rk rules rollback".
type rulesRollbackOptions struct {
	to   string
	list bool
	file string
}

// newRulesRollbackCmd builds "rk rules rollback".
func newRulesRollbackCmd() *cobra.Command {
	opts := &rulesRollbackOptions{}
	cmd := &cobra.Command{
		Use:   "rollback [--list] | --to <backup>",
		Short: "List backups or restore a rule file",
		Long:  "Use --list to find backups or --to <backup> to restore one from the config directory.\nRestore validates the staged configuration, backs up the current file and checks the result after writing.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRulesRollback(cmd, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.list, "list", false, "List backups, newest first")
	cmd.Flags().StringVar(&opts.to, "to", "", "Restore this backup from the config directory")
	cmd.Flags().StringVar(&opts.file, "file", "", "Limit --list to this rule file")
	return cmd
}

// runRulesRollback executes the command.
func runRulesRollback(cmd *cobra.Command, opts *rulesRollbackOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)

	if opts.list && strings.TrimSpace(opts.to) != "" {
		return invalidArgument("rules rollback: choose either --list or --to")
	}
	if !opts.list && strings.TrimSpace(opts.to) == "" {
		return invalidArgument("rules rollback: specify --list or --to <backup>")
	}

	if opts.list {
		files := rules.DocumentNames
		if strings.TrimSpace(opts.file) != "" {
			if !rules.IsDocumentName(opts.file) {
				return invalidArgument("rules rollback: unknown rule filename %q", opts.file)
			}
			files = []string{opts.file}
		}
		var all []rules.Backup
		for _, file := range files {
			backups, err := rules.ListBackups(dir, file)
			if err != nil {
				return fmt.Errorf("rules rollback: %w", err)
			}
			all = append(all, backups...)
		}
		if global.json {
			return encodeJSON(cmd.OutOrStdout(), all)
		}
		out := cmd.OutOrStdout()
		if len(all) == 0 {
			fmt.Fprintf(out, "rules rollback: no backups in %s\n", dir)
			return nil
		}
		table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(table, "BACKUP\tFILE\tSIZE\tSHA256")
		for _, backup := range all {
			fmt.Fprintf(table, "%s\t%s\t%d\t%s\n",
				backup.Path, backup.File, backup.Size, shortSHA(backup.SHA256))
		}
		return table.Flush()
	}

	// Restore goes through the same "stage and validate before publishing" path
	// as apply: a corrupt or swapped backup must never reach the live document.
	plan, err := rules.PlanRestore(dir, opts.to)
	if err != nil {
		return fmt.Errorf("rules rollback: %w", err)
	}
	if !plan.Changed {
		if global.json {
			return encodeJSON(cmd.OutOrStdout(), map[string]any{
				"file": plan.File, "dir": plan.Dir, "changed": false,
				"message": "Current file matches the backup",
			})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "rules rollback: %s already matches %s\n",
			plan.File, filepath.Base(opts.to))
		return nil
	}
	issues, cleanup, err := validateStaged(plan, plan.File, plan.CandidateBytes(), plan.RestoresMissing)
	if err != nil {
		return fmt.Errorf("rules rollback: %w", err)
	}
	defer cleanup()
	if rules.HasErrors(issues) {
		for _, issue := range issues {
			fmt.Fprintln(cmd.ErrOrStderr(), issue.String())
		}
		return invalidArgument("rules rollback: backup %s failed validation (errors=%d). No changes made",
			filepath.Base(opts.to), rules.ErrorCount(issues))
	}

	result, err := rules.CommitPlan(plan, "")
	if err != nil {
		if result != nil && result.AuditErr != "" && global.json {
			if encErr := encodeJSON(cmd.OutOrStdout(), result); encErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "error: rules rollback: encode JSON report: %v\n", encErr)
			}
		}
		return fmt.Errorf("rules rollback: %w", err)
	}
	if issues := validateRulesDir(dir); rules.HasErrors(issues) {
		for _, issue := range issues {
			fmt.Fprintln(cmd.ErrOrStderr(), issue.String())
		}
		return fmt.Errorf("rules rollback: %s failed validation after restore (errors=%d). Restore with rk rules rollback --to %s",
			result.File, rules.ErrorCount(issues), result.Backup)
	}
	if global.json {
		return encodeJSON(cmd.OutOrStdout(), result)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "rules rollback: restored %s\n", filepath.Join(result.Dir, result.File))
	fmt.Fprintf(out, "  from:     %s\n", opts.to)
	fmt.Fprintf(out, "  backup:   %s (before restore)\n", result.Backup)
	fmt.Fprintf(out, "  sha256:   %s\n", result.WrittenSHA)
	fmt.Fprintf(out, "  history:  %s\n", result.History)
	return nil
}

// shortSHA renders the first 12 hex chars of a digest.
func shortSHA(digest string) string {
	if len(digest) <= 12 {
		return digest
	}
	return digest[:12]
}

// stagedCandidateDir is a scratch copy of the config directory with one document
// replaced. Validation runs against it, so a rejected candidate never touches
// the real documents.
type stagedCandidateDir struct {
	dir string
}

func (s *stagedCandidateDir) cleanup() {
	if s != nil && s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

// validateStaged is the one pre-publish validation path for apply and rollback.
//
// It stages the plan's own snapshot — the exact bytes the plan's digests were
// computed from — with one entry replaced (or removed, when the change restores
// "the document did not exist"), then runs the same validator `rk rules validate`
// uses. Staging from the snapshot (instead of re-reading the directory here)
// is what keeps "what was validated" and "what the commit refuses to overwrite"
// from being two different reads.
func validateStaged(plan *rules.Plan, file string, candidate []byte, remove bool) ([]rules.Issue, func(), error) {
	staged, err := stageCandidateDir(plan, file, candidate, remove)
	if err != nil {
		return nil, func() {}, err
	}
	return validateRulesDir(staged.dir), staged.cleanup, nil
}

// stageCandidateDir materialises the plan's snapshot plus the candidate in a temp
// directory. The candidate name is one of the seven, so the copy is simply
// "overwrite that name" — or "drop that name" for a restore-to-missing.
func stageCandidateDir(plan *rules.Plan, file string, candidate []byte, remove bool) (*stagedCandidateDir, error) {
	stage, err := os.MkdirTemp("", "rk-rules-apply-")
	if err != nil {
		return nil, err
	}
	staged := &stagedCandidateDir{dir: stage}
	files := plan.SnapshotFiles()
	for _, name := range rules.DocumentNames {
		if remove && name == file {
			continue
		}
		body, ok := files[name]
		if !ok {
			continue
		}
		if err := os.WriteFile(filepath.Join(stage, name), body, 0o600); err != nil {
			staged.cleanup()
			return nil, err
		}
	}
	if remove {
		return staged, nil
	}
	if err := os.WriteFile(filepath.Join(stage, file), candidate, 0o600); err != nil {
		staged.cleanup()
		return nil, err
	}
	return staged, nil
}
