package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func newPanelCmd(global *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "panel",
		Short: "Control the temporary setup page on this host",
		Long:  "Run these commands as the local rk serve user. Opening again revokes the previous code and session.",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "open",
		Short: "Open setup and show a one-time code in this terminal",
		RunE: func(cmd *cobra.Command, _ []string) error {
			out, ok := cmd.OutOrStdout().(*os.File)
			if global.json || !ok || !panelTerminal(out) {
				return invalidArgument("run rk panel open in an interactive terminal without --json or redirection")
			}
			control := panel.Control{DataDir: resolveDataDir(global)}
			opening, err := control.Open(cmd.Context())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(out, "Open %s\nOne-time code  %s\nExpires  %s\n",
				opening.URL, opening.Code, opening.ExpiresAt.Local().Format(time.RFC3339))
			return err
		},
	}, &cobra.Command{
		Use:   "status",
		Short: "Check the setup listener without revealing the code",
		RunE: func(cmd *cobra.Command, _ []string) error {
			control := panel.Control{DataDir: resolveDataDir(global)}
			status, err := control.Status(cmd.Context())
			if err != nil {
				return err
			}
			return printPanelStatus(cmd, global.json, status)
		},
	}, &cobra.Command{
		Use:   "close",
		Short: "Revoke setup access and release the port without stopping playback",
		RunE: func(cmd *cobra.Command, _ []string) error {
			control := panel.Control{DataDir: resolveDataDir(global)}
			if err := control.Close(cmd.Context()); err != nil {
				return err
			}
			return printPanelStatus(cmd, global.json, panel.Status{})
		},
	})
	return cmd
}

func printPanelStatus(cmd *cobra.Command, asJSON bool, status panel.Status) error {
	if asJSON {
		return encodeJSON(cmd.OutOrStdout(), status)
	}
	if !status.Open {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Setup is closed")
		return err
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Setup is open at %s (paired=%t)\n", status.URL, status.Paired)
	return err
}

func newAgentCmd(global *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Use the restricted local socket for authorized downloads",
		Long:  "The agent needs only the agent socket under the config directory. The setup page can stay closed.",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show the current revision and allowed downloaders",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client := panel.AgentClient{DataDir: resolveDataDir(global)}
			report, err := client.Status(cmd.Context())
			if err != nil {
				return err
			}
			return printAgentReport(cmd, global.json, report)
		},
	}, newAgentChangeCmd(global, "preview", "Preview a change without applying it"),
		newAgentChangeCmd(global, "apply", "Apply a change to the selected revision"))
	return cmd
}

func newAgentChangeCmd(global *globalOptions, name, short string) *cobra.Command {
	var stdin bool
	var action string
	var draft panel.AgentDraft
	var change panel.Change[panel.AgentDraft]
	example := "  rk agent " + name + " --downloader office --base-revision v1 --request-id change-1"
	if name == "preview" {
		example += "\n" + `  printf '%s' '{"action":"why","tmdb":123,"season":2,"episode":3}' | rk agent preview --stdin --json`
	}
	cmd := &cobra.Command{
		Use: name, Short: short,
		Long: short + ". Changes require --request-id and --base-revision.\n" +
			"Select a downloader or submit one action. Use --stdin for a single JSON draft instead of action flags.\n" +
			"Check wakes enabled sync, planning and download stages. It may contact configured services.\n" +
			"Preview also supports status, unmatched and why. Use why with --tmdb, --season and --episode.\n" +
			"Unmatched lists unresolved favorites by short panel reference. Matching requires the setup panel.\n" +
			"Why reads the recorded blocker, original target and check times without contacting a downloader.",
		Example: example,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if stdin {
				input, err := panel.ReadAgentDraft(cmd.InOrStdin())
				if err != nil {
					return invalidArgument("expected one JSON agent draft of at most 4096 bytes")
				}
				change.Draft = input
			} else {
				draft.Action = panel.AgentAction(action)
				change.Draft = &draft
			}
			client := panel.AgentClient{DataDir: resolveDataDir(global)}
			call := client.Preview
			if name == "apply" {
				call = client.Apply
			}
			report, err := call(cmd.Context(), change)
			if errors.Is(err, panel.ErrInvalid) {
				return invalidArgument("check the action, its arguments, base revision and request ID")
			}
			if err != nil {
				return err
			}
			return printAgentReport(cmd, global.json, report)
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&stdin, "stdin", false, "Read the draft object from standard input")
	flags.StringVar(&change.BaseRevision, "base-revision", "", "Expected revision from rk agent status")
	flags.StringVar(&change.RequestID, "request-id", "", "Unique change ID. Reuse only for the same change")
	flags.StringVar(&draft.DefaultDownloaderID, "downloader", "", "Approved ID from rk agent status")
	flags.StringVar(&action, "action", "", "check, submit, pause, retry or preference. Preview also accepts status, unmatched and why")
	flags.Int64Var(&draft.TMDBID, "tmdb", 0, "TMDB ID for a submission or query")
	flags.IntVar(&draft.Season, "season", 0, "Season for a submission or query")
	flags.IntVar(&draft.Episode, "episode", 0, "Episode number. Omit to submit the season")
	flags.Int64Var(&draft.JobID, "job-id", 0, "Job ID for pause or retry")
	flags.Int64Var(&draft.IfVersion, "if-version", 0, "Expected version for pause or retry")
	flags.StringVar(&draft.Preferred, "preferred", "", "Preferred resolution, for example 1080p")
	flags.BoolVar(&draft.AcceptUnknownSeeders, "accept-unknown-seeders", false, "Accept unknown seeder count only for this inbox item")
	flags.StringVar(&draft.InboxID, "inbox-id", "", "Optional inbox item ID for a submission")
	for _, flag := range []string{"downloader", "action", "tmdb", "season", "episode", "job-id", "if-version", "preferred", "inbox-id", "accept-unknown-seeders"} {
		cmd.MarkFlagsMutuallyExclusive("stdin", flag)
	}
	return cmd
}

func printAgentReport(cmd *cobra.Command, asJSON bool, report panel.AgentReport) error {
	if !report.Safe() {
		return panel.ErrUnavailable
	}
	if asJSON {
		return encodeJSON(cmd.OutOrStdout(), report)
	}
	var text strings.Builder
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(&text, "%s  %s\n", label, value)
		}
	}
	line("Revision", report.Revision)
	line("Running revision", report.RunningRevision)
	line("Default downloader", report.DefaultDownloaderID)
	if p := report.Preference; p != nil {
		fmt.Fprintf(&text, "Preferred quality  %s -> %s (new jobs only)\n", strings.Join(p.Previous, ", "), p.Preferred)
	}
	if old := report.PreviousDownloader; old != nil {
		fmt.Fprintf(&text, "Previous downloader  %s (%d jobs)", old.InstanceID, old.Count)
		if len(old.JobIDs) != 0 {
			fmt.Fprintf(&text, " %v", old.JobIDs)
		}
		if old.Count > len(old.JobIDs) {
			fmt.Fprintf(&text, " (first %d shown)", len(old.JobIDs))
		}
		text.WriteByte('\n')
	}
	line("Approved downloaders", strings.Join(report.Downloaders, ", "))
	line("State", report.State)
	line("Reason", report.Reason)
	if h := report.BusinessHealth; h != nil {
		fmt.Fprintf(&text, "Business health  %s\nRegistry snapshots  %s (%d)\n", h.State, h.Snapshot.State, h.Snapshot.Count)
		for _, s := range h.Stages {
			fmt.Fprintf(&text, "%s  %s\n", strings.TrimSpace(s.Stage+" "+s.Source+" "+s.Account), strings.TrimSpace(s.State+" "+s.Reason))
		}
	}
	if report.JobID != 0 {
		fmt.Fprintf(&text, "Job  %d (version %d)\n", report.JobID, report.Version)
	}
	if report.State == "unmatched" {
		fmt.Fprintf(&text, "Unmatched favorites  %d (showing %d)\n", report.Count, len(report.Unmatched))
		for _, item := range report.Unmatched {
			fmt.Fprintf(&text, "%s  %s  %s", item.Ref, item.MediaType, item.Reason)
			if item.TMDBID > 0 {
				fmt.Fprintf(&text, "  TMDB %d", item.TMDBID)
			}
			fmt.Fprintf(&text, "  authorized=%t  can_match=%t\n", item.Authorized, item.CanMatch)
		}
		if report.Count > 0 {
			line("Next step", "Review the short references in the setup panel. Only an administrator can confirm a match.")
		}
	}
	if why := report.Why; why != nil {
		if why.Reason != report.Reason {
			line("Blocker", why.Reason)
		}
		if why.AttemptID != 0 {
			fmt.Fprintf(&text, "Attempt  %d\n", why.AttemptID)
		}
		line("Channel", why.Channel)
		line("Original instance", why.InstanceID)
		line("Submission", why.SubmissionState)
		if why.LastSeenAt != 0 {
			line("Last seen", formatUnix(why.LastSeenAt))
		}
		if why.NextCheckAt != 0 {
			line("Next check", formatUnix(why.NextCheckAt))
		}
		if why.NextStep != "" {
			step := whyText(why.NextStep)
			switch {
			case why.NextStep == "resume_job":
				step = "Use retry to resume this paused job."
			case why.NextStep == "check_drive":
				step = "Check the original drive account for the transfer or fetch."
			case why.NextStep == "check_downloader" && why.SubmissionState == "unknown":
				step = "Check the original downloader for the missing receipt. Do not submit a second request."
			}
			line("Next step", step)
		}
	}
	if report.Count != 0 && report.State != "unmatched" {
		fmt.Fprintf(&text, "Count  %d\n", report.Count)
	}
	if report.RestartRequired {
		text.WriteString("Restart required\n")
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), text.String())
	return err
}
