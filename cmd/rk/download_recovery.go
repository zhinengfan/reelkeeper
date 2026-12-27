package main

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func newPreflightCmd(global *globalOptions) *cobra.Command {
	var mediaRoot string
	cmd := &cobra.Command{
		Use: "preflight", Args: cobra.NoArgs,
		Short: "Check download history, conflicts and legacy BT keys without changing files",
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := store.InspectUpgrade(cmd.Context(), downloadDBPath(global), mediaRoot)
			if err != nil {
				return dbError(cmd, global, err)
			}
			base, err := rules.ReadSnapshot(resolveDataDir(global))
			if err != nil {
				return dbError(cmd, global, maintenanceError(err))
			}
			_, issues := legacySources(base)
			if global.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
					store.Preflight
					LegacyBTIssues []string `json:"legacy_bt_issues,omitempty"`
				}{report, issues})
			}
			for _, issue := range issues {
				fmt.Fprintln(cmd.OutOrStdout(), issue)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Schema %d → %d. %d titles, %d jobs, %d unbound, %d conflicting episodes, %d cross-instance hashes.\n", report.Version, report.Target, report.Titles, report.Jobs, report.Unbound, len(report.Conflicts), report.SharedHashes)
			fmt.Fprintf(cmd.OutOrStdout(), "Pending review: %d submissions, %d selections, %d ingests.\n", report.Unknown, report.PendingSelections, report.OpenIngests)
			if mediaRoot != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "%d registered files outside the supplied media root.\n", report.OutsideRoot)
			}
			for _, c := range report.Conflicts {
				fmt.Fprintf(cmd.OutOrStdout(), "TMDB %d S%02dE%02d: %d jobs\n", c.TMDBID, c.Season, c.Episode, c.Jobs)
			}
			for _, i := range report.Instances {
				fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %d attempts\n", i.Kind, i.Instance, i.Attempts)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&mediaRoot, "media-root", "", "Check that registered media paths are in this absolute directory")
	return cmd
}

func newDownloadResolveCmd(global *globalOptions) *cobra.Command {
	var attempt, version int64
	var outcome string
	cmd := &cobra.Command{
		Use: "resolve", Args: cobra.NoArgs,
		Short: "Release a closed job's reservation after verifying the original downloader",
		Long:  "Record that the original request was never sent or the external action ended. This releases its reservation for future downloads. Check the original device first. This command does not stop or delete external tasks.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if attempt <= 0 || version <= 0 || (outcome != "not_sent" && outcome != "ended") {
				return invalidArgument("use --attempt ID --if-version JOB_VERSION --outcome not_sent|ended")
			}
			s, err := openExistingRegistry(global, "download resolve", store.Open)
			if err != nil {
				return err
			}
			defer s.Close()
			if err := s.ResolveSubmission(cmd.Context(), attempt, version, outcome); err != nil {
				return err
			}
			if global.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"attempt": attempt, "outcome": outcome})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Recorded %s for attempt %d.\n", outcome, attempt)
			return nil
		},
	}
	cmd.Flags().Int64Var(&attempt, "attempt", 0, "Attempt ID from download show")
	cmd.Flags().Int64Var(&version, "if-version", 0, "Expected job version")
	cmd.Flags().StringVar(&outcome, "outcome", "", "Confirmed result (not_sent or ended)")
	return cmd
}
