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
			"Preview also supports status and why. Use why with --tmdb, --season and --episode.",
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
	flags.StringVar(&action, "action", "", "submit, pause, retry or preference")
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
	if asJSON {
		return encodeJSON(cmd.OutOrStdout(), report)
	}
	var text strings.Builder
	for _, line := range []struct{ label, value string }{
		{"Revision", report.Revision},
		{"Running revision", report.RunningRevision},
		{"Default downloader", report.DefaultDownloaderID},
		{"Approved downloaders", strings.Join(report.Downloaders, ", ")},
		{"State", report.State},
		{"Reason", report.Reason},
	} {
		if line.value != "" {
			fmt.Fprintf(&text, "%s  %s\n", line.label, line.value)
		}
	}
	if h := report.BusinessHealth; h != nil {
		fmt.Fprintf(&text, "Business health  %s\nRegistry snapshots  %s (%d)\n", h.State, h.Snapshot.State, h.Snapshot.Count)
		for _, s := range h.Stages {
			fmt.Fprintf(&text, "%s  %s\n", strings.TrimSpace(s.Stage+" "+s.Source+" "+s.Account), strings.TrimSpace(s.State+" "+s.Reason))
		}
	}
	if report.JobID != 0 {
		fmt.Fprintf(&text, "Job  %d (version %d)\n", report.JobID, report.Version)
	}
	if report.Count != 0 {
		fmt.Fprintf(&text, "Count  %d\n", report.Count)
	}
	if report.RestartRequired {
		text.WriteString("Restart required\n")
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), text.String())
	return err
}
