package main

// "rk library state": read the synced behaviour rows.
//
// user_state is the input an Agent turns into rules: which titles the user
// favourited, how far they watched, when the sync last saw them. Before this
// command the only way to read it was to open SQLite and know the schema.
//
// The read is done through store.OpenReadOnly, the repo's single read-only
// contract: it never creates the file, never migrates, and rejects an old or
// malformed schema instead of quietly writing. That matters here because this
// command is meant to be safe on a live deployment.

import (
	"fmt"
	"path/filepath"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

// libraryStateOptions holds the flags of "rk library state".
type libraryStateOptions struct {
	favorited bool
	watching  bool
}

// newLibraryStateCmd builds "rk library state".
func newLibraryStateCmd() *cobra.Command {
	opts := &libraryStateOptions{}
	cmd := &cobra.Command{
		Use:   "state",
		Short: "List favorites, watch progress and last sync times",
		Long: `Read user_state without syncing. Favorites appear first, then higher progress,
then ascending TMDB ID. Unknown values remain null in JSON.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLibraryState(cmd, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.favorited, "favorited", false, "Favorites only")
	cmd.Flags().BoolVar(&opts.watching, "watching", false, "Only titles with watch progress")
	return cmd
}

// libraryStateReport is the --json document of "rk library state".
type libraryStateReport struct {
	RegistryPath string               `json:"registry_path"`
	Total        int                  `json:"total"`
	Favorited    int                  `json:"favorited"`
	Watching     int                  `json:"watching"`
	Rows         []store.UserStateRow `json:"rows"`
}

// runLibraryState executes the command.
func runLibraryState(cmd *cobra.Command, opts *libraryStateOptions) error {
	global := globalFlags(cmd)
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")

	registryStore, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return fmt.Errorf("library state: %w", registryReadError(err))
	}
	defer registryStore.Close()

	rows, err := registryStore.ListUserStates(cmd.Context())
	if err != nil {
		return fmt.Errorf("library state: %w", err)
	}

	report := libraryStateReport{RegistryPath: dbPath, Total: len(rows)}
	filtered := make([]store.UserStateRow, 0, len(rows))
	for _, row := range rows {
		if row.Favorited != nil && *row.Favorited {
			report.Favorited++
		}
		if row.WatchedTo != nil && *row.WatchedTo > 0 {
			report.Watching++
		}
		if opts.favorited && (row.Favorited == nil || !*row.Favorited) {
			continue
		}
		if opts.watching && (row.WatchedTo == nil || *row.WatchedTo <= 0) {
			continue
		}
		filtered = append(filtered, row)
	}
	report.Rows = filtered

	if global.json {
		return encodeJSON(cmd.OutOrStdout(), report)
	}

	out := cmd.OutOrStdout()
	if len(filtered) == 0 {
		fmt.Fprintf(out, "library state: %s no matching user_state records (%d total). Run rk library sync first\n",
			dbPath, report.Total)
		return nil
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "TMDB\tTYPE\tYEAR\tFAV\tWATCHED\tSTATE\tNAME")
	for _, row := range filtered {
		fav := "-"
		if row.Favorited != nil {
			if *row.Favorited {
				fav = "yes"
			} else {
				fav = "no"
			}
		}
		watched := "-"
		if row.WatchedTo != nil {
			watched = fmt.Sprintf("%d", *row.WatchedTo)
		}
		year := "-"
		if row.Year != nil {
			year = fmt.Sprintf("%d", *row.Year)
		}
		mediaType := "-"
		if row.MediaType != nil {
			mediaType = *row.MediaType
		}
		state := "-"
		if row.State != nil {
			state = *row.State
		}
		name := "-"
		if row.NameZH != nil && *row.NameZH != "" {
			name = *row.NameZH
		} else if row.NameEN != nil && *row.NameEN != "" {
			name = *row.NameEN
		}
		fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			row.TMDBID, mediaType, year, fav, watched, state, name)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "rows=%d favorites=%d in_progress=%d\n", len(filtered), report.Favorited, report.Watching)
	return nil
}
