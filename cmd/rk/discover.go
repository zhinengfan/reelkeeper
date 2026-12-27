package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/discover"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Stable identifiers of the discovery sources.
const (
	discoverSourceDouban  = "douban"
	discoverSourceTMDB    = "tmdb"
	discoverSourceBangumi = "bangumi"
	discoverSourceMikan   = "mikan"
	discoverSourceCMS     = "cms"
	discoverSourceAll     = "all"
)

// discoverRegistryStates is every registry lifecycle state. Dedupe checks all
// existing titles, not just Discovered — otherwise an already matched or
// materialized work would be discovered again.
var discoverRegistryStates = registry.LifecycleStates()

// The disposition of one item in this pull. The values are internal/discover's
// Outcome* constants, so --json and the regression tests stay unchanged.
const (
	discoverStatusNew       = discover.OutcomeNew
	discoverStatusExists    = discover.OutcomeExists
	discoverStatusSkipped   = discover.OutcomeSkipped
	discoverStatusCollision = discover.OutcomeCollision
	discoverStatusDryRun    = discover.OutcomeDryRun
	discoverStatusFailed    = discover.OutcomeFailed
)

// newDiscoverCmd builds the "rk discover" command group.
func newDiscoverCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "discover",
		Short: "Discover titles from source lists",
		Long:  "Pull candidates into the registry as Discovered titles. Run rk match run to assign TMDB IDs.",
	}
	cmd.AddCommand(newDiscoverPullCmd(), newDiscoverListCmd())
	return cmd
}

// discoverPullOptions are the arguments of "rk discover pull".
type discoverPullOptions struct {
	source      string
	tag         string
	region      string
	class       string
	site        string
	sourcesPath string
	limit       int
	mediaType   string
	dryRun      bool
	doubanBase  string
	tmdbBase    string
	tmdbKey     string
	bangumiBase string
	mikanBase   string
}

// newDiscoverPullCmd builds "rk discover pull".
func newDiscoverPullCmd() *cobra.Command {
	opts := &discoverPullOptions{}
	cmd := &cobra.Command{
		Use:   "pull",
		Short: "Import titles from a source list",
		Long:  "Skip known IDs and normalized title/year pairs. With --source all, other sources continue after a failure.\n\nCMS requires --site and --class. TMDB reads TMDB_API_KEY from the environment.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDiscoverPull(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.source, "source", discoverSourceAll,
		"Source (douban, tmdb, bangumi, mikan, cms, all)")
	cmd.Flags().StringVar(&opts.tag, "tag", "",
		"Douban tag or Bangumi mode (rank or calendar)")
	cmd.Flags().StringVar(&opts.region, "region", "", "TMDB country code (KR, CN, JP, US). Omit for trending")
	cmd.Flags().StringVar(&opts.class, "class", "", "CMS category ID or name (required for cms)")
	cmd.Flags().StringVar(&opts.site, "site", "", "CMS site key from sources.yaml (required for cms)")
	cmd.Flags().StringVar(&opts.sourcesPath, "sources", "",
		sourcesHelp)
	cmd.Flags().IntVar(&opts.limit, "limit", 20, "Maximum titles per source (0 uses 20)")
	cmd.Flags().StringVar(&opts.mediaType, "type", discover.MediaTV,
		"Media type (tv or movie). Overrides CMS detection if set")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show candidates without writing to the registry")
	cmd.Flags().StringVar(&opts.doubanBase, "douban-base", "", "Douban base URL")
	cmd.Flags().StringVar(&opts.tmdbBase, "tmdb-base", "", "TMDB API base URL")
	cmd.Flags().StringVar(&opts.bangumiBase, "bangumi-base", "", "Bangumi API base URL")
	cmd.Flags().StringVar(&opts.mikanBase, "mikan-base", "", "Classic RSS service base URL (defaults to MIKAN_BASE)")
	return cmd
}

// discoverPullItem is one candidate in the --json output.
type discoverPullItem struct {
	Title      string  `json:"title"`
	Year       int     `json:"year,omitempty"`
	MediaType  string  `json:"media_type,omitempty"`
	Origin     string  `json:"origin,omitempty"`
	Source     string  `json:"source"`
	ExternalID string  `json:"external_id,omitempty"`
	Remark     string  `json:"remark,omitempty"`
	Score      float64 `json:"score,omitempty"`
	TMDBID     int64   `json:"tmdb_id,omitempty"`
	Status     string  `json:"status"`
}

// discoverPullFailure records one failure (source pull or candidate store write)
// while the rest of the results are still kept. Kind separates pull from store:
// a structured consumer must not read a store failure as a source failure.
type discoverPullFailure struct {
	Source string `json:"source"`
	Kind   string `json:"kind"`
	Error  string `json:"error"`
}

// discoverPullResult is the --json structure of "rk discover pull".
type discoverPullResult struct {
	Pulled  int                   `json:"pulled"`
	New     int                   `json:"new"`
	Skipped int                   `json:"skipped"`
	Failed  int                   `json:"failed"`
	Items   []discoverPullItem    `json:"items"`
	Errors  []discoverPullFailure `json:"errors,omitempty"`
}

// runDiscoverPull executes "rk discover pull".
func runDiscoverPull(cmd *cobra.Command, opts *discoverPullOptions) error {
	global := globalFlags(cmd)
	opts.tmdbKey = tmdbKey(resolveDataDir(global), sourceDocument(resolveSourcesPath(global, opts.sourcesPath)), opts.tmdbBase)
	sources, err := parseDiscoverSources(opts)
	if err != nil {
		return err
	}
	mediaType := strings.ToLower(strings.TrimSpace(opts.mediaType))
	if mediaType != discover.MediaTV && mediaType != discover.MediaMovie {
		return invalidArgument("discover pull: --type %q must be tv or movie", opts.mediaType)
	}
	if opts.limit < 0 {
		return invalidArgument("discover pull: --limit %d must be >= 0", opts.limit)
	}
	limit := opts.limit
	if limit == 0 {
		limit = 20
	}
	class := strings.TrimSpace(opts.class)
	if containsDiscoverSource(sources, discoverSourceCMS) && class == "" {
		return invalidArgument("discover pull: --source cms requires --class <id-or-name>")
	}
	if strings.EqualFold(strings.TrimSpace(opts.source), discoverSourceAll) &&
		strings.TrimSpace(opts.site) != "" && class == "" {
		// `all` can only run cms when --class is given too; say so explicitly so
		// --site is never mistaken for being ignored.
		fmt.Fprintln(cmd.ErrOrStderr(),
			"hint: skipping CMS in --source all because --site needs --class")
	}

	ctx := cmd.Context()
	// Options are read per source: douban uses Tag, tmdb Region, cms Class,
	// bangumi Tag. The media type goes through each source's constructor
	// (Options.Class is only a fallback override in douban/tmdb); otherwise the
	// CMS category name would win.
	pullOptions := discover.Options{
		Limit:  limit,
		Region: strings.TrimSpace(opts.region),
		Tag:    strings.TrimSpace(opts.tag),
		Class:  class,
	}

	typeChanged := cmd.Flags().Changed("type")
	built := make([]discover.Source, 0, len(sources))
	for _, name := range sources {
		source, buildErr := newDiscoverSource(name, opts, global, typeChanged)
		if buildErr != nil {
			return buildErr
		}
		built = append(built, source)
	}

	// --dry-run runs the same pipeline with a nil store: pull and failure
	// isolation are not duplicated.
	var registryStore *store.Store
	if !opts.dryRun {
		dir := resolveDataDir(global)
		registryStore, err = store.Open(filepath.Join(dir, "registry.db"))
		if err != nil {
			return fmt.Errorf("discover pull: open registry: %w", err)
		}
		defer registryStore.Close()
	}

	pipeline := discover.New(registryStore, built...)
	run, err := pipeline.Run(ctx, pullOptions)
	if err != nil {
		return fmt.Errorf("discover pull: %w", err)
	}
	for _, failure := range run.Failures {
		// `all` mode: one failure must not drag the others down, but the operator
		// must see it. A store failure is not a source failure: the candidate was
		// pulled; only the fact row did not land.
		if failure.Kind == discover.FailureKindStore {
			fmt.Fprintf(cmd.ErrOrStderr(), "warn: could not save candidate: %v\n", failure.Err)
			continue
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: source %s failed: %v\n",
			failure.Source, failure.Err)
	}
	if err := printDiscoverPullResult(cmd, global, newDiscoverPullResult(run)); err != nil {
		return err
	}
	if !global.json && len(run.Failures) > 0 {
		return reportedError{fmt.Errorf("discover pull: %d failures", len(run.Failures))}
	}
	return nil
}

func (opts *discoverPullOptions) mikanURL() string {
	if base := strings.TrimSpace(opts.mikanBase); base != "" {
		return base
	}
	return strings.TrimSpace(os.Getenv("MIKAN_BASE"))
}

// parseDiscoverSources turns --source into the ordered list of sources to run.
// "all" includes cms only when --site and --class are both given.
func parseDiscoverSources(opts *discoverPullOptions) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(opts.source)) {
	case "", discoverSourceAll:
		sources := []string{discoverSourceDouban, discoverSourceTMDB, discoverSourceBangumi}
		if opts.mikanURL() != "" {
			sources = append(sources, discoverSourceMikan)
		}
		if strings.TrimSpace(opts.site) != "" && strings.TrimSpace(opts.class) != "" {
			sources = append(sources, discoverSourceCMS)
		}
		return sources, nil
	case discoverSourceDouban:
		return []string{discoverSourceDouban}, nil
	case discoverSourceTMDB:
		return []string{discoverSourceTMDB}, nil
	case discoverSourceBangumi:
		return []string{discoverSourceBangumi}, nil
	case discoverSourceMikan:
		return []string{discoverSourceMikan}, nil
	case discoverSourceCMS:
		return []string{discoverSourceCMS}, nil
	default:
		return nil, invalidArgument("discover pull: --source %q must be douban, tmdb, bangumi, mikan, cms or all", opts.source)
	}
}

// containsDiscoverSource reports whether name is in the parsed source list.
func containsDiscoverSource(sources []string, name string) bool {
	for _, source := range sources {
		if source == name {
			return true
		}
	}
	return false
}

// newDiscoverSource builds one source. Base URLs are injectable for tests.
func newDiscoverSource(
	name string,
	opts *discoverPullOptions,
	global *globalOptions,
	typeChanged bool,
) (discover.Source, error) {
	switch name {
	case discoverSourceTMDB:
		return discover.NewTMDB(discover.TMDBConfig{
			BaseURL:   opts.tmdbBase,
			APIKey:    opts.tmdbKey,
			MediaType: opts.mediaType,
		}), nil
	case discoverSourceBangumi:
		return discover.NewBangumi(discover.BangumiConfig{BaseURL: opts.bangumiBase}), nil
	case discoverSourceMikan:
		return discover.NewMikan(discover.MikanConfig{BaseURL: opts.mikanURL()}), nil
	case discoverSourceCMS:
		site, err := loadCMSSite(global, opts)
		if err != nil {
			return nil, err
		}
		cfg := discover.CMSConfig{Site: site}
		// Only an explicit --type overrides the CMS category inference; the default
		// tv must not force an "anime" category onto a series.
		if typeChanged {
			cfg.MediaType = opts.mediaType
		}
		return discover.NewCMS(cfg), nil
	case discoverSourceDouban:
		fallthrough
	default:
		return discover.NewDouban(discover.DoubanConfig{
			BaseURL:   opts.doubanBase,
			MediaType: opts.mediaType,
		}), nil
	}
}

// loadCMSSite finds one cms[] entry in sources.yaml. Credentials never live
// here (CMS needs none), so this only needs the path.
func loadCMSSite(global *globalOptions, opts *discoverPullOptions) (cms.Config, error) {
	key := strings.TrimSpace(opts.site)
	if key == "" {
		return cms.Config{}, invalidArgument(
			"discover pull: --source cms requires --site <key> (a cms[].key from sources.yaml)")
	}
	path := resolveSourcesPath(global, opts.sourcesPath)
	sources, err := config.LoadSources(path)
	if err != nil {
		return cms.Config{}, invalidArgument("discover pull: load sources %q: %w", path, err)
	}
	available := make([]string, 0, len(sources.CMS))
	for _, site := range sources.CMS {
		available = append(available, site.Key)
		if site.Key != key {
			continue
		}
		if !site.Alive {
			return cms.Config{}, invalidArgument(
				"discover pull: cms site %q is disabled (alive: false in %s)", key, path)
		}
		return cmsConfigFromSite(site), nil
	}
	return cms.Config{}, invalidArgument("discover pull: cms site %q not found in %s (available: %s)",
		key, path, strings.Join(available, ", "))
}

// cmsConfigFromSite maps one sources.yaml cms[] row onto the adapter config.
// Shared by `rk discover pull --source cms`, the automatic discover plan, the
// auto/episode source paths and the playback server so every consumer sees the
// same ordered endpoint list (the CMS endpoint-mirror rule).
func cmsConfigFromSite(site config.CMSSource) cms.Config {
	cfg := cms.Config{
		Key:       site.Key,
		Name:      site.Name,
		API:       site.API,
		Referer:   site.Referer,
		APIPolicy: cmsAPIPolicyFromConfig(site.APIPolicy),
	}
	for _, endpoint := range site.EndpointList() {
		cfg.Endpoints = append(cfg.Endpoints, cms.Endpoint{
			API:      endpoint.API,
			Referer:  endpoint.Referer,
			SharedID: endpoint.SharedID,
		})
	}
	return cfg
}

func cmsAPIPolicyFromConfig(policy config.CMSAPIPolicy) cms.APIPolicy {
	return cms.APIPolicy{
		Playback: cms.APIRate{
			Burst: policy.Playback.Burst, RefillInterval: policy.Playback.RefillInterval,
			MaxInFlight: policy.Playback.MaxInFlight,
		},
		Background: cms.APIRate{
			Burst: policy.Background.Burst, RefillInterval: policy.Background.RefillInterval,
			MaxInFlight: policy.Background.MaxInFlight,
		},
	}
}

// newDiscoverPullResult maps a pipeline result onto the CLI contract.
func newDiscoverPullResult(run *discover.RunResult) *discoverPullResult {
	result := &discoverPullResult{
		Pulled:  run.Pulled,
		New:     run.New,
		Skipped: run.Skipped,
		Failed:  run.Failed,
		Items:   make([]discoverPullItem, 0, len(run.Outcomes)),
	}
	for _, outcome := range run.Outcomes {
		result.Items = append(result.Items,
			newDiscoverPullItem(outcome.Candidate, outcome.TMDBID, outcome.Status))
	}
	for _, failure := range run.Failures {
		result.Errors = append(result.Errors,
			discoverPullFailure{Source: failure.Source, Kind: failure.Kind, Error: failure.Err.Error()})
	}
	return result
}

// newDiscoverPullItem maps a Candidate onto its output form.
func newDiscoverPullItem(candidate discover.Candidate, tmdbID int64, status string) discoverPullItem {
	return discoverPullItem{
		Title:      strings.TrimSpace(candidate.Title),
		Year:       candidate.Year,
		MediaType:  candidate.MediaType,
		Origin:     candidate.Origin,
		Source:     candidate.Source,
		ExternalID: candidate.ExternalID,
		Remark:     candidate.Remark,
		Score:      candidate.Score,
		TMDBID:     tmdbID,
		Status:     status,
	}
}

// temporaryTitleID delegates to the shared pipeline implementation.
//
// The acceptance tests (cmd/rk/discover_pull_test.go) call this function
// directly; the only implementation of the temporary ID lives in
// internal/discover/pipeline.go, so CLI and tests point at one logic.
func temporaryTitleID(title string, year int) int64 {
	return discover.TemporaryTitleID(title, year)
}

// printDiscoverPullResult writes the human or JSON form of one pull.
func printDiscoverPullResult(cmd *cobra.Command, global *globalOptions, result *discoverPullResult) error {
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), result)
	}
	out := cmd.OutOrStdout()
	for _, item := range result.Items {
		marker := "  "
		switch item.Status {
		case discoverStatusNew:
			marker = "+ "
		case discoverStatusExists, discoverStatusSkipped:
			continue
		case discoverStatusCollision:
			marker = "! "
		case discoverStatusDryRun:
			marker = "dry-run "
		case discoverStatusFailed:
			marker = "x "
		}
		fmt.Fprintf(out, "%s[%s] %s", marker, item.Source, item.Title)
		if item.Year > 0 {
			fmt.Fprintf(out, " (%d)", item.Year)
		}
		if item.Origin != "" {
			fmt.Fprintf(out, " [%s]", item.Origin)
		}
		if item.Remark != "" {
			fmt.Fprintf(out, "  %s", item.Remark)
		}
		if item.ExternalID != "" {
			fmt.Fprintf(out, "  ext=%s", item.ExternalID)
		}
		if item.TMDBID != 0 {
			fmt.Fprintf(out, "  tmdb_id=%d", item.TMDBID)
		}
		fmt.Fprintln(out)
	}
	// failed counts in the sum: on the writing path pulled = new + skipped + failed.
	fmt.Fprintf(out, "pulled=%d new=%d skipped=%d failed=%d\n",
		result.Pulled, result.New, result.Skipped, result.Failed)
	return nil
}

// discoverListOptions are the arguments of "rk discover list".
type discoverListOptions struct {
	state string
	limit int
}

// discoverListItem is one row of "rk discover list".
type discoverListItem struct {
	TMDBID         int64   `json:"tmdb_id"`
	Title          string  `json:"title"`
	Year           int     `json:"year,omitempty"`
	MediaType      string  `json:"media_type,omitempty"`
	Origin         string  `json:"origin,omitempty"`
	State          string  `json:"state"`
	DiscoveredFrom string  `json:"discovered_from,omitempty"`
	DiscoveredAt   int64   `json:"discovered_at,omitempty"`
	Popularity     float64 `json:"popularity,omitempty"`
}

// discoverListResult is the --json structure of "rk discover list".
type discoverListResult struct {
	State string             `json:"state"`
	Count int                `json:"count"`
	Items []discoverListItem `json:"items"`
}

// newDiscoverListCmd builds "rk discover list".
func newDiscoverListCmd() *cobra.Command {
	opts := &discoverListOptions{}
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List titles by state",
		Long:  "Show discovered titles by default. Use --state all to group titles by state.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDiscoverList(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.state, "state", string(registry.StateDiscovered),
		"Lifecycle state (Discovered, Matched, Sourced, Failed, etc.) or all")
	cmd.Flags().IntVar(&opts.limit, "limit", 50, "Maximum titles (0 for all)")
	return cmd
}

// runDiscoverList executes "rk discover list".
func runDiscoverList(cmd *cobra.Command, opts *discoverListOptions) error {
	global := globalFlags(cmd)
	if opts.limit < 0 {
		return invalidArgument("discover list: --limit %d must be >= 0", opts.limit)
	}
	states, label, err := parseDiscoverState(opts.state)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	dir := resolveDataDir(global)
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		return fmt.Errorf("discover list: open registry: %w", err)
	}
	defer registryStore.Close()

	result := &discoverListResult{State: label, Items: make([]discoverListItem, 0)}
	for _, state := range states {
		titles, listErr := registryStore.ListTitlesByState(ctx, state, opts.limit)
		if listErr != nil {
			return fmt.Errorf("discover list: %w", listErr)
		}
		for _, title := range titles {
			result.Items = append(result.Items, newDiscoverListItem(title))
		}
	}
	// --state all queries each state once, merges by discovery time descending,
	// then truncates as a whole; the single-state case already has the same limit
	// applied by ListTitlesByState.
	if len(states) > 1 {
		sort.SliceStable(result.Items, func(i, j int) bool {
			if result.Items[i].DiscoveredAt != result.Items[j].DiscoveredAt {
				return result.Items[i].DiscoveredAt > result.Items[j].DiscoveredAt
			}
			return result.Items[i].TMDBID < result.Items[j].TMDBID
		})
	}
	if opts.limit > 0 && len(result.Items) > opts.limit {
		result.Items = result.Items[:opts.limit]
	}
	result.Count = len(result.Items)
	return printDiscoverListResult(cmd, global, result)
}

// parseDiscoverState turns --state into the states to query plus a display label.
func parseDiscoverState(raw string) ([]registry.State, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return discoverRegistryStates, "all", nil
	}
	for _, state := range discoverRegistryStates {
		if strings.EqualFold(string(state), trimmed) {
			return []registry.State{state}, string(state), nil
		}
	}
	names := make([]string, 0, len(discoverRegistryStates))
	for _, state := range discoverRegistryStates {
		names = append(names, string(state))
	}
	return nil, "", invalidArgument("discover list: --state %q must be one of %s or all",
		raw, strings.Join(names, ", "))
}

// newDiscoverListItem maps one registry row onto its output form.
func newDiscoverListItem(title registry.Title) discoverListItem {
	item := discoverListItem{
		TMDBID:    title.TMDBID,
		MediaType: title.MediaType,
		State:     string(title.State),
	}
	if title.NameZH != nil {
		item.Title = strings.TrimSpace(*title.NameZH)
	}
	if item.Title == "" && title.NameEN != nil {
		item.Title = strings.TrimSpace(*title.NameEN)
	}
	if title.Year != nil {
		item.Year = *title.Year
	}
	if title.Origin != nil {
		item.Origin = *title.Origin
	}
	if title.DiscoveredFrom != nil {
		item.DiscoveredFrom = *title.DiscoveredFrom
	}
	if title.DiscoveredAt != nil {
		item.DiscoveredAt = *title.DiscoveredAt
	}
	if title.Popularity != nil {
		item.Popularity = *title.Popularity
	}
	return item
}

// printDiscoverListResult writes the human or JSON form of one list.
func printDiscoverListResult(cmd *cobra.Command, global *globalOptions, result *discoverListResult) error {
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), result)
	}
	out := cmd.OutOrStdout()
	for _, item := range result.Items {
		fmt.Fprintf(out, "[%s] %d  %s", item.State, item.TMDBID, item.Title)
		if item.Year > 0 {
			fmt.Fprintf(out, " (%d)", item.Year)
		}
		if item.MediaType != "" {
			fmt.Fprintf(out, "  %s", item.MediaType)
		}
		if item.Origin != "" {
			fmt.Fprintf(out, "  [%s]", item.Origin)
		}
		if item.DiscoveredFrom != "" {
			fmt.Fprintf(out, "  from=%s", item.DiscoveredFrom)
		}
		fmt.Fprintln(out)
	}
	if len(result.Items) == 0 {
		fmt.Fprintf(out, "No titles found (state=%s).\n", result.State)
	}
	fmt.Fprintf(out, "state=%s count=%d\n", result.State, result.Count)
	return nil
}
