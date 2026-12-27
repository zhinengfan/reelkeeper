package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func openSaveDecision(cmd *cobra.Command, global *globalOptions, apply bool) (*store.Store, error) {
	var s *store.Store
	var err error
	if apply {
		s, err = store.OpenExisting(cmd.Context(), downloadDBPath(global))
	} else {
		s, err = store.OpenReadOnly(downloadDBPath(global), "local_save_intent", "artifact_retention")
	}
	if err != nil {
		return nil, fmt.Errorf("library save %s: cannot open registry.db. "+registryHint, cmd.Name())
	}
	return s, nil
}

type saveOffReport struct {
	Applied      bool   `json:"applied"`
	TMDBID       int64  `json:"tmdb_id"`
	MediaType    string `json:"media_type"`
	Scope        string `json:"scope"`
	Season       *int   `json:"season,omitempty"`
	Episode      *int   `json:"episode,omitempty"`
	Mode         string `json:"mode"`
	ID           int64  `json:"id,omitempty"`
	State        string `json:"state,omitempty"`
	Revision     int64  `json:"revision,omitempty"`
	EndsFollowID int64  `json:"ends_follow_id,omitempty"`
}

func newSaveOffCmd(global *globalOptions) *cobra.Command {
	var opts saveOptions
	var apply bool
	cmd := &cobra.Command{
		Use:   "off",
		Short: "Block automatic saves until canceled (admin, preview by default)",
		Long: `Block automatic saving for a title, season or episode, even after it is favorited again.
Canceling one download does not set this block.
An episode decision overrides a season, and a season overrides the title.
A title block ends an active favorite plan. Existing manual or paused decisions at the
same scope must be canceled separately. Use cancel with the block's ID and revision to lift it.
This keeps local files and their retention. Already submitted downloads may continue.`,
		Example: "  rk library save off --tmdb 123 --season 2 --episode 3\n" +
			"  rk library save off --tmdb 123 --season 2 --episode 3 --apply",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (cmd.Flags().Changed("season") && opts.season <= 0) || (cmd.Flags().Changed("episode") && opts.episode <= 0) {
				return invalidArgument("library save off: --season and --episode must be positive when supplied")
			}
			target, err := saveTarget(&opts)
			if err != nil {
				return invalidArgument("library save off: %w", err)
			}
			s, err := openSaveDecision(cmd, global, apply)
			if err != nil {
				return err
			}
			defer s.Close()
			report := saveOffReport{Applied: apply, TMDBID: target.TMDBID, MediaType: target.MediaType,
				Scope: target.Scope, Season: target.Season, Episode: target.Episode, Mode: registry.SaveModeOff}
			if apply {
				var created registry.LocalSaveIntent
				created, err = s.CreateSaveOff(cmd.Context(), target.Key())
				report.ID, report.State, report.Revision = created.ID, created.State, created.Revision
			} else {
				report.EndsFollowID, err = s.PreviewSaveOff(cmd.Context(), target.Key())
			}
			if errors.Is(err, store.ErrExists) {
				return fmt.Errorf("library save off: %w. Check rk library save list --tmdb %d before canceling", err, target.TMDBID)
			}
			if err != nil {
				return fmt.Errorf("library save off: %w", err)
			}
			if global.json {
				return encodeJSON(cmd.OutOrStdout(), report)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "library save off: tmdb=%d media=%s scope=%s", report.TMDBID, report.MediaType, report.Scope)
			if report.Season != nil {
				fmt.Fprintf(out, " season=%d", *report.Season)
			}
			if report.Episode != nil {
				fmt.Fprintf(out, " episode=%d", *report.Episode)
			}
			if apply {
				fmt.Fprintf(out, " id=%d mode=off state=%s revision=%d (automatic saves blocked until canceled)\n", report.ID, report.State, report.Revision)
				return nil
			}
			if report.EndsFollowID != 0 {
				fmt.Fprintf(out, " ends_follow_id=%d", report.EndsFollowID)
			}
			fmt.Fprintln(out, " (preview: add --apply to block automatic saves until canceled)")
			return nil
		},
	}
	addSaveTargetFlags(cmd, &opts)
	cmd.Flags().BoolVar(&apply, "apply", false, "Record this persistent block and keep all local files")
	return cmd
}

const releaseEffect = "Release keeps the file and all other protections. It does not run cleanup. " +
	"Later cleanup may remove unprotected files."

func newSaveReleaseCmd(global *globalOptions) *cobra.Command {
	var tmdbID, artifactID, jobID int64
	var apply bool
	cmd := &cobra.Command{
		Use:   "release",
		Short: "Review or release a file's favorite retention (admin, preview by default)",
		Long: `Preview one title with --tmdb or one file with --artifact-id.
Check the title, season, episode and job before adding --apply. An upgrade can
change the job ID without changing the artifact ID. Only files with a verified
registration can be released. This checks the registry without reading the media.
protected_after_release shows whether other save protections currently cover the episode.
` + releaseEffect,
		Example: "  rk library save release --tmdb 123 --json\n" +
			"  rk library save release --artifact-id 7 --job-id 42 --apply",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if apply && (artifactID <= 0 || jobID <= 0) {
				return invalidArgument("library save release: --apply requires positive --artifact-id and --job-id from preview")
			}
			if tmdbID <= 0 && artifactID <= 0 {
				return invalidArgument("library save release: specify a positive --tmdb or --artifact-id")
			}
			if cmd.Flags().Changed("job-id") && (jobID <= 0 || artifactID <= 0) {
				return invalidArgument("library save release: a positive --job-id requires --artifact-id")
			}
			s, err := openSaveDecision(cmd, global, apply)
			if err != nil {
				return err
			}
			defer s.Close()
			if apply {
				if err := s.ReleaseFavoriteRetention(cmd.Context(), artifactID, jobID); err != nil {
					return releaseError(err)
				}
				if global.json {
					return encodeJSON(cmd.OutOrStdout(), map[string]any{
						"released": true, "artifact_id": artifactID, "job_id": jobID, "effect": releaseEffect,
					})
				}
				fmt.Fprintf(cmd.OutOrStdout(), "library save release: artifact_id=%d job_id=%d released. %s\n", artifactID, jobID, releaseEffect)
				return nil
			}
			files, err := s.PreviewFavoriteRelease(cmd.Context(), tmdbID, artifactID)
			if err != nil {
				return releaseError(err)
			}
			if artifactID != 0 && (len(files) == 0 || jobID != 0 && files[0].JobID != jobID) {
				return releaseError(store.ErrVersionConflict)
			}
			if global.json {
				return encodeJSON(cmd.OutOrStdout(), map[string]any{"released": false, "files": files, "effect": releaseEffect})
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "library save release: preview, retained files=%d. %s\n", len(files), releaseEffect)
			for _, f := range files {
				fmt.Fprintf(out, "  artifact_id=%d tmdb=%d %s S%02dE%02d job_id=%d verified=%t protected_after_release=%t\n",
					f.ArtifactID, f.TMDBID, f.MediaType, f.Season, f.Episode, f.JobID, f.Verified, f.ProtectedAfterRelease)
			}
			if len(files) > 0 {
				fmt.Fprintln(out, "To release one verified file, use --artifact-id ID --job-id JOB --apply.")
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&tmdbID, "tmdb", 0, "Preview retained files for this TMDB ID")
	cmd.Flags().Int64Var(&artifactID, "artifact-id", 0, "Registered file ID from preview")
	cmd.Flags().Int64Var(&jobID, "job-id", 0, "Expected job that produced the file (required with --apply)")
	cmd.Flags().BoolVar(&apply, "apply", false, "Confirm release of this single file's favorite retention")
	cmd.MarkFlagsMutuallyExclusive("tmdb", "artifact-id")
	return cmd
}

func releaseError(err error) error {
	if errors.Is(err, store.ErrVersionConflict) {
		return fmt.Errorf("library save release: file, job or retention changed or unverified. Preview again with --tmdb: %w", err)
	}
	return fmt.Errorf("library save release: %w", err)
}
