package main

// `rk episode dates` — the on-demand half of the date coordinate.
// `episode.air_date` lets playback map a CMS line named 20250105 /
// 第20250105期 / E449.151010 onto (season, episode), but playback never fetches
// metadata, so a library whose episode rows predate the column needs an
// explicit refresh; `rk auto` runs the same function for the titles it works on.
// It is deliberately separate from the materialization budget: the round cap
// (limits.max_episodes_per_title) decides what is written to disk, while
// airDateRefreshLimit decides how many rows one call annotates — an 828-episode
// variety show keeps its real total in the episode table, so dates of episodes
// 61..N must be fillable without materializing them.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

type episodeDatesOptions struct {
	title    string
	season   int
	limit    int
	maxRows  int
	after    int64
	apply    bool
	tmdbBase string
	sources  string
}

// episodeDatesTitle is one title's refresh outcome.
type episodeDatesTitle struct {
	TMDBID int64  `json:"tmdb_id"`
	Name   string `json:"name"`
	Season int    `json:"season"`
	// MissingBefore is how many registered episodes had no air_date before this
	// call (0 for a title that was already annotated).
	MissingBefore int `json:"missing_before"`
	Filled        int `json:"filled"`
	Deferred      int `json:"deferred"`
	WithoutDate   int `json:"without_date"`
	// Error is the TMDB/registry failure for this title, if any. One bad title
	// must not stop the others.
	Error string `json:"error,omitempty"`
}

// episodeDatesReport is the command's output (text and --json).
type episodeDatesReport struct {
	DryRun   bool                `json:"dry_run"`
	Season   int                 `json:"season"`
	Limit    int                 `json:"limit_per_title"`
	Titles   []episodeDatesTitle `json:"titles"`
	Filled   int                 `json:"filled"`
	Deferred int                 `json:"deferred"`
	// WithoutDay counts episodes whose TMDB entry has no air_date at all.
	WithoutDay int `json:"without_date"`
	// MissingTitles is how many titles the registry still reports as undated
	// before this window; After is the cursor this call started from, NextAfter
	// the one to pass next time, and Wrapped says the window ran past the end.
	MissingTitles int      `json:"missing_titles"`
	After         int64    `json:"after"`
	NextAfter     int64    `json:"next_after"`
	Wrapped       bool     `json:"wrapped,omitempty"`
	Errors        []string `json:"errors,omitempty"`
}

func newEpisodeDatesCmd(global *globalOptions) *cobra.Command {
	opts := &episodeDatesOptions{season: 1, apply: false}
	cmd := &cobra.Command{
		Use:   "dates",
		Short: "Fill missing episode air dates from TMDB",
		Long: "Date-based playback needs episode.air_date to map labels like 20250105\n" +
			"or E449.151010 to season and episode numbers.\n" +
			"Missing dates return date_unmapped without guessing by position.\n\n" +
			"Fetch a TMDB episode list for each selected show and fill missing dates.\n" +
			"Keep existing dates. The --max-rows budget (default 400) is independent\n" +
			"of the file limit limits.max_episodes_per_title.\n\n" +
			"Preview opens the registry read-only without creation or migration.\n" +
			"Incompatible schemas fail. Use --apply to save dates.\n\n" +
			"Rotate through shows by tmdb_id using --after or the automation.run count.\n" +
			"Pass next_after to the next invocation to continue.\n" +
			"This keeps shows without dates from blocking other shows.\n\n" +
			"Requires TMDB_API_KEY.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runEpisodeDates(cmd, global, opts)
		},
	}
	cmd.Flags().StringVar(&opts.title, "title", "", "Exact Chinese or English title or TMDB ID (otherwise use --limit)")
	cmd.Flags().IntVar(&opts.season, "season", 1, "Season number")
	cmd.Flags().IntVar(&opts.limit, "limit", 20, "Show limit without --title (0 for all)")
	cmd.Flags().IntVar(&opts.maxRows, "max-rows", 0, "Episode budget per show, 0 uses the default of "+fmt.Sprint(airDateRefreshLimit))
	cmd.Flags().Int64Var(&opts.after, "after", 0, "Resume after this TMDB ID (next_after), 0 rotates by automation round")
	cmd.Flags().BoolVar(&opts.apply, "apply", false, "Write registry.episode.air_date")
	cmd.Flags().StringVar(&opts.tmdbBase, "tmdb-base", "", "TMDB API base URL")
	cmd.Flags().StringVar(&opts.sources, "sources", "", "Path to sources.yaml for data directory lookup (default --config)")
	return cmd
}

func runEpisodeDates(cmd *cobra.Command, global *globalOptions, opts *episodeDatesOptions) error {
	if opts.season <= 0 {
		return invalidArgument("episode dates: --season %d must be >= 1", opts.season)
	}
	if opts.limit < 0 {
		return invalidArgument("episode dates: --limit %d must be >= 0", opts.limit)
	}
	if opts.maxRows < 0 {
		return invalidArgument("episode dates: --max-rows %d must be >= 0", opts.maxRows)
	}
	ctx := cmd.Context()
	dbPath := filepath.Join(resolveDataDir(global), "registry.db")
	st, err := openEpisodeDatesStore(dbPath, opts.apply)
	if err != nil {
		return fmt.Errorf("episode dates: %w", err)
	}
	defer st.Close()

	report := episodeDatesReport{DryRun: !opts.apply, Season: opts.season, Limit: refreshRowLimit(opts)}
	window, err := listAirDateRefreshTitles(ctx, st, opts, &report)
	if err != nil {
		return fmt.Errorf("episode dates: %w", err)
	}
	if len(window.titles) == 0 {
		return renderEpisodeDatesReport(cmd, global, report)
	}
	titles := window.titles
	report.After = window.after
	report.NextAfter = window.next
	report.Wrapped = window.wrapped
	if err != nil {
		return fmt.Errorf("episode dates: %w", err)
	}
	if len(titles) == 0 {
		report := episodeDatesReport{DryRun: !opts.apply, Season: opts.season, Limit: refreshRowLimit(opts)}
		return renderEpisodeDatesReport(cmd, global, report)
	}

	client := tmdb.New(metadataConfig(global, opts.tmdbBase))
	for _, title := range titles {
		row := episodeDatesTitle{TMDBID: title.TMDBID, Name: airDateTitleName(&title), Season: opts.season}
		existing, listErr := st.ListEpisodes(ctx, title.TMDBID, opts.season, 0)
		if listErr != nil {
			row.Error = fmt.Sprintf("read episodes: %v", listErr)
			report.Errors = append(report.Errors, fmt.Sprintf("tmdb %d: %v", title.TMDBID, listErr))
			report.Titles = append(report.Titles, row)
			continue
		}
		row.MissingBefore = countEpisodesWithoutAirDate(existing)

		episodes, fetchErr := client.EpisodesOfSeason(ctx, title.TMDBID, opts.season)
		if fetchErr != nil {
			row.Error = fmt.Sprintf("fetch TMDB episode list: %v", fetchErr)
			report.Errors = append(report.Errors, fmt.Sprintf("tmdb %d: %v", title.TMDBID, fetchErr))
			report.Titles = append(report.Titles, row)
			continue
		}
		refreshed := refreshEpisodeAirDates(ctx, st, title.TMDBID, opts.season, episodes,
			airDateRefreshOptions{Limit: refreshRowLimit(opts), Apply: opts.apply})
		row.Filled = refreshed.Filled
		row.Deferred = refreshed.Deferred
		row.WithoutDate = refreshed.WithoutDate
		if len(refreshed.Errors) > 0 {
			row.Error = strings.Join(refreshed.Errors, "; ")
			report.Errors = append(report.Errors, refreshed.Errors...)
		}
		report.Filled += row.Filled
		report.Deferred += row.Deferred
		report.WithoutDay += row.WithoutDate
		report.Titles = append(report.Titles, row)
	}
	if err := renderEpisodeDatesReport(cmd, global, report); err != nil {
		return err
	}
	if len(report.Errors) > 0 {
		// Fail loudly but after the report: a partially refreshed library is still
		// useful information, and a non-zero exit keeps cron from calling it clean.
		// The first error is quoted because "N 部剧有错误" alone does not tell an
		// operator that the TMDB key is missing.
		return fmt.Errorf("episode dates: %d errors, first: %s", len(report.Errors), report.Errors[0])
	}
	return nil
}

// airDateWindow is one rotating page of the undated-title list.
type airDateWindow struct {
	titles  []registry.Title
	after   int64
	next    int64
	wrapped bool
}

// openEpisodeDatesStore opens the registry for this command.
//
// Preview opens an existing registry read-only.
func openEpisodeDatesStore(path string, apply bool) (*store.Store, error) {
	if apply {
		st, err := store.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open registry %q for --apply: %w", path, err)
		}
		return st, nil
	}
	st, err := store.OpenReadOnly(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("registry %q missing, dry-run cannot create it: %w", path, registryReadError(err))
		}
		if errors.Is(err, store.ErrSchemaIncompatible) {
			return nil, fmt.Errorf("open registry read-only: %w", err)
		}
		return nil, err
	}
	return st, nil
}

// listAirDateRefreshTitles picks one rotating window of undated titles.
//
// The previous version asked the store for `ORDER BY tmdb_id LIMIT n`, so
// a title whose TMDB never returns a date stayed at the head of every call and
// the titles behind it were never refreshed. The window now follows the same
// rotation the lifecycle engine uses for its limited AdvanceAll passes
// (selectAdvanceWindow): a keyset cursor (--after, reported back as next_after)
// plus a round seed, so repeated calls advance even when the head never finishes.
//
// The seed is the number of `automation.run` events, i.e. how many `rk auto`
// rounds this registry has already seen. That is the same signal the engine uses
// (advanceRoundSeedValue), so a timer-driven deployment rotates on its own; a
// CLI-only library can resume explicitly with --after/next_after. Dry runs read
// the seed but never write it (the event is written by rk auto, not here).
func listAirDateRefreshTitles(ctx context.Context, st *store.Store, opts *episodeDatesOptions, report *episodeDatesReport) (airDateWindow, error) {
	if strings.TrimSpace(opts.title) != "" {
		title, err := resolveAirDateTitle(ctx, st, strings.TrimSpace(opts.title))
		if err != nil {
			return airDateWindow{}, err
		}
		if !strings.EqualFold(strings.TrimSpace(title.MediaType), "tv") {
			return airDateWindow{}, fmt.Errorf("%s is not a series (media_type=%q), no episode dates",
				airDateTitleName(title), title.MediaType)
		}
		return airDateWindow{titles: []registry.Title{*title}, after: 0, next: title.TMDBID}, nil
	}
	ids, err := st.ListTitlesMissingAirDate(ctx, opts.season)
	if err != nil {
		return airDateWindow{}, err
	}
	report.MissingTitles = len(ids)
	seed := 0
	if rounds, countErr := st.CountEventsByTopic(ctx, events.TopicAutomationRun); countErr == nil {
		seed = rounds
	}
	page, next, wrapped := airDateWindowIDs(ids, opts.after, seed, opts.limit)
	titles := make([]registry.Title, 0, len(page))
	for _, id := range page {
		title, err := st.GetTitle(ctx, id)
		if err != nil {
			return airDateWindow{}, fmt.Errorf("read title %d: %w", id, err)
		}
		titles = append(titles, *title)
	}
	return airDateWindow{titles: titles, after: opts.after, next: next, wrapped: wrapped}, nil
}

// airDateWindowIDs selects the next window of ids and the cursor to resume from.
//
// It is deliberately the same shape as lifecycle.selectAdvanceWindow (keyset
// cursor, wrap-around, round-seeded start when no cursor was given), because two
// different rotation rules would be two different fairness promises. quota <= 0
// means "everything".
func airDateWindowIDs(ids []int64, afterID int64, seed, quota int) (page []int64, next int64, wrapped bool) {
	total := len(ids)
	if total == 0 {
		return nil, afterID, false
	}
	start := 0
	switch {
	case afterID != 0:
		// Keyset cursor: continue after the last id this caller saw. No id after it
		// means the window wrapped to the head.
		start = total
		for i, id := range ids {
			if id > afterID {
				start = i
				break
			}
		}
	case seed > 0 && quota > 0:
		// No cursor: start at a rotating offset so repeated rounds advance. The
		// arithmetic is shared with the round's other bounded pass (window.go).
		start = rotationStart(total, seed, quota)
	}
	if start >= total {
		start = 0
		wrapped = true
	}
	count := total
	if quota > 0 && quota < total {
		count = quota
	}
	page = make([]int64, 0, count)
	for i := 0; i < count; i++ {
		index := start + i
		if index >= total {
			index -= total
			wrapped = true
		}
		page = append(page, ids[index])
	}
	return page, page[len(page)-1], wrapped
}

// resolveAirDateTitle accepts a TMDB id or an exact title in either language,
// searching the tv titles only (a movie has no air_date to fill).
func resolveAirDateTitle(ctx context.Context, st *store.Store, filter string) (*registry.Title, error) {
	if id, err := strconv.ParseInt(filter, 10, 64); err == nil && id > 0 {
		title, getErr := st.GetTitle(ctx, id)
		if getErr != nil {
			return nil, fmt.Errorf("unregistered TMDB ID %d: %w", id, getErr)
		}
		return title, nil
	}
	matches := make([]registry.Title, 0, 2)
	for _, state := range []registry.State{
		registry.StateDiscovered, registry.StateMatched, registry.StateSourced,
		registry.StateMaterialized, registry.StateAvailable, registry.StateWatching,
	} {
		titles, err := st.ListTitlesByState(ctx, state, 0)
		if err != nil {
			return nil, err
		}
		for i := range titles {
			if airDateTitleMatches(&titles[i], filter) {
				matches = append(matches, titles[i])
			}
		}
	}
	switch len(matches) {
	case 0:
		return nil, invalidArgument("no registered show named %q, --title also accepts TMDB IDs", filter)
	case 1:
		return &matches[0], nil
	default:
		return nil, invalidArgument("%q matches %d shows, specify the TMDB ID", filter, len(matches))
	}
}

func airDateTitleMatches(title *registry.Title, filter string) bool {
	if title == nil {
		return false
	}
	for _, name := range []*string{title.NameZH, title.NameEN} {
		if name != nil && strings.EqualFold(strings.TrimSpace(*name), filter) {
			return true
		}
	}
	return false
}

func airDateTitleName(title *registry.Title) string {
	if title == nil {
		return ""
	}
	for _, name := range []*string{title.NameZH, title.NameEN} {
		if name != nil && strings.TrimSpace(*name) != "" {
			return strings.TrimSpace(*name)
		}
	}
	return fmt.Sprintf("tmdb %d", title.TMDBID)
}

func countEpisodesWithoutAirDate(episodes []registry.Episode) int {
	missing := 0
	for _, episode := range episodes {
		if episode.AirDate == nil || strings.TrimSpace(*episode.AirDate) == "" {
			missing++
		}
	}
	return missing
}

func refreshRowLimit(opts *episodeDatesOptions) int {
	if opts != nil && opts.maxRows > 0 {
		return opts.maxRows
	}
	return airDateRefreshLimit
}

func renderEpisodeDatesReport(cmd *cobra.Command, global *globalOptions, report episodeDatesReport) error {
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), report)
	}
	out := cmd.OutOrStdout()
	mode := "dry-run (use --apply to save)"
	if !report.DryRun {
		mode = "apply"
	}
	fmt.Fprintf(out, "episode dates: %s season=%d budget=%d shows-missing-dates=%d selected=%d\n",
		mode, report.Season, report.Limit, report.MissingTitles, len(report.Titles))
	for _, title := range report.Titles {
		line := fmt.Sprintf("  tmdb %d  %s  S%02d  missing=%d selected=%d",
			title.TMDBID, title.Name, title.Season, title.MissingBefore, title.Filled)
		if title.Deferred > 0 {
			line += fmt.Sprintf(" deferred=%d", title.Deferred)
		}
		if title.WithoutDate > 0 {
			line += fmt.Sprintf(" unavailable=%d", title.WithoutDate)
		}
		if title.Error != "" {
			line += " error: " + title.Error
		}
		fmt.Fprintln(out, line)
	}
	fmt.Fprintf(out, "total: selected=%d deferred=%d unavailable=%d\n",
		report.Filled, report.Deferred, report.WithoutDay)
	if report.MissingTitles > 0 {
		// The cursor is the contract for a repeated run: passing it back skips the
		// titles this call already tried, so one title whose TMDB has no dates can
		// never block the rest forever.
		hint := fmt.Sprintf("cursor: after=%d next_after=%d", report.After, report.NextAfter)
		if report.Wrapped {
			hint += " (wrapped)"
		}
		fmt.Fprintln(out, hint)
	}
	return nil
}
