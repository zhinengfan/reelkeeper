package main

// `rk library check` — the registry-side consistency check a rebuilt test
// library needs before anyone trusts it again. Division of labour with
// `rk doctor`: doctor covers artifact table vs disk (is the file there, is
// verified_at expired); this command covers artifact table vs episode / title /
// source (is the registration self-consistent). Checks use the current registry
// schema. The operation guide explains repair and backup; this command checks
// internal consistency and catches the "artifact deleted but episode still
// materialized" case that made backfill a no-op on 2026-10-28.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

// libraryCheckReport is the machine-readable result of `rk library check`.
type libraryCheckReport struct {
	Registry  string `json:"registry"`
	Artifacts int    `json:"artifacts"`
	// WithdrawalMarkers is the number of persisted withdrawal markers.
	// Withdrawn coordinates are excluded from both audits on purpose: the marker
	// explains the missing file, so reporting it as an inconsistency would make an
	// intentional withdrawal look like the 2026-10-28 bug.
	WithdrawalMarkers int                `json:"withdrawal_markers,omitempty"`
	EpisodeGaps       int                `json:"episode_problem_count"`
	Problems          int                `json:"problems"`
	ArtifactGap       []artifactCheckRow `json:"artifact_problems,omitempty"`
	EpisodeGap        []episodeCheckRow  `json:"episode_problems,omitempty"`
}

// artifactCheckRow is one artifact row whose neighbours disagree.
type artifactCheckRow struct {
	TitleName    string `json:"title_name"`
	ArtifactID   int64  `json:"artifact_id"`
	TMDBID       *int64 `json:"tmdb_id,omitempty"`
	Season       *int   `json:"season,omitempty"`
	Episode      *int   `json:"episode,omitempty"`
	Path         string `json:"path,omitempty"`
	TitleState   string `json:"title_state,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	EpisodeState string `json:"episode_state,omitempty"`
	Reason       string `json:"reason"`
}

// episodeCheckRow is one episode row that claims progress without a file.
type episodeCheckRow struct {
	TitleName string `json:"title_name"`
	TMDBID    int64  `json:"tmdb_id"`
	Season    int    `json:"season"`
	Episode   int    `json:"episode"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
}

// newLibraryCheckCmd builds "rk library check".
func newLibraryCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Check artifact, episode and title records for inconsistencies",
		Long: `Check for missing titles, missing TV coordinates and discrepancies between
materialized episodes and registered artifacts. Movies need no episode coordinates.
Issues return a nonzero exit code. Use rk doctor to inspect files on disk.
Preview repairs with rk library reconcile --title <name-or-id>.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLibraryCheck(cmd)
		},
	}
}

func runLibraryCheck(cmd *cobra.Command) error {
	asJSON, err := cmd.Flags().GetBool("json")
	if err != nil {
		return fmt.Errorf("library check: read --json: %w", err)
	}
	configPath, err := cmd.Flags().GetString("config")
	if err != nil {
		return fmt.Errorf("library check: read --config: %w", err)
	}

	dbPath := registryDBPath(configPath)
	// A missing registry is an operator error.
	if _, statErr := os.Stat(dbPath); statErr != nil {
		return fmt.Errorf("library check: registry %q: %w", dbPath, registryReadError(statErr))
	}
	st, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return fmt.Errorf("library check: open registry %q: %w", dbPath, err)
	}
	defer st.Close()

	report, err := auditLibrary(cmd.Context(), st)
	if err != nil {
		return err
	}
	report.Registry = dbPath

	if asJSON {
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(report); err != nil {
			return fmt.Errorf("library check: encode report: %w", err)
		}
	} else if err := writeLibraryCheckText(cmd.OutOrStdout(), report); err != nil {
		return err
	}

	if report.Problems > 0 {
		return fmt.Errorf("library check: %d inconsistencies found (read-only)", report.Problems)
	}
	return nil
}

// auditLibrary runs both audits and assembles the report.
func auditLibrary(ctx context.Context, st *store.Store) (*libraryCheckReport, error) {
	artifacts, err := st.AuditArtifacts(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library check: %w", err)
	}
	episodes, err := st.AuditEpisodes(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library check: %w", err)
	}
	all, err := st.ListArtifacts(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library check: %w", err)
	}

	report := &libraryCheckReport{Artifacts: len(all)}
	if markers, markerErr := st.ListWithdrawals(ctx, 0); markerErr == nil {
		report.WithdrawalMarkers = len(markers)
	} else {
		return nil, fmt.Errorf("library check: read withdrawal markers: %w", markerErr)
	}
	for _, gap := range artifacts {
		row := artifactCheckRow{
			TitleName:    gap.TitleName,
			ArtifactID:   gap.Artifact.ID,
			TMDBID:       gap.Artifact.TMDBID,
			Season:       gap.Artifact.Season,
			Episode:      gap.Artifact.Episode,
			TitleState:   gap.TitleState,
			MediaType:    gap.MediaType,
			EpisodeState: derefString(gap.EpisodeState),
			Reason:       gap.Reason,
		}
		if gap.Artifact.Path != nil {
			row.Path = *gap.Artifact.Path
		}
		report.ArtifactGap = append(report.ArtifactGap, row)
	}
	for _, gap := range episodes {
		report.EpisodeGap = append(report.EpisodeGap, episodeCheckRow{
			TitleName: gap.TitleName,
			TMDBID:    gap.TMDBID,
			Season:    gap.Season,
			Episode:   gap.Episode,
			State:     gap.State,
			Reason:    gap.Reason,
		})
	}
	sort.Slice(report.ArtifactGap, func(i, j int) bool {
		return report.ArtifactGap[i].ArtifactID < report.ArtifactGap[j].ArtifactID
	})
	report.EpisodeGaps = len(report.EpisodeGap)
	report.Problems = len(report.ArtifactGap) + len(report.EpisodeGap)
	return report, nil
}

// writeLibraryCheckText renders the human report.
func writeLibraryCheckText(out io.Writer, report *libraryCheckReport) error {
	if _, err := fmt.Fprintf(out, "registry: %s\nartifact rows: %d\n", report.Registry, report.Artifacts); err != nil {
		return err
	}
	if report.WithdrawalMarkers > 0 {
		if _, err := fmt.Fprintf(out, "withdrawn: %d markers (expected absences excluded, see rk library withdraw --list)\n",
			report.WithdrawalMarkers); err != nil {
			return err
		}
	}
	if report.Problems == 0 {
		_, err := fmt.Fprintf(out, "OK: artifact, episode and title records agree\n")
		return err
	}

	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if len(report.ArtifactGap) > 0 {
		if _, err := fmt.Fprintln(writer, "\nArtifact issues:"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(writer, "  id\ttmdb\ttitle\ttype\tS/E\ttitle_state\tepisode_state\treason\tpath"); err != nil {
			return err
		}
		for _, row := range report.ArtifactGap {
			if _, err := fmt.Fprintf(writer, "  %d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				row.ArtifactID, formatInt64Ptr(row.TMDBID), orDash(row.TitleName), orDash(row.MediaType),
				formatSeasonEpisode(row.Season, row.Episode),
				orDash(row.TitleState), orDash(row.EpisodeState), row.Reason, orDash(row.Path)); err != nil {
				return err
			}
		}
	}
	if len(report.EpisodeGap) > 0 {
		if _, err := fmt.Fprintln(writer, "\nEpisode issues:"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(writer, "  tmdb\ttitle\tS/E\tstate\treason"); err != nil {
			return err
		}
		for _, row := range report.EpisodeGap {
			if _, err := fmt.Fprintf(writer, "  %d\t%s\tS%02dE%02d\t%s\t%s\n",
				row.TMDBID, orDash(row.TitleName), row.Season, row.Episode, orDash(row.State), row.Reason); err != nil {
				return err
			}
		}
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(out, "\n%d issues. Preview repairs with rk library reconcile. See docs/operations.md for backups.\n",
		report.Problems)
	return err
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func formatInt64Ptr(value *int64) string {
	if value == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *value)
}

func formatSeasonEpisode(season, episode *int) string {
	if season == nil || episode == nil {
		return "-"
	}
	return fmt.Sprintf("S%02dE%02d", *season, *episode)
}

func orDash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}
