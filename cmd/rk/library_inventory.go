package main

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type inventoryOptions struct {
	search, only, interval                                             string
	first, last, limit                                                 int
	empty, verbose                                                     bool
	title, media, order                                                string
	origins, states                                                    []string
	season                                                             int
	partial, missing, withdrawn, exclude, favorited, history, episodes bool
}

type inventoryCounts struct {
	Artifacts     artifactCounts   `json:"artifacts"`
	Episodes      int              `json:"episodes"`
	WithArtifacts int              `json:"with_artifacts"`
	Missing       int              `json:"missing"`
	Unaired       int              `json:"unaired"`
	Unknown       int              `json:"unknown_air_date"`
	Anomalies     int              `json:"anomalies"`
	Withdrawals   withdrawalCounts `json:"withdrawals"`
}

type inventoryRow struct {
	store.InventoryTitle
	inventoryCounts
	EligibleWithArtifacts int               `json:"eligible_with_artifacts"`
	Tracking              string            `json:"tracking"`
	TitleWithdrawn        bool              `json:"title_withdrawn"`
	Ranges                map[string]string `json:"ranges"`
}

type inventorySummary struct {
	inventoryCounts
	UntrackedTitles int `json:"untracked_titles"`
	PartialTitles   int `json:"partial_titles"`
	EmptyTitles     int `json:"empty_titles"`
	MissingTitles   int `json:"missing_titles"`
}

type inventoryReport struct {
	Version int              `json:"version"`
	Total   int              `json:"total"`
	Summary inventorySummary `json:"summary"`
	Rows    []inventoryRow   `json:"rows"`
}

type inventoryMarker struct {
	ID         int64   `json:"id"`
	Scope      string  `json:"scope"`
	Season     *int    `json:"season"`
	Episode    *int    `json:"episode"`
	Note       *string `json:"note"`
	CreatedAt  int64   `json:"created_at"`
	RestoredAt *int64  `json:"restored_at"`
}

type inventoryEpisode struct {
	Season           int             `json:"season"`
	Episode          int             `json:"episode"`
	State            *registry.State `json:"state"`
	AirDate          *string         `json:"air_date"`
	Artifacts        artifactCounts  `json:"artifacts"`
	EpisodeWithdrawn bool            `json:"episode_withdrawn"`
	store.EpisodeAssessment
}

type inventoryDetail struct {
	Version  int                `json:"version"`
	Title    inventoryRow       `json:"title"`
	Episodes []inventoryEpisode `json:"episodes"`
	Active   []inventoryMarker  `json:"active"`
	History  *[]inventoryMarker `json:"history,omitempty"`
}

func newInventoryCmd(show bool) *cobra.Command {
	var o inventoryOptions
	cmd := &cobra.Command{Use: "list", Short: "List titles and episode coverage in the registry", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return o.run(cmd, show) }}
	f := cmd.Flags()
	f.IntVar(&o.season, "season", 0, "Restrict coverage to one positive season number")
	f.IntVar(&o.limit, "limit", 0, "Show the first N matches after sorting (positive, default all)")
	if show {
		cmd.Use = "show --title <title>"
		cmd.Short = "Show coverage by season and active withdrawal markers"
		cmd.Long = cmd.Short + ". JSON includes episodes by default. Episode filters affect detail rows only."
		f.StringVar(&o.title, "title", "", "Exact Chinese or English title, or positive TMDB ID")
		f.BoolVar(&o.episodes, "episodes", false, "Show episode rows after the summary and markers")
		f.BoolVar(&o.history, "history", false, "Include restored markers and restoration times")
		f.StringVar(&o.only, "only", "", "With --episodes: missing, withdrawn, unaired, anomaly or registered")
		f.StringVar(&o.interval, "range", "", "With --episodes: inclusive start-end in each selected season")
	} else {
		cmd.Long = cmd.Short + ". Read-only, no network or disk scan. Missing means no registered artifact for an eligible episode.\n" +
			"untracked counts TV titles without episode records in scope. missing_titles counts titles missing eligible episodes.\n" +
			"with_artifacts counts distinct TV episodes with registered files. shown counts displayed rows. titles counts all matches."
		f.BoolVarP(&o.verbose, "verbose", "v", false, "Show all counts across matching titles")
		f.StringSliceVar(&o.origins, "origin", nil, "Origin codes, repeated or comma-separated (CN,KR)")
		f.StringSliceVar(&o.states, "state", nil, "Lifecycle states, repeated or comma-separated (Matched,Watching)")
		f.StringVar(&o.media, "type", "", "tv or movie")
		f.StringVar(&o.search, "search", "", "Case-insensitive substring of either title")
		f.BoolVar(&o.partial, "partial", false, "Missing some eligible episodes, with others registered")
		f.BoolVar(&o.empty, "empty", false, "Missing all eligible episodes (at least one)")
		f.BoolVar(&o.missing, "missing", false, "Partial and empty titles, partial first by default")
		f.BoolVar(&o.withdrawn, "withdrawn", false, "Titles with active title or episode markers")
		f.BoolVar(&o.exclude, "exclude-withdrawn", false, "Exclude whole-title withdrawals")
		f.BoolVar(&o.favorited, "favorited", false, "Favorites only")
		f.StringVar(&o.order, "sort", "", "tmdb (ascending), missing (most first) or updated (latest first)")
		cmd.MarkFlagsMutuallyExclusive("withdrawn", "exclude-withdrawn")
		cmd.MarkFlagsMutuallyExclusive("partial", "empty")
	}
	return cmd
}

func (o *inventoryOptions) run(cmd *cobra.Command, show bool) error {
	f := cmd.Flags()
	if f.Changed("season") && o.season <= 0 {
		return invalidArgument("--season must be positive")
	}
	if f.Changed("limit") && o.limit <= 0 {
		return invalidArgument("--limit must be positive")
	}
	if show && strings.TrimSpace(o.title) == "" {
		return invalidArgument("specify an exact title or positive TMDB ID with --title")
	}
	if show && !o.episodes && (f.Changed("only") || f.Changed("range") || f.Changed("limit")) {
		return invalidArgument("--only, --range and --limit require --episodes")
	}
	if f.Changed("only") && !slices.Contains([]string{"missing", "withdrawn", "unaired", "anomaly", "registered"}, o.only) {
		return invalidArgument("--only must be missing, withdrawn, unaired, anomaly or registered")
	}
	if f.Changed("range") {
		start, end, _ := strings.Cut(o.interval, "-")
		first, e1 := strconv.ParseUint(start, 10, 31)
		last, e2 := strconv.ParseUint(end, 10, 31)
		if e1 != nil || e2 != nil || first == 0 || last < first {
			return invalidArgument("--range requires positive episode numbers in order (start-end)")
		}
		o.first, o.last = int(first), int(last)
	}
	o.search = strings.ToLower(strings.TrimSpace(o.search))
	if f.Changed("search") && o.search == "" {
		return invalidArgument("--search requires a keyword")
	}
	if f.Changed("type") && o.media != "tv" && o.media != "movie" {
		return invalidArgument("--type must be tv or movie")
	}
	if f.Changed("sort") && !slices.Contains([]string{"tmdb", "missing", "updated"}, o.order) {
		return invalidArgument("--sort must be tmdb, missing or updated")
	}
	if f.Changed("origin") && len(o.origins) == 0 || f.Changed("state") && len(o.states) == 0 {
		return invalidArgument("--origin and --state cannot be empty")
	}
	for i, v := range o.origins {
		o.origins[i] = strings.ToUpper(strings.TrimSpace(v))
		if o.origins[i] == "" {
			return invalidArgument("--origin cannot be empty")
		}
	}
	for i, v := range o.states {
		o.states[i] = strings.ToLower(strings.TrimSpace(v))
		if !slices.ContainsFunc(registry.LifecycleStates(), func(s registry.State) bool { return strings.EqualFold(string(s), o.states[i]) }) {
			return invalidArgument("--state %q must be one of %v", v, registry.LifecycleStates())
		}
	}
	global := globalFlags(cmd)
	st, err := store.OpenReadOnly(filepath.Join(resolveDataDir(global), "registry.db"))
	if err != nil {
		return registryReadError(err)
	}
	defer st.Close()
	items, err := st.Inventory(cmd.Context(), o.title, o.history)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	now := time.Now()
	report := inventoryReport{Version: 1, Rows: []inventoryRow{}}
	for _, item := range items {
		if o.media != "" && item.MediaType != o.media || o.favorited && (item.Favorited == nil || !*item.Favorited) ||
			len(o.origins) > 0 && !slices.Contains(o.origins, strings.ToUpper(derefString(item.Origin))) ||
			len(o.states) > 0 && !slices.Contains(o.states, strings.ToLower(string(item.State))) {
			continue
		}
		if o.search != "" && !strings.Contains(strings.ToLower(derefString(item.NameZH)), o.search) && !strings.Contains(strings.ToLower(derefString(item.NameEN)), o.search) {
			continue
		}
		d := o.describe(item, now)
		row := d.Title
		if show {
			if o.season > 0 && item.MediaType == "movie" {
				return invalidArgument("--season does not apply to movies")
			}
			all := d.Episodes
			if o.only != "" || o.last > 0 {
				d.Episodes = []inventoryEpisode{}
				for _, e := range all {
					if o.last > 0 && (e.Episode < o.first || e.Episode > o.last) {
						continue
					}
					if o.only == "" || o.only == e.Availability || o.only == "anomaly" && e.Anomaly != "" {
						d.Episodes = append(d.Episodes, e)
					}
				}
			}
			matched := len(d.Episodes)
			if o.limit > 0 && matched > o.limit {
				d.Episodes = d.Episodes[:o.limit]
			}
			if global.json {
				return encodeJSON(out, d)
			}
			return writeInventoryDetail(out, d, all, matched, o.episodes)
		}
		if o.season > 0 && (row.MediaType == "movie" || (row.Episodes == 0 && row.Artifacts.Total == 0 && row.Withdrawals.Episodes == 0)) {
			continue
		}
		if (o.missing || o.partial || o.empty) && row.Missing == 0 || o.partial && row.EligibleWithArtifacts == 0 || o.empty && row.EligibleWithArtifacts > 0 {
			continue
		}
		if o.withdrawn && row.Withdrawals.Total == 0 || o.exclude && row.TitleWithdrawn {
			continue
		}
		report.Rows = append(report.Rows, row)
		report.Summary.add(row.inventoryCounts)
		if row.Tracking == "untracked" {
			report.Summary.UntrackedTitles++
		}
		if row.Missing > 0 {
			report.Summary.MissingTitles++
			if row.EligibleWithArtifacts > 0 {
				report.Summary.PartialTitles++
			} else {
				report.Summary.EmptyTitles++
			}
		}
	}
	report.Total = len(report.Rows)
	slices.SortStableFunc(report.Rows, func(a, b inventoryRow) int {
		switch o.order {
		case "missing":
			return cmp.Compare(b.Missing, a.Missing)
		case "updated":
			return cmp.Compare(inventoryValue(b.UpdatedAt), inventoryValue(a.UpdatedAt))
		case "":
			if o.missing && (a.EligibleWithArtifacts > 0) != (b.EligibleWithArtifacts > 0) {
				if a.EligibleWithArtifacts > 0 {
					return -1
				}
				return 1
			}
		}
		return cmp.Compare(a.TMDBID, b.TMDBID)
	})
	if o.limit > 0 && report.Total > o.limit {
		report.Rows = report.Rows[:o.limit]
	}
	if global.json {
		return encodeJSON(out, report)
	}
	if len(report.Rows) > 0 {
		writeInventoryHeader(out)
	}
	for _, r := range report.Rows {
		writeInventoryRow(out, r)
	}
	total := report.Summary
	if !o.verbose {
		fmt.Fprintf(out, "shown=%d titles=%d", len(report.Rows), report.Total)
		if o.withdrawn {
			fmt.Fprintf(out, " withdrawn_titles=%d withdrawn_episodes=%d", total.Withdrawals.Titles, total.Withdrawals.Episodes)
		}
		switch {
		case o.missing || o.partial || o.empty || o.order == "missing":
			fmt.Fprintf(out, " missing=%d partial=%d empty=%d", total.Missing, total.PartialTitles, total.EmptyTitles)
		case o.media == "movie":
			fmt.Fprintf(out, " artifacts=%d", total.Artifacts.Total)
		case !o.withdrawn:
			fmt.Fprintf(out, " untracked=%d missing_titles=%d", total.UntrackedTitles, total.MissingTitles)
		}
		_, err = fmt.Fprintln(out)
		return err
	}
	_, err = fmt.Fprintf(out, "shown=%d titles=%d untracked=%d missing_titles=%d partial=%d empty=%d\nartifacts=%d strm=%d mp4=%d episodes=%d with_artifacts=%d missing=%d unaired=%d unknown=%d anomalies=%d\nwithdrawn_titles=%d withdrawn_episodes=%d\n", len(report.Rows),
		report.Total, total.UntrackedTitles, total.MissingTitles, total.PartialTitles, total.EmptyTitles, total.Artifacts.Total, total.Artifacts.STRM, total.Artifacts.MP4,
		total.Episodes, total.WithArtifacts, total.Missing, total.Unaired, total.Unknown, total.Anomalies, total.Withdrawals.Titles, total.Withdrawals.Episodes)
	return err
}

func (c *inventoryCounts) add(v inventoryCounts) {
	c.Artifacts.Total += v.Artifacts.Total
	c.Artifacts.STRM += v.Artifacts.STRM
	c.Artifacts.MP4 += v.Artifacts.MP4
	c.Episodes += v.Episodes
	c.WithArtifacts += v.WithArtifacts
	c.Missing += v.Missing
	c.Unaired += v.Unaired
	c.Unknown += v.Unknown
	c.Anomalies += v.Anomalies
	c.Withdrawals.Total += v.Withdrawals.Total
	c.Withdrawals.Titles += v.Withdrawals.Titles
	c.Withdrawals.Episodes += v.Withdrawals.Episodes
}

type inventoryCoord struct{ season, episode int }

func (o *inventoryOptions) describe(item store.InventoryItem, now time.Time) inventoryDetail {
	d := inventoryDetail{Version: 1, Episodes: []inventoryEpisode{}, Active: []inventoryMarker{}}
	r := &d.Title
	r.InventoryTitle = item.InventoryTitle
	r.Ranges = map[string]string{}
	withdrawn := map[inventoryCoord]bool{}
	history := []inventoryMarker{}
	for _, m := range item.Markers {
		k := m.Key()
		if k.Scope == registry.WithdrawalScopeEpisode && o.season > 0 && k.Season != o.season {
			continue
		}
		marker := inventoryMarker{m.ID, m.Scope, m.Season, m.Episode, m.Note, m.CreatedAt, m.RestoredAt}
		if o.history {
			history = append(history, marker)
		}
		if m.RestoredAt != nil {
			continue
		}
		d.Active = append(d.Active, marker)
		r.Withdrawals.Total++
		if k.Scope == registry.WithdrawalScopeTitle {
			r.TitleWithdrawn = true
			r.Withdrawals.Titles++
		} else {
			withdrawn[inventoryCoord{k.Season, k.Episode}] = true
			r.Withdrawals.Episodes++
		}
	}
	if o.history {
		d.History = &history
	}
	ranges := map[string][]inventoryCoord{}
	artifacts := map[inventoryCoord]artifactCounts{}
	for _, g := range item.Artifacts {
		if o.season > 0 && (g.Season == nil || *g.Season != o.season) {
			continue
		}
		r.Artifacts.Total += g.Total
		r.Artifacts.STRM += g.STRM
		r.Artifacts.MP4 += g.MP4
		if g.Season != nil && g.Episode != nil && item.MediaType == "tv" {
			k := inventoryCoord{*g.Season, *g.Episode}
			ranges["with_artifacts"] = append(ranges["with_artifacts"], k)
			r.WithArtifacts++
			artifacts[k] = artifactCounts{g.Total, g.STRM, g.MP4}
		}
	}
	if item.MediaType == "movie" {
		r.Tracking = "not_applicable"
		return d
	}
	r.Tracking = "untracked"
	for _, e := range item.Episodes {
		if o.season > 0 && e.Season != o.season {
			continue
		}
		r.Tracking = "tracked"
		r.Episodes++
		k := inventoryCoord{e.Season, e.Episode}
		ranges["episodes"] = append(ranges["episodes"], k)
		a, has := artifacts[k]
		delete(artifacts, k)
		assessment := store.AssessEpisode(e, has, r.TitleWithdrawn || withdrawn[k], now)
		if assessment.Availability == "registered" && !assessment.Future {
			r.EligibleWithArtifacts++
		}
		if assessment.Availability == "missing" {
			r.Missing++
		}
		if assessment.Availability == "unaired" {
			r.Unaired++
		}
		if assessment.Availability != "registered" {
			ranges[assessment.Availability] = append(ranges[assessment.Availability], k)
		}
		if assessment.AirDateUnknown {
			r.Unknown++
			ranges["unknown_air_date"] = append(ranges["unknown_air_date"], k)
		}
		if assessment.Anomaly != "" {
			r.Anomalies++
			ranges["anomalies"] = append(ranges["anomalies"], k)
			ranges[assessment.Anomaly] = append(ranges[assessment.Anomaly], k)
		}
		if o.title != "" {
			d.Episodes = append(d.Episodes, inventoryEpisode{Season: e.Season, Episode: e.Episode, State: e.State, AirDate: e.AirDate, Artifacts: a, EpisodeWithdrawn: withdrawn[k], EpisodeAssessment: assessment})
		}
	}
	if len(artifacts) > 0 {
		for _, k := range ranges["with_artifacts"] {
			if _, missing := artifacts[k]; missing {
				ranges["episode_missing"] = append(ranges["episode_missing"], k)
				ranges["anomalies"] = append(ranges["anomalies"], k)
				r.Anomalies++
			}
		}
		slices.SortFunc(ranges["anomalies"], func(a, b inventoryCoord) int {
			if a.season != b.season {
				return cmp.Compare(a.season, b.season)
			}
			return cmp.Compare(a.episode, b.episode)
		})
	}
	for name, coords := range ranges {
		r.Ranges[name] = inventoryRanges(coords)
	}
	return d
}

func inventoryRanges(coords []inventoryCoord) string {
	var parts []string
	for i := 0; i < len(coords); {
		start := coords[i]
		j := i
		for j+1 < len(coords) && coords[j+1].season == start.season && coords[j+1].episode == coords[j].episode+1 {
			j++
		}
		label := fmt.Sprintf("S%02dE%02d", start.season, start.episode)
		if j > i {
			label += fmt.Sprintf("-E%02d", coords[j].episode)
		}
		parts = append(parts, label)
		i = j + 1
	}
	return strings.Join(parts, ",")
}

func inventoryValue[T any](p *T) T {
	if p != nil {
		return *p
	}
	var zero T
	return zero
}
func inventoryText[T any](p *T) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprint(*p)
}

func writeInventoryHeader(out io.Writer) {
	fmt.Fprintln(out, "TMDB     TYPE  STATUS       EPS HAVE MISS  TITLE")
}

func compactRanges(value string) string {
	parts := strings.SplitN(value, ",", 4)
	if len(parts) < 4 {
		return value
	}
	return strings.Join(parts[:3], ",") + ",..."
}

func writeInventoryRow(out io.Writer, r inventoryRow) {
	status, miss := string(r.State), strconv.Itoa(r.Missing)
	switch {
	case r.TitleWithdrawn:
		status, miss = "withdrawn", "-"
	case r.Tracking == "untracked":
		status, miss = "untracked", "-"
	case r.MediaType == "movie":
		miss = "-"
	case r.Missing > 0 && r.EligibleWithArtifacts == 0:
		status = "empty"
	case r.Missing > 0:
		status = "partial"
	}
	fmt.Fprintf(out, "%-8d %-5s %-11s %4d %4d %4s  %s", r.TMDBID, r.MediaType, status, r.Episodes, r.WithArtifacts, miss, firstNonEmptyString(derefString(r.NameZH), derefString(r.NameEN), "-"))
	if r.Withdrawals.Episodes > 0 {
		fmt.Fprintf(out, "  markers=%d", r.Withdrawals.Episodes)
	}
	for _, key := range []string{"missing", "episode_missing", "materialized_without_artifact", "artifact_without_materialized"} {
		if value := r.Ranges[key]; value != "" {
			fmt.Fprintf(out, "\n         %s=%s", key, compactRanges(value))
		}
	}
	fmt.Fprintln(out)
}

func writeInventoryDetail(w io.Writer, d inventoryDetail, all []inventoryEpisode, matched int, expand bool) error {
	out := bufio.NewWriter(w)
	writeInventoryHeader(out)
	r := d.Title
	writeInventoryRow(out, r)
	fmt.Fprintf(out, "state=%s tracking=%s origin=%s year=%s favorite=%s progress=%s\nupdated=%s strm=%d mp4=%d unknown=%d anomalies=%d\n", r.State, r.Tracking, inventoryText(r.Origin), inventoryText(r.Year), inventoryText(r.Favorited), inventoryText(r.WatchedTo), doctorEpoch(r.UpdatedAt), r.Artifacts.STRM, r.Artifacts.MP4, r.Unknown, r.Anomalies)
	markers := d.Active
	if d.History != nil {
		markers = slices.Clone(*d.History)
		slices.SortFunc(markers, func(a, b inventoryMarker) int {
			if order := cmp.Compare(b.CreatedAt, a.CreatedAt); order != 0 {
				return order
			}
			return cmp.Compare(b.ID, a.ID)
		})
		fmt.Fprintf(out, "History %d | ", len(markers))
	}
	fmt.Fprintf(out, "Active %d\n", len(d.Active))
	for _, m := range markers {
		state := "active"
		if m.RestoredAt != nil {
			state = "restored"
		}
		fmt.Fprintf(out, "#%d %-8s %-7s %-8s created_at=%s restored_at=%s note=%q\n", m.ID, state, m.Scope, formatSeasonEpisode(m.Season, m.Episode), doctorEpoch(&m.CreatedAt), doctorEpoch(m.RestoredAt), derefString(m.Note))
	}
	for rest := all; len(rest) > 0; {
		season := rest[0].Season
		counts := map[string]int{}
		var missing []inventoryCoord
		n := 0
		for n < len(rest) && rest[n].Season == season {
			e := rest[n]
			counts[e.Availability]++
			if e.Availability == "missing" {
				missing = append(missing, inventoryCoord{season, e.Episode})
			}
			n++
		}
		miss := "-"
		if !r.TitleWithdrawn {
			miss = fmt.Sprintf("%d (%s)", len(missing), orDash(compactRanges(inventoryRanges(missing))))
		}
		fmt.Fprintf(out, "S%02d episodes=%d registered=%d missing=%s unaired=%d withdrawn=%d\n", season, n, counts["registered"], miss, counts["unaired"], counts["withdrawn"])
		rest = rest[n:]
	}
	if !expand && len(d.Episodes) > 0 {
		fmt.Fprintln(out, "Use --episodes for details.")
	}
	if expand {
		fmt.Fprintf(out, "Episodes shown=%d matched=%d\n", len(d.Episodes), matched)
		for _, e := range d.Episodes {
			date := inventoryText(e.AirDate)
			if e.AirDateUnknown {
				date = "unknown"
			}
			fmt.Fprintf(out, "S%02dE%02d %-12s air=%-10s %-10s strm=%d mp4=%d", e.Season, e.Episode, inventoryText(e.State), date, e.Availability, e.Artifacts.STRM, e.Artifacts.MP4)
			if e.EpisodeWithdrawn {
				fmt.Fprint(out, " marker")
			}
			if e.Anomaly != "" {
				fmt.Fprintf(out, " anomaly=%s", e.Anomaly)
			}
			fmt.Fprintln(out)
		}
	}
	return out.Flush()
}
