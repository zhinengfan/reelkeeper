package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// episodeFetchOptions holds the flags of "rk episode fetch".
type episodeFetchOptions struct {
	torrentFile          string
	acceptUnknownSeeders bool
	site                 string
	title                string
	season               int
	seasonSet            bool
	episodes             string
	upgrade              string
	serveURL             string
	sources              string
	dryRun               bool

	// BT-only options. The CMS path rejects the ones that would silently
	// change meaning (--wait, --media-root, --query).
	source      string
	handoffFile string
	handoffID   string
	query       string
	aliases     []string // BT-only: operator-asserted trusted names (--alias)
	wait        bool
	timeout     time.Duration
	poll        time.Duration
	mediaRoot   string
	mediaType   string
	year        int
	tmdbID      int64
	minSeeders  int
	maxSizeGB   float64
	preferTags  []string

	// BT: overrides for the real Runner's save path / qB category. Empty keeps
	// the explicit bt[].downloader values from sources.yaml.
	downloadSavePath string
	downloadCategory string
}

// scoredCandidate is the half of a scored row that every source reports
// identically: the engine's score, the additive reasons that built it, and the
// hard-filter verdict with the reason it lost. Embedding it is what makes
// `rk episode fetch --source cms|bt|pan --dry-run --json` comparable field by
// field, while each source keeps its own identity fields next to it.
//
// `filtered` deliberately has no omitempty: a missing key must never be read as
// "the engine never looked at this candidate".
type scoredCandidate struct {
	Score        int      `json:"score"`
	ScoreReasons []string `json:"score_reasons,omitempty"`
	Filtered     bool     `json:"filtered"`
	FilterReason string   `json:"filter_reason,omitempty"`
}

// newEpisodeCmd builds the "rk episode" command group.
func newEpisodeCmd(global *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "episode",
		Short: "Find and publish episodes",
	}
	cmd.AddCommand(newEpisodeFetchCmd(global))
	cmd.AddCommand(newEpisodeBackfillCmd(global))
	cmd.AddCommand(newEpisodeDatesCmd(global))
	return cmd
}

// newEpisodeFetchCmd builds "rk episode fetch".
func newEpisodeFetchCmd(global *globalOptions) *cobra.Command {
	opts := &episodeFetchOptions{}
	cmd := &cobra.Command{
		Use:   "fetch",
		Short: "Find sources for a title",
		Long: "CMS (default) looks up a registered title by --tmdb-id or --title/--year.\n" +
			"Fetch publishes and registers strm files unless --dry-run is set. Backfill needs --apply. Playback uses TMDB coordinates across enabled sites.\n" +
			"Use --media-root for a local NAS path or set fntv.media_root.\n\n" +
			"BT authorizes individual episodes using the normal download and import process.\n" +
			"  Use --tmdb-id or a registered TV title or alias.\n" +
			"  Set --season and --episodes (12, 8-14, 8,12,14 or all registered aired episodes).\n" +
			"  Packs require download.allow_pack manual or auto and a BT route.\n" +
			"  Skip existing videos. --upgrade 2160p authorizes one explicit episode.\n" +
			"  --dry-run searches and checks capabilities without jobs, torrents or history.\n" +
			"  Without --wait, return a job ID or skip reason per episode.\n" +
			"  --wait advances selected jobs only. --timeout returns progress without cancellation.\n" +
			"  Local MKV and existing strm files follow the keep policy.\n" +
			"  Use a NAS-local --media-root.\n\n" +
			"With --source pan, set --season and --episodes to queue a drive delivery.\n" +
			"  Use --file and --instance to hand off one completed file from a configured drive or BT folder.\n" +
			"  Without --episodes, --source pan searches for share references only.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.seasonSet = cmd.Flags().Changed("season")
			return runEpisodeFetch(cmd.Context(), cmd, global, opts)
		},
	}

	cmd.Flags().StringVar(&opts.site, "site", "", "CMS site key (default scores all enabled sites)")
	cmd.Flags().StringVar(&opts.title, "title", "", "CMS or pan search title, or registered BT title")
	cmd.Flags().IntVar(&opts.season, "season", 1, "Season for naming and delivery, required with BT and drive jobs")
	cmd.Flags().StringVar(&opts.episodes, "episodes", "", "Episodes (1, 8-14, 1,3,5 or all). CMS defaults to all, BT and drive jobs require a selection")
	cmd.Flags().StringVar(&opts.serveURL, "serve-url", "", serveURLHelp)
	cmd.Flags().StringVar(&opts.sources, "sources", "", sourcesHelp)
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Preview results and planned writes without saving")

	cmd.Flags().StringVar(&opts.source, "source", "cms", "Source type: cms, bt or pan")
	cmd.Flags().StringVar(&opts.handoffID, "instance", "", "Configured downloader (bt) or drive (pan) for --file")
	cmd.Flags().StringVar(&opts.handoffFile, "file", "", "Completed video relative to --instance, one episode only")
	cmd.Flags().StringVar(&opts.torrentFile, "torrent", "", "Local .torrent file for this manual BT request, no indexer required")
	cmd.Flags().BoolVar(&opts.acceptUnknownSeeders, "accept-unknown-seeders", false, "Accept unknown seeder count for this local torrent only")
	cmd.Flags().StringVar(&opts.upgrade, "upgrade", "", "One-time upgrade for a verified managed episode, e.g. 2160p")
	cmd.Flags().StringVar(&opts.query, "query", "", "Reserved, BT uses registered titles and aliases only")
	cmd.Flags().StringSliceVar(&opts.aliases, "alias", nil, "Registered BT alias, incompatible with --tmdb-id")
	cmd.Flags().BoolVar(&opts.wait, "wait", false, "Wait for download and import without canceling jobs on timeout")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 30*time.Minute, "BT download timeout")
	cmd.Flags().DurationVar(&opts.poll, "poll", 5*time.Second, "Job polling interval")
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "", "CMS/BT absolute NAS-local media root (default fntv.media_root)")
	cmd.Flags().StringVar(&opts.mediaType, "media-type", "tv", "BT supports tv only")
	cmd.Flags().IntVar(&opts.year, "year", 0, "Year to distinguish titles")
	cmd.Flags().Int64Var(&opts.tmdbID, "tmdb-id", 0, "TMDB ID for BT artifacts, pan sources and CMS withdrawal checks")
	cmd.Flags().IntVar(&opts.minSeeders, "min-seeders", 0, "Reserved, BT uses the download policy for seed thresholds")
	cmd.Flags().Float64Var(&opts.maxSizeGB, "max-size-gb", 0, "Reserved, configure download.limits for size limits")
	cmd.Flags().StringSliceVar(&opts.preferTags, "prefer-tags", nil, "Reserved, BT does not accept extra scoring tags")
	cmd.Flags().StringVar(&opts.downloadSavePath, "download-save-path", "", "Override bt[].downloader.save_path (absolute qB path)")
	cmd.Flags().StringVar(&opts.downloadCategory, "download-category", "", "Override bt[].downloader.category for exact qB matching")
	return cmd
}

// runEpisodeFetch executes the command and renders its result.
func runEpisodeFetch(ctx context.Context, cmd *cobra.Command, global *globalOptions, opts *episodeFetchOptions) error {
	opts.source = strings.ToLower(strings.TrimSpace(opts.source))
	if opts.handoffFile != "" || opts.handoffID != "" {
		if opts.handoffFile == "" || opts.handoffID == "" || opts.torrentFile != "" || (opts.source != "pan" && opts.source != "bt") ||
			opts.site != "" || opts.downloadSavePath != "" || opts.downloadCategory != "" {
			return invalidArgument("use --file RELATIVE --instance ID with one episode and --source bt or pan")
		}
	}
	if (opts.torrentFile != "" || opts.acceptUnknownSeeders) && (!strings.EqualFold(strings.TrimSpace(opts.source), "bt") || opts.torrentFile == "") {
		return invalidArgument("use --source bt --torrent FILE for local torrent imports")
	}
	if opts.upgrade != "" || (cmd != nil && cmd.Flags().Changed("upgrade")) {
		if (opts.source != "bt" && opts.source != "pan") || strings.TrimSpace(opts.upgrade) == "" || opts.episodes == "" {
			return invalidArgument("episode fetch: --upgrade requires one registered BT or drive episode and a target quality")
		}
	}
	switch source := strings.ToLower(strings.TrimSpace(opts.source)); source {
	case "", "cms":
		if err := rejectBTFlags(opts); err != nil {
			return err
		}
		return runCMSFetch(ctx, cmd, global, opts)
	case "pan":
		if opts.episodes == "" && opts.handoffFile == "" {
			if err := rejectPanFlags(cmd, opts); err != nil {
				return err
			}
			result, err := fetchPanLinks(ctx, global, opts)
			if result != nil {
				printEpisodeWarnings(result.Warnings)
			}
			if err != nil {
				return err
			}
			return printPanFetchResult(result, global != nil && global.json)
		}
		if opts.site != "" || opts.downloadSavePath != "" || opts.downloadCategory != "" {
			return invalidArgument("drive deliveries use configured roots and search permissions")
		}
		fallthrough
	case "bt":
		result, err := fetchBTEpisodes(ctx, global, opts)
		if result != nil {
			printEpisodeWarnings(result.Warnings)
		}
		if result != nil && (err == nil || result.Partial || len(result.Episodes) > 0 || result.JobID > 0 || result.SkipReason != "") {
			if printErr := printBTFetchResult(result, global != nil && global.json); printErr != nil {
				return errors.Join(err, printErr)
			}
		}
		return err
	default:
		return invalidArgument("episode fetch: --source %q is not supported (want cms, bt or pan)", opts.source)
	}
}

// printWarnings writes human-readable warnings to stderr; --json consumers get
// the same text in the result document.
func printEpisodeWarnings(warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintln(os.Stderr, "warn: "+warning)
	}
}

// rejectBTFlags stops the CMS path from silently ignoring BT-only flags.
//
// --year is deliberately absent here: the CMS branch needs it to
// disambiguate same-name entries, so it is accepted (and used) there too.
func rejectBTFlags(opts *episodeFetchOptions) error {
	switch {
	case opts.wait:
		return invalidArgument("episode fetch: --wait is only valid with --source bt")
	case strings.TrimSpace(opts.query) != "":
		return invalidArgument("episode fetch: --query is only valid with --source bt")
	case strings.TrimSpace(opts.mediaType) != "" && strings.TrimSpace(opts.mediaType) != "tv":
		return invalidArgument("episode fetch: --media-type is only valid with --source bt")
	case len(opts.preferTags) > 0 || len(opts.aliases) > 0:
		return invalidArgument("episode fetch: --prefer-tags / --alias are only valid with --source bt")
		// --tmdb-id is allowed for CMS too: it is the identity the withdrawal guard
		// checks, not a BT selector.
	}
	return nil
}

// cmsSearchHit pairs one CMS item with the site that returned it. A locator is
// "site|vod", so the winner's site must travel with the winner -- taking the
// first configured site instead is exactly the  bug.
type cmsSearchHit struct {
	site config.CMSSource
	item cms.Item
}

// cmsSitesForFetch resolves --site to one site, or to every alive CMS site when
// the flag is empty. An explicit --site keeps working for
// debugging; omitting it now aggregates instead of being an error.
func cmsSitesForFetch(all []config.CMSSource, key, sourcesPath string) ([]config.CMSSource, error) {
	key = strings.TrimSpace(key)
	if key != "" {
		site, err := findCMSSite(all, key)
		if err != nil {
			return nil, err
		}
		if !site.Alive {
			return nil, invalidArgument("episode fetch: site %q is disabled (alive: false) in %s", site.Key, sourcesPath)
		}
		return []config.CMSSource{site}, nil
	}
	sites := make([]config.CMSSource, 0, len(all))
	for _, site := range all {
		if !site.Alive || len(site.EndpointList()) == 0 {
			continue
		}
		sites = append(sites, site)
	}
	if len(sites) == 0 {
		return nil, invalidArgument("episode fetch: no enabled CMS sites with api or endpoints in %s, check --site or sources.yaml", sourcesPath)
	}
	return sites, nil
}

// cmsSelectCandidate flattens one CMS item; it is the only CMS → select adapter.
func cmsSelectCandidate(hit cmsSearchHit) selector.Candidate {
	return selector.Candidate{
		Site:    hit.site.Key,
		ID:      hit.item.VodID,
		Title:   hit.item.VodName,
		Year:    selector.ParseYear(hit.item.VodYear),
		Area:    hit.item.VodArea,
		Class:   hit.item.VodClass,
		Actor:   hit.item.VodActor,
		Remarks: hit.item.VodRemarks,
	}
}

// findCMSSite looks up one site by key and lists the alternatives on failure,
// because a typo in --site is the most common operator mistake.
func findCMSSite(sites []config.CMSSource, key string) (config.CMSSource, error) {
	key = strings.TrimSpace(key)
	for _, site := range sites {
		if site.Key == key {
			return site, nil
		}
	}
	keys := make([]string, 0, len(sites))
	for _, site := range sites {
		keys = append(keys, site.Key)
	}
	if len(keys) == 0 {
		return config.CMSSource{}, invalidArgument("episode fetch: site %q not found: sources.yaml has no cms entries", key)
	}
	return config.CMSSource{}, invalidArgument("episode fetch: site %q not found; available: %s", key, strings.Join(keys, ", "))
}

// buildStableStrmURL is the stable strm content:
//
//	http://{serve}/hls?tmdb={id}&type={tv|movie}&season={s}&ep={n}
//	http://{serve}/hls?tmdb={id}&type=movie
//
// It carries no site, no vod_id and no m3u8 URL: the work identity plus the
// episode coordinate are the durable facts, and selecting a site/line is the
// playback request's job. A movie has no episode coordinate, so season/ep are
// omitted for type=movie.
func buildStableStrmURL(serveURL string, tmdbID int64, mediaType string, season, episode int) string {
	base := strings.TrimRight(serveURL, "/") + "/hls?tmdb=" + strconv.FormatInt(tmdbID, 10)
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		mediaType = "tv"
	}
	base += "&type=" + url.QueryEscape(mediaType)
	if mediaType == "movie" {
		return base
	}
	base += fmt.Sprintf("&season=%d&ep=%d", season, episode)
	return base
}

// mediaDirName is the 飞牛 scrape key: "{剧名} ({年份})". A missing year drops
// the parentheses rather than producing a bare "()".
//
// mediaDirName / strmFileName / mediaName delegate to internal/libraryfile so
// the writer and every reader (reconcile, old-strm migration, future cleanup)
// share exactly one naming rule instead of three copies that drift.
func mediaDirName(title, year string) string { return libraryfile.DirName(title, year) }

// strmFileName is "{剧名} S01E01.strm".
func strmFileName(title string, season, episode int) string {
	return libraryfile.StrmFileName(title, season, episode)
}

// parseEpisodeNumbers expands --episodes into a sorted, de-duplicated 1-based
// list. An empty spec means every episode the CMS lists. "1-16", "5", "2-"
// and "1,3,5" are accepted; bounds are validated against the site data.
func parseEpisodeNumbers(spec string, max int) ([]int, error) {
	if max < 1 {
		return nil, errors.New("episode fetch: no episodes available")
	}
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, "all") {
		numbers := make([]int, 0, max)
		for n := 1; n <= max; n++ {
			numbers = append(numbers, n)
		}
		return numbers, nil
	}

	selected := make(map[int]struct{})
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		low, high := 0, 0
		if left, right, isRange := strings.Cut(part, "-"); isRange {
			var err error
			if low, err = parseEpisodeBound(strings.TrimSpace(left), 1); err != nil {
				return nil, invalidArgument("episode fetch: --episodes %q: %w", spec, err)
			}
			if high, err = parseEpisodeBound(strings.TrimSpace(right), max); err != nil {
				return nil, invalidArgument("episode fetch: --episodes %q: %w", spec, err)
			}
		} else {
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil, invalidArgument("episode fetch: --episodes %q: %q is not a number or range", spec, part)
			}
			low, high = n, n
		}
		if low < 1 || high < 1 || low > high {
			return nil, invalidArgument("episode fetch: --episodes %q: invalid range %d-%d", spec, low, high)
		}
		if high > max {
			return nil, invalidArgument("episode fetch: --episodes %q: episode %d is out of range (site lists %d)", spec, high, max)
		}
		for n := low; n <= high; n++ {
			selected[n] = struct{}{}
		}
	}
	if len(selected) == 0 {
		return nil, invalidArgument("episode fetch: --episodes %q selects nothing", spec)
	}

	numbers := make([]int, 0, len(selected))
	for n := range selected {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	return numbers, nil
}

// cifsOutWarning reports whether out is on a CIFS/SMB mount. Writing there
// never reaches 飞牛's inotify watcher,
// so the operator must be told even though the write itself succeeds.
func cifsOutWarning(out, flagName string) (string, bool) {
	cleaned := filepath.Clean(out)
	mount := ""
	if isUnder(cleaned, "/mnt/fnos") {
		mount = "/mnt/fnos"
	} else if detected, ok := cifsMountFor(cleaned); ok {
		mount = detected
	}
	if mount == "" {
		return "", false
	}
	return fmt.Sprintf(
		"%s %q is on CIFS/SMB %q, inotify will miss writes. "+
			"Run rk on the NAS with a local path such as /srv/reelkeeper/media/tv",
		flagName, cleaned, mount), true
}

// cifsMountFor scans /proc/mounts for a CIFS/SMB mount containing path. It is
// best-effort: an unreadable /proc/mounts must not fail the command.
func cifsMountFor(path string) (string, bool) {
	file, err := os.Open("/proc/mounts")
	if err != nil {
		return "", false
	}
	defer file.Close()

	longest := ""
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		switch fields[2] {
		case "cifs", "smbfs", "smb3":
		default:
			continue
		}
		mountpoint := unescapeMountField(fields[1])
		if isUnder(path, mountpoint) && len(mountpoint) > len(longest) {
			longest = mountpoint
		}
	}
	return longest, longest != ""
}

// unescapeMountField decodes the octal escapes (/proc/mounts uses \040 for a
// space) so a path with spaces still compares correctly.
func unescapeMountField(field string) string {
	if !strings.Contains(field, "\\") {
		return field
	}
	var b strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) {
			if value, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(value))
				i += 3
				continue
			}
		}
		b.WriteByte(field[i])
	}
	return b.String()
}

// isUnder reports whether path is root itself or lives below it.
func isUnder(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	return strings.HasPrefix(path, root+string(os.PathSeparator))
}

// --- BT source: Prowlarr search → qBittorrent download → materialize ---

// btFetchAttempt is the durable attempt evidence of one manual job.
type btFetchAttempt struct {
	Generation      int    `json:"generation"`
	ExternalID      string `json:"external_id,omitempty"`
	SubmissionState string `json:"submission_state,omitempty"`
	SavePath        string `json:"save_path,omitempty"`
	Category        string `json:"category,omitempty"`
	SubmitCount     int    `json:"submit_count,omitempty"`
}

// btFetchIngest is the durable prepared/published artifact evidence.
type btFetchIngest struct {
	State     string `json:"state"`
	Format    string `json:"format,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	FinalPath string `json:"final_path,omitempty"`
}

// btFetchArtifact is one registered artifact produced by the job.
type btFetchArtifact struct {
	Path    string `json:"path"`
	Season  *int   `json:"season,omitempty"`
	Episode *int   `json:"episode,omitempty"`
	Kind    string `json:"kind"`
	TaskID  int64  `json:"task_id,omitempty"`
	Format  string `json:"format,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`
}

type btFetchJob struct {
	Episode      int    `json:"episode,omitempty"`
	JobID        int64  `json:"job_id,omitempty"`
	State        string `json:"state,omitempty"`
	SkipReason   string `json:"skip_reason,omitempty"`
	LocalQuality string `json:"local_quality,omitempty"`
}

type btFetchResult struct {
	Files []download.ImportFile `json:"files,omitempty"`
	btFetchJob
	Episodes      []btFetchJob             `json:"episodes,omitempty"`
	Partial       bool                     `json:"partial,omitempty"`
	Source        string                   `json:"source"`
	Site          string                   `json:"site,omitempty"`
	Title         string                   `json:"title,omitempty"`
	TMDBID        int64                    `json:"tmdb_id,omitempty"`
	Authorization string                   `json:"authorization,omitempty"`
	Season        int                      `json:"season"`
	TargetQuality string                   `json:"target_quality,omitempty"`
	Queries       []string                 `json:"queries,omitempty"`
	AliasSources  map[string]string        `json:"alias_sources,omitempty"`
	MediaRoot     string                   `json:"media_root,omitempty"`
	SavePath      string                   `json:"save_path,omitempty"`
	DryRun        bool                     `json:"dry_run"`
	Waited        bool                     `json:"waited"`
	Timeout       bool                     `json:"timeout"`
	Canceled      bool                     `json:"canceled"`
	Dir           string                   `json:"dir,omitempty"`
	Candidates    []download.CandidateView `json:"candidates,omitempty"`
	Attempts      []btFetchAttempt         `json:"attempts,omitempty"`
	Ingests       []btFetchIngest          `json:"ingests,omitempty"`
	Artifacts     []btFetchArtifact        `json:"artifacts,omitempty"`
	Warnings      []string                 `json:"warnings,omitempty"`
}

// fetchBTEpisodes runs the manual BT authorization without printing. The real
// work lives in episode_bt_manual.go: the command builds the same Runner as
// automatic downloads and never constructs a Prowlarr/qB client itself.
func fetchBTEpisodes(ctx context.Context, global *globalOptions, opts *episodeFetchOptions) (*btFetchResult, error) {
	if err := validateManualBTOpts(opts); err != nil {
		return nil, err
	}
	rt, err := manualBTRuntimeResolver(global, opts)
	if err != nil {
		return nil, err
	}
	defer rt.shutdown()
	return runManualBTFetch(ctx, rt, opts)
}

func printBTFetchResult(result *btFetchResult, asJSON bool) error {
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(result); err != nil {
			return fmt.Errorf("encode JSON result: %w", err)
		}
		return nil
	}

	fmt.Printf("tmdb=%d  title=%s  season=%d  quality=%s  authorization=%s\n", result.TMDBID, result.Title, result.Season, result.TargetQuality, result.Authorization)
	for _, item := range result.items() {
		fmt.Printf("  E%02d", item.Episode)
		if item.JobID > 0 {
			fmt.Printf("  job=%d state=%s", item.JobID, item.State)
		}
		if item.LocalQuality != "" {
			fmt.Printf("  local=%s", item.LocalQuality)
		}
		if item.SkipReason != "" {
			fmt.Printf("  skipped %s", whyReason(item.SkipReason))
		}
		fmt.Println()
	}
	if result.DryRun {
		if len(result.Queries) > 0 {
			fmt.Printf("query  %s\n", strings.Join(result.Queries, " | "))
		}
		for _, file := range result.Files {
			fmt.Printf("  selected=%t E%02d %s %s\n", file.Selected, file.Episode, humanBytes(file.Bytes), file.Name)
		}
		for _, candidate := range result.Candidates {
			verdict := "accepted"
			if !candidate.Eligible {
				verdict = "rejected: " + whyReason(candidate.Reason)
			}
			if candidate.Confirmed != nil {
				verdict += fmt.Sprintf("  manifest=%v  selected=%v", candidate.Confirmed, candidate.Selected)
			}
			if len(candidate.Reasons) > 0 {
				verdict += fmt.Sprintf("  reasons=%v", candidate.Reasons)
			}
			seeds := fmt.Sprint(candidate.Seeders)
			if candidate.Seeders < 0 {
				seeds = "unknown"
			}
			fmt.Printf("  %8s  S=%-5s [%s] %s  %s\n",
				humanBytes(candidate.Size), seeds, candidate.Indexer,
				candidate.Title, verdict)
		}
		if result.Partial {
			fmt.Fprintln(os.Stderr, "warn: partial results, some queries failed or manifests remain unverified")
		}
		fmt.Printf("dry-run: %d candidates (no jobs, torrents or files added)\n", len(result.Candidates))
		return nil
	}
	if len(result.Episodes) > 0 {
		if result.Timeout {
			fmt.Fprintln(os.Stderr, "warn: timed out, jobs retained")
		}
		return nil
	}
	for _, attempt := range result.Artifacts {
		fmt.Printf("  wrote %s  format=%s bytes=%d task=%d\n",
			attempt.Path, attempt.Format, attempt.Bytes, attempt.TaskID)
	}
	for _, ingest := range result.Ingests {
		fmt.Printf("  ingest %s  %s  bytes=%d\n", ingest.State, ingest.FinalPath, ingest.Bytes)
	}
	switch {
	case result.Timeout:
		fmt.Fprintf(os.Stderr, "warn: timeout: qB and download state unchanged, job=%d state=%s\n", result.JobID, result.State)
	case result.Canceled:
		fmt.Fprintf(os.Stderr, "warn: canceled: job=%d, check download why for external state\n", result.JobID)
	case !result.Waited:
		fmt.Fprintln(os.Stderr, "hint: use --wait to advance through import")
	default:
		fmt.Printf("done: job=%d state=%s\n", result.JobID, result.State)
	}
	fmt.Println("qB files retained for seeding, existing STRM retained")
	return nil
}

// humanBytes keeps candidate sizes readable in the terminal output.
func humanBytes(size int64) string {
	const (
		mib = 1 << 20
		gib = 1 << 30
	)
	switch {
	case size >= gib:
		return fmt.Sprintf("%.1f GiB", float64(size)/gib)
	case size >= mib:
		return fmt.Sprintf("%.0f MiB", float64(size)/mib)
	default:
		return fmt.Sprintf("%d B", size)
	}
}

// candidateReasonText renders one scored row's "why" for the terminal. The
// JSON output keeps the structured ScoreReasons slice; this is display only.
func candidateReasonText(reasons []string) string {
	if len(reasons) == 0 {
		return "no matching signals"
	}
	return strings.Join(reasons, " + ")
}

// scoredScore is the leading verdict of a candidate line. The width is padded
// so the size / seeders columns of consecutive candidates line up.
func scoredScore(score int) string {
	return fmt.Sprintf("score=%-3d", score)
}

// scoredReasons renders the additive reasons that built the score. cms / bt /
// pan all call it, so the three dry-runs read the same.
func scoredReasons(reasons []string) string {
	return "score: " + candidateReasonText(reasons)
}

// candidateMark is the leading symbol of a candidate line: "++" handed to the
// downloader, "★" the engine's winner, "x" hard-filtered out, "  " eligible
// but not chosen. Fixed width so the columns line up.
func candidateMark(selected, added, filtered bool) string {
	switch {
	case added:
		return "++"
	case selected:
		return "★ "
	case filtered:
		return "x "
	default:
		return "  "
	}
}

// --- pan source: PanSou search → record share links (transfer not implemented) ---

// panTransferWarning is the machine-readable sentence repeated in every pan
// result. Pan fetching only records links; transferred must stay 0 so a caller
// cannot mistake link recording for a completed transfer.
const panTransferWarning = "manual pan fetch records links only; automated landing transfers via transfer.qas"

// panFetchLink is one deduplicated PanSou result and its engine verdict.
// Score / ScoreReasons / Filtered / FilterReason are the internal/select
// verdict, identical in shape to the CMS and BT candidates;
// Priority stays the quality-derived source.priority written to the store.
// A filtered link is listed (filtered=true + filter_reason) but not recorded.
type panFetchLink struct {
	URL      string `json:"url"`
	Password string `json:"password,omitempty"`
	Note     string `json:"note,omitempty"`
	Source   string `json:"source,omitempty"`
	DateTime string `json:"datetime,omitempty"`
	Quality  string `json:"quality,omitempty"`
	Priority int    `json:"priority"`
	scoredCandidate
	SourceID int64 `json:"source_id,omitempty"`
}

// panFetchResult is the --json document of "rk episode fetch --source pan".
// The three fields the contract requires (recorded / transferred / warning) are
// always present, even when every other field is empty.
type panFetchResult struct {
	Source      string         `json:"source"`
	Site        string         `json:"site"`
	Title       string         `json:"title"`
	Query       string         `json:"query"`
	Base        string         `json:"base"`
	CloudTypes  []string       `json:"cloud_types,omitempty"`
	Total       int            `json:"total"` // search hits before URL de-duplication
	Recorded    int            `json:"recorded"`
	Transferred int            `json:"transferred"`
	Warning     string         `json:"warning"`
	DryRun      bool           `json:"dry_run"`
	Links       []panFetchLink `json:"links"`
	Mounts      []pan.Mount    `json:"mounts,omitempty"`
	Warnings    []string       `json:"warnings,omitempty"`
}

// rejectPanFlags stops the pan path from silently ignoring flags that only
// make sense for CMS (--out) or BT (--wait, qB tuning). --episodes is rejected
// because PanSou returns whole-show share links, not episode files.
func rejectPanFlags(cmd *cobra.Command, opts *episodeFetchOptions) error {
	if opts.wait || strings.TrimSpace(opts.query) != "" {
		return invalidArgument("episode fetch: --wait / --query are only valid with --source bt")
	}
	if strings.TrimSpace(opts.mediaRoot) != "" {
		return invalidArgument("episode fetch: --media-root is only valid with --source cms or bt")
	}
	if strings.TrimSpace(opts.episodes) != "" {
		return invalidArgument("episode fetch: --episodes is not supported with --source pan: PanSou returns whole-show share links, not episode files")
	}
	if mediaType := strings.ToLower(strings.TrimSpace(opts.mediaType)); mediaType != "" && mediaType != "tv" {
		return invalidArgument("episode fetch: --media-type is only valid with --source bt")
	}
	if opts.year != 0 || len(opts.preferTags) > 0 || len(opts.aliases) > 0 ||
		opts.minSeeders != 0 || opts.maxSizeGB != 0 {
		return invalidArgument("episode fetch: --year / --prefer-tags / --alias / --min-seeders / --max-size-gb are only valid with --source bt")
	}
	if cmd != nil {
		for _, name := range []string{"serve-url", "timeout", "poll"} {
			if cmd.Flags().Changed(name) {
				return invalidArgument("episode fetch: --%s is not used by --source pan", name)
			}
		}
	}
	return nil
}

// fetchPanLinks runs the pan pipeline without printing: PanSou search →
// de-duplicate by URL → write source rows (kind=pan). It never transfers and
// never writes files.
func fetchPanLinks(ctx context.Context, global *globalOptions, opts *episodeFetchOptions) (*panFetchResult, error) {
	title := strings.TrimSpace(opts.title)
	if title == "" {
		return nil, invalidArgument("episode fetch: --title is required")
	}
	if opts.seasonSet && opts.season < 1 {
		return nil, invalidArgument("episode fetch: --season must be >= 1, got %d", opts.season)
	}
	if opts.tmdbID < 0 {
		return nil, invalidArgument("episode fetch: --tmdb-id must be >= 0, got %d", opts.tmdbID)
	}

	sourcesPath := resolveSourcesPath(global, opts.sources)
	sites, err := pan.LoadSites(sourcesPath)
	if err != nil {
		return nil, fmt.Errorf("episode fetch: %w", err)
	}
	site, err := findPanSite(sites, opts.site)
	if err != nil {
		return nil, err
	}

	client := pan.New(pan.Config{Base: site.Base, Types: site.CloudTypes()})
	result := &panFetchResult{
		Source:     "pan",
		Site:       site.Key,
		Title:      title,
		Query:      title,
		Base:       client.Base(),
		CloudTypes: client.Types(),
		Warning:    panTransferWarning,
		DryRun:     opts.dryRun,
		Links:      make([]panFetchLink, 0, 16),
	}

	// a pan fetch only records links (no file is written here), so a
	// marker is a warning, not a refusal — the automatic landing decision is what
	// actually writes, and it is blocked by the same marker. Saying so keeps the
	// operator from expecting a later auto round to use the link.
	panGuard := loadFetchWithdrawalGuard(ctx, global, opts)
	result.Warnings = append(result.Warnings, panGuard.warnings...)
	if panGuard.known && (panGuard.titleMarked || panGuard.blocked(opts.season, 0) || panGuard.anyEpisodeMarked()) {
		result.Warnings = append(result.Warnings,
			"withdrawn, saving links only, auto will skip publication. "+fetchWithdrawRestoreHint)
	}

	mounts, mountErr := pan.DetectMounts()
	switch {
	case errors.Is(mountErr, pan.ErrMountsUnsupported):
		result.Warnings = append(result.Warnings,
			"cannot check rclone mounts outside Linux")
	case mountErr != nil:
		result.Warnings = append(result.Warnings, fmt.Sprintf("mount check failed: %v", mountErr))
	default:
		result.Mounts = mounts
		switch {
		case len(mounts) == 0:
			result.Warnings = append(result.Warnings,
				"no fuse.rclone mount, saving links only")
		case site.MountRoot != "" && !mountCovers(mounts, site.MountRoot):
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"pan[%s].mount=%q is not mounted, check mount | grep fuse.rclone",
				site.Key, site.MountRoot))
		}
	}

	found, err := client.Search(ctx, title, 0)
	if err != nil {
		return result, fmt.Errorf("episode fetch: pan %s search %q: %w", site.Key, title, err)
	}
	result.Total = len(found)

	// the links go through the same scoring engine and the same
	// rule document as CMS/BT. Pan keeps every acceptable link (selector.Rank
	// semantics): a PanSou hit is a whole-show share, and the operator wants each
	// one recorded, best first -- see internal/source/pan/candidate.go and
	// configs/selection.pan.example.yaml.
	rules, err := config.LoadSelectionForOrDefault(resolveDataDir(global), selector.KindPan)
	if err != nil {
		return result, fmt.Errorf("episode fetch: %w", err)
	}
	deduped := dedupePanResults(found)
	if len(deduped) == 0 {
		// Zero hits is a normal answer (nobody shared this show), unlike "hits
		// that all failed the rules", which is a rule problem and returns the
		// scored table below.
		result.Warnings = append(result.Warnings, "PanSou returned no links")
		if opts.dryRun {
			return result, nil
		}
	}

	table := []selector.Row(nil)    // every deduplicated link, filtered ones included
	accepted := []selector.Row(nil) // the rows Rank would have kept
	if len(deduped) > 0 {
		table, accepted, err = panScoredRows(pan.Candidates(site.Key, deduped), selector.Query{Title: title}, rules)
		if err != nil {
			// *selector.Error lists every link, its score and why it was dropped,
			// and its hint names selection.pan.yaml.
			return result, fmt.Errorf("episode fetch: %w", err)
		}
		if skipped := len(deduped) - len(accepted); skipped > 0 {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"selection.pan.yaml rejected %d PanSou links",
				skipped))
		}
	}

	// Record only what Rank would have kept, but keep the table complete: table
	// holds every link, accepted is a subsequence of it (eligible rows sort
	// first), so one walk maps row index → result.Links position without
	// re-testing the accept rule here.
	positions := make(map[int]int, len(accepted))
	next := 0
	for position, row := range table {
		if next < len(accepted) && accepted[next].Index == row.Index {
			positions[row.Index] = position
			next++
		}
	}

	for _, row := range table {
		link := deduped[row.Index]
		quality := pan.QualityForNote(link.Note)
		result.Links = append(result.Links, panFetchLink{
			URL:      link.URL,
			Password: link.Password,
			Note:     link.Note,
			Source:   link.Source,
			DateTime: link.DateTime,
			Quality:  quality,
			Priority: pan.PriorityForQuality(quality),
			scoredCandidate: scoredCandidate{
				Score:        row.Score,
				ScoreReasons: row.Reasons,
				Filtered:     row.Filtered,
				FilterReason: row.FilterReason,
			},
		})
	}
	if opts.dryRun {
		return result, nil
	}

	dbPath := filepath.Join(resolveDataDir(global), "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		return result, fmt.Errorf("episode fetch: open registry %q: %w", dbPath, err)
	}
	defer st.Close()

	for _, row := range accepted {
		link := &result.Links[positions[row.Index]]
		// Until Transfer is implemented, locator is the share URL rather than a
		// path inside the rclone mount. Keeping the URL is what makes the link re-checkable and
		// transferable later.
		kind := "pan"
		locator := link.URL
		priority := link.Priority
		source := &registry.Source{Kind: &kind, Locator: &locator, Priority: &priority}
		if opts.tmdbID > 0 {
			tmdbID := opts.tmdbID
			source.TMDBID = &tmdbID
		}
		if opts.seasonSet {
			season := opts.season
			source.Season = &season
		}
		// Deliberately leave source.Quality NULL for pan rows. The store's
		// unique identity includes quality, so writing the note's quality label
		// would create a second row whenever PanSou's free-text note changes
		// category between runs (same URL: "…4K…" today, no keyword tomorrow).
		// The quality signal is carried by priority, which UpsertSource
		// refreshes on every hit, and by the JSON/text output. Guaranteeing one
		// row per URL is the point; quality is a derived hint, not an
		// identity column.
		id, err := st.UpsertSource(ctx, source)
		if err != nil {
			return result, fmt.Errorf("episode fetch: record pan link %q: %w", link.URL, err)
		}
		link.SourceID = id
		result.Recorded++
	}
	return result, nil
}

// panScoredRows scores every deduplicated PanSou link and returns the full
// table together with the rows selector.Rank would have kept.
//
// Rank only returns the accepted rows, so the complete table (filtered rows
// included, each with its filter reason) comes from selector.Pick with
// require_unique forced off -- which is exactly Rank's own stance: pan never
// wants one winner. The accept rule below is Rank's, verbatim: eligible and
// score ≥ min_score.
func panScoredRows(candidates []selector.Candidate, query selector.Query, rules *selector.Rules) ([]selector.Row, []selector.Row, error) {
	inspect := *rules
	inspect.RequireUnique = false
	decision, err := selector.Pick(candidates, query, &inspect)
	if err != nil {
		var selectionErr *selector.Error
		if errors.As(err, &selectionErr) {
			return selectionErr.Rows, nil, err
		}
		return nil, nil, err
	}
	accepted := make([]selector.Row, 0, len(decision.Rows))
	for _, row := range decision.Rows {
		if !row.Filtered && row.Score >= inspect.MinScore {
			accepted = append(accepted, row)
		}
	}
	return decision.Rows, accepted, nil
}

// findPanSite resolves --site against sources.yaml pan[]. With no --site it
// accepts exactly one configured entry.
func findPanSite(sites []pan.Site, key string) (pan.Site, error) {
	key = strings.TrimSpace(key)
	if key != "" {
		if site, ok := pan.Find(sites, key); ok {
			return site, nil
		}
		if len(sites) == 0 {
			return pan.Site{}, invalidArgument("episode fetch: pan source %q not found: sources.yaml has no pan entries", key)
		}
		return pan.Site{}, invalidArgument("episode fetch: pan source %q not found; available: %s",
			key, strings.Join(pan.SiteKeys(sites), ", "))
	}
	switch len(sites) {
	case 0:
		return pan.Site{}, invalidArgument("episode fetch: configure a pan entry with pan[].base in sources.yaml")
	case 1:
		return sites[0], nil
	default:
		return pan.Site{}, invalidArgument("episode fetch: sources.yaml has %d pan entries (%s); pass --site",
			len(sites), strings.Join(pan.SiteKeys(sites), ", "))
	}
}

// dedupePanResults keeps one entry per share URL. PanSou's plugins and
// Telegram channels frequently repost the same link; without this the source
// table would grow one row per repost (the store's identity includes quality,
// which can differ between notes). The best-quality copy wins, and the result
// is ordered by priority so the operator sees the 4K/1080p links first.
func dedupePanResults(results []pan.Result) []pan.Result {
	indexByURL := make(map[string]int, len(results))
	deduped := make([]pan.Result, 0, len(results))
	for _, result := range results {
		result.URL = strings.TrimSpace(result.URL)
		if result.URL == "" {
			continue
		}
		if index, seen := indexByURL[result.URL]; seen {
			if panResultBetter(result, deduped[index]) {
				deduped[index] = result
			}
			continue
		}
		indexByURL[result.URL] = len(deduped)
		deduped = append(deduped, result)
	}
	sort.SliceStable(deduped, func(i, j int) bool {
		return pan.PriorityForQuality(pan.QualityForNote(deduped[i].Note)) >
			pan.PriorityForQuality(pan.QualityForNote(deduped[j].Note))
	})
	return deduped
}

// panResultBetter reports whether candidate should replace current for the
// same URL: higher resolution first, then a copy that carries a password.
func panResultBetter(candidate, current pan.Result) bool {
	candidatePriority := pan.PriorityForQuality(pan.QualityForNote(candidate.Note))
	currentPriority := pan.PriorityForQuality(pan.QualityForNote(current.Note))
	if candidatePriority != currentPriority {
		return candidatePriority > currentPriority
	}
	return current.Password == "" && candidate.Password != ""
}

func printPanFetchResult(result *panFetchResult, asJSON bool) error {
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(result); err != nil {
			return fmt.Errorf("encode JSON result: %w", err)
		}
		return nil
	}

	fmt.Printf("site=%s  title=%s  query=%s  base=%s  cloud_types=%s\n",
		result.Site, result.Title, result.Query, result.Base, strings.Join(result.CloudTypes, "/"))
	if len(result.Mounts) == 0 {
		fmt.Printf("mounts: no fuse.rclone mount\n")
	} else {
		for _, mount := range result.Mounts {
			fmt.Printf("mount: %s  %s\n", mount.Path, mount.Device)
		}
	}

	const textLimit = 20
	if len(result.Links) > 0 {
		fmt.Printf("candidates by score (x rejected):\n")
	}
	shown := 0
	for _, link := range result.Links {
		if shown >= textLimit {
			break
		}
		shown++
		quality := link.Quality
		if quality == "" {
			quality = "?"
		}
		fmt.Printf("  %s%s  [p=%-3d %-5s] %s  %s\n",
			candidateMark(false, false, link.Filtered),
			scoredScore(link.Score),
			link.Priority, quality, link.URL, scoredReasons(link.ScoreReasons))
		if note := shortenPanNote(link.Note, 100); note != "" {
			fmt.Printf("            %s", note)
			if link.Source != "" {
				fmt.Printf("  (%s)", link.Source)
			}
			fmt.Println()
		}
		if link.Filtered && link.FilterReason != "" {
			fmt.Printf("            rejected: %s\n", link.FilterReason)
		}
	}
	if remaining := len(result.Links) - shown; remaining > 0 {
		fmt.Printf("%d more links, use --json for all\n", remaining)
	}

	if result.DryRun {
		fmt.Printf("dry-run: %d results, %d unique, no records or transfers\n",
			result.Total, len(result.Links))
		return nil
	}
	fmt.Printf("registered=%d transferred=%d  Manual fetch saves links only. Automatic transfers require transfer.qas and a mount.\n", result.Recorded, result.Transferred)
	return nil
}

// shortenPanNote keeps the terminal list readable; notes are free text from
// Telegram channels and can be arbitrarily long.
func shortenPanNote(note string, limit int) string {
	note = strings.TrimSpace(note)
	if limit <= 0 {
		return note
	}
	runes := []rune(note)
	if len(runes) <= limit {
		return note
	}
	return string(runes[:limit]) + "…"
}

func parseEpisodeBound(text string, fallback int) (int, error) {
	if text == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", text)
	}
	return n, nil
}
