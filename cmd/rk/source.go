package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const (
	// defaultCheckTimeout bounds one connectivity probe.
	defaultCheckTimeout = 30 * time.Second

	// defaultProbeQuery is the harmless keyword used to prove that Prowlarr's
	// search pipeline works end to end. It never adds a torrent.
	defaultProbeQuery = "test"

	// defaultProwlarrKeyEnv / defaultQBUserEnv / defaultQBPassEnv are the
	// documented environment variables. They are only fallbacks for a
	// sources.yaml entry that omits the *_env fields.
	defaultProwlarrKeyEnv = "PROWLARR_API_KEY"
	defaultQBUserEnv      = "QB_USERNAME"
	defaultQBPassEnv      = "QB_PASSWORD"
)

// sourceCheckOptions holds the flags of "rk source check".
type sourceCheckOptions struct {
	site    string
	all     bool
	sources string
	timeout time.Duration
}

// sourceCheckEntry is one probe result. A BT source yields two entries
// (indexer and downloader) so a half-broken setup is visible at a glance; a
// pan source yields one search entry, plus one shared mount probe.
type sourceCheckEntry struct {
	Search    *searchSummary    `json:"search,omitempty"`
	Sources   []bt.SourceStatus `json:"sources,omitempty"`
	Selection bool              `json:"selection_supported,omitempty"`
	Site      string            `json:"site"`
	Kind      string            `json:"kind"` // cms | bt-indexer | bt-downloader | pan-search | pan-mount
	URL       string            `json:"url,omitempty"`
	OK        bool              `json:"ok"`
	LatencyMS int64             `json:"latency_ms"`
	Detail    string            `json:"detail,omitempty"`
	Error     string            `json:"error,omitempty"`
}

// sourceCheckResult is the --json document of "rk source check".
type sourceCheckResult struct {
	OK       bool               `json:"ok"`
	Checks   []sourceCheckEntry `json:"checks"`
	Mounts   []pan.Mount        `json:"mounts,omitempty"`
	Warnings []string           `json:"warnings,omitempty"`
}

// newSourceCmd builds the "rk source" command group.
func newSourceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "source",
		Short: "Check source availability",
	}
	cmd.AddCommand(newSourceCheckCmd(), newSourceCatalogCmd(), newSourceSearchCmd())
	return cmd
}

// newSourceCheckCmd builds "rk source check".
func newSourceCheckCmd() *cobra.Command {
	opts := &sourceCheckOptions{}
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Test CMS, PanSou, rclone, Prowlarr and qBittorrent connectivity",
		Long:  "Probe sources from sources.yaml. BT checks search Prowlarr for test and read the qBittorrent version without adding torrents. Credentials come from the environment.\n\nUse --site pan to search all PanSou sources and check rclone mounts on Linux. No files are transferred.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSourceCheck(cmd.Context(), cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.site, "site", "", "Source key from sources.yaml or pan for all cloud drives")
	cmd.Flags().BoolVar(&opts.all, "all", false, "Check all CMS, cloud drive and BT sources")
	cmd.Flags().StringVar(&opts.sources, "sources", "", sourcesHelp)
	cmd.Flags().DurationVar(&opts.timeout, "timeout", defaultCheckTimeout, "Timeout per probe")
	return cmd
}

// runSourceCheck executes the command and renders its result.
func runSourceCheck(ctx context.Context, cmd *cobra.Command, opts *sourceCheckOptions) error {
	result, err := collectSourceChecks(ctx, cmd, opts)
	if err != nil {
		return err
	}
	// Persist before rendering: `rk status` reads the newest probe per site, and
	// a check whose result is only printed is exactly the gap this closes.
	recordSourceProbes(ctx, registryDBPath(globalOptionsFromCommand(cmd).config), result, cmd.ErrOrStderr())
	return renderSourceCheck(result, globalOptionsFromCommand(cmd).json)
}

// recordSourceProbes appends one source.probe event per check.
//
// Best-effort by design: the probe already ran, so a missing or unwritable
// registry must not turn a healthy site into a failed check. The warning is
// printed and the exit code stays whatever the probes decided.
func recordSourceProbes(ctx context.Context, dbPath string, result *sourceCheckResult, warn io.Writer) {
	if result == nil || len(result.Checks) == 0 {
		return
	}
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(warn, "warn: source check: could not save probe results: %v\n", err)
		return
	}
	defer st.Close()

	for _, check := range result.Checks {
		probe := events.SourceProbe{
			Site:      check.Site,
			Kind:      check.Kind,
			URL:       check.URL,
			OK:        check.OK,
			LatencyMS: check.LatencyMS,
			Detail:    check.Detail,
			Error:     check.Error,
		}
		if err := events.RecordSourceProbe(ctx, st, probe); err != nil {
			fmt.Fprintf(warn, "warn: source check: %v\n", err)
			return
		}
	}
}

// collectSourceChecks performs the probes without printing, so tests can assert
// on the result instead of scraping stdout.
func collectSourceChecks(ctx context.Context, cmd *cobra.Command, opts *sourceCheckOptions) (*sourceCheckResult, error) {
	global := globalOptionsFromCommand(cmd)

	sourcesPath := resolveSourcesPath(global, opts.sources)
	sources, err := config.LoadSources(sourcesPath)
	if err != nil {
		return nil, invalidArgument("source check: load sources %q: %w", sourcesPath, err)
	}
	// pan[] needs its own parse because sources.yaml pan[].base is not part of
	// internal/config's PanSource yet (see internal/source/pan/sites.go).
	panSites, err := pan.LoadSites(sourcesPath)
	if err != nil {
		return nil, invalidArgument("source check: %w", err)
	}

	if opts.timeout <= 0 {
		opts.timeout = defaultCheckTimeout
	}
	site := strings.TrimSpace(opts.site)
	if site == "" && !opts.all {
		return nil, invalidArgument("source check: --site is required (or use --all)")
	}

	result := &sourceCheckResult{Checks: make([]sourceCheckEntry, 0, len(sources.CMS)+2*len(sources.BT)+len(panSites)+1)}
	matched := false

	if site == "pan" && len(panSites) == 0 && !sources.BuiltinSearch {
		return nil, invalidArgument("source check: --site pan: sources.yaml %q has no pan entries", sourcesPath)
	}

	if opts.all || site != "" {
		for _, cmsSite := range sources.CMS {
			if site != "" && cmsSite.Key != site {
				continue
			}
			matched = true
			result.Checks = append(result.Checks, checkCMSSource(ctx, cmsSite, opts.timeout)...)
		}
	}
	for _, btSite := range sources.BT {
		if site != "" && btSite.Key != site {
			continue
		}
		matched = true
		entries, warnings := checkBTSource(ctx, btSite, opts.timeout)
		result.Checks = append(result.Checks, entries...)
		result.Warnings = append(result.Warnings, warnings...)
	}

	vault := config.Credentials{DataDir: resolveDataDir(global)}
	for _, index := range sources.Indexers {
		if site != "" && site != "bt" && site != index.ID {
			continue
		}
		matched = true
		result.Checks = append(result.Checks, checkIndex(ctx, index, vault, opts.timeout))
	}
	for _, driver := range sources.Downloaders {
		if site != "" && site != "bt" && site != driver.ID {
			continue
		}
		matched = true
		result.Checks = append(result.Checks, checkDriver(ctx, driver, vault, opts.timeout))
	}
	// site == "pan" is a kind selector (roughly like --source pan); any other
	// value is a concrete pan[].key. --all matches every configured entry.
	if sources.BuiltinSearch && (site == "" || site == "pan" || site == pan.BuiltinBase) {
		matched = true
		result.Checks = append(result.Checks, probeSearch(ctx, sources, opts.timeout))
	}
	matchedPanSites := make([]pan.Site, 0, len(panSites))
	for _, panSite := range panSites {
		if site != "" && site != "pan" && panSite.Key != site {
			continue
		}
		matched = true
		matchedPanSites = append(matchedPanSites, panSite)
		entry, warnings := checkPanSource(ctx, panSite, opts.timeout)
		result.Checks = append(result.Checks, entry)
		result.Warnings = append(result.Warnings, warnings...)
	}
	if len(matchedPanSites) > 0 {
		entry, mounts, warnings := checkPanMounts(matchedPanSites)
		result.Checks = append(result.Checks, entry)
		result.Mounts = mounts
		result.Warnings = append(result.Warnings, warnings...)
	}

	if !matched {
		available := make([]string, 0, len(sources.CMS)+len(sources.BT)+len(panSites))
		for _, cmsSite := range sources.CMS {
			available = append(available, "cms:"+cmsSite.Key)
		}
		for _, btSite := range sources.BT {
			available = append(available, "bt:"+btSite.Key)
		}
		for _, i := range sources.Indexers {
			available = append(available, "indexer:"+i.ID)
		}
		for _, d := range sources.Downloaders {
			available = append(available, "downloader:"+d.ID)
		}
		for _, panSite := range panSites {
			available = append(available, "pan:"+panSite.Key)
		}
		return nil, invalidArgument("source check: site %q not found; available: %s", site, strings.Join(available, ", "))
	}

	failures := 0
	for _, check := range result.Checks {
		if !check.OK {
			failures++
		}
	}
	result.OK = failures == 0
	return result, nil
}

// renderSourceCheck prints the result and turns failures into a non-zero exit.
func renderSourceCheck(result *sourceCheckResult, asJSON bool) error {
	failures := 0
	for _, check := range result.Checks {
		if !check.OK {
			failures++
		}
	}

	for _, warning := range result.Warnings {
		fmt.Fprintln(os.Stderr, "warn: source check: "+warning)
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(result); err != nil {
			return fmt.Errorf("encode JSON result: %w", err)
		}
		if failures > 0 {
			return fmt.Errorf("source check: %d of %d checks failed", failures, len(result.Checks))
		}
		return nil
	}

	for _, check := range result.Checks {
		for _, src := range check.Sources {
			fmt.Printf("%s #%d %s %s %s results=%d", check.Site, src.IndexerID, src.Stage, src.Status, src.Reason, src.Returned)
			if src.RetryAt != nil {
				fmt.Printf(" retry=%s", src.RetryAt.Format(time.RFC3339))
			}
			fmt.Println()
		}
		if check.OK {
			continue
		}
		detail := check.Detail
		if check.Error != "" {
			detail = check.Error
		}
		fmt.Fprintf(os.Stderr, "error: %-12s %-14s %6dms  %s\n", check.Kind, check.Site, check.LatencyMS, detail)
	}
	fmt.Printf("source check: passed=%d failed=%d mounts=%d\n", len(result.Checks)-failures, failures, len(result.Mounts))
	if failures > 0 {
		return reportedError{fmt.Errorf("source check: %d of %d checks failed", failures, len(result.Checks))}
	}
	return nil
}

// globalOptionsFromCommand reconstructs the root persistent flags without
// requiring newSourceCmd to take the shared options struct (root.go owns that
// wiring; this helper must not touch it).
func globalOptionsFromCommand(cmd *cobra.Command) *globalOptions {
	global := &globalOptions{}
	if cmd == nil || cmd.Root() == nil {
		return global
	}
	flags := cmd.Root().PersistentFlags()
	if flag := flags.Lookup("config"); flag != nil {
		global.config = flag.Value.String()
	}
	if flag := flags.Lookup("json"); flag != nil {
		global.json = flag.Value.String() == "true"
	}
	return global
}

// checkCMSSource probes every API endpoint of one AppleCMS site with ac=list.
// It deliberately does not call the adapter: this check is about reachability,
// and a CMS site with zero hits for a keyword is still healthy.
//
// One entry per endpoint, because a stable site key can carry mirrors with
// different fates (a blocked primary next to a working mirror). Each entry uses
// its own endpoint's Referer and reports the endpoint URL, which is what makes
// "the API is reachable but the CDN is not" a readable diagnosis.
func checkCMSSource(ctx context.Context, site config.CMSSource, timeout time.Duration) []sourceCheckEntry {
	endpoints := site.EndpointList()
	if !site.Alive {
		return []sourceCheckEntry{{Site: site.Key, Kind: "cms", URL: site.API,
			Error: "disabled in sources.yaml (alive: false)"}}
	}
	if len(endpoints) == 0 {
		return []sourceCheckEntry{{Site: site.Key, Kind: "cms", URL: site.API,
			Error: "missing api and endpoints[] in sources.yaml"}}
	}

	entries := make([]sourceCheckEntry, 0, len(endpoints))
	for i, candidate := range endpoints {
		entry := probeCMSEndpoint(ctx, site.Key, candidate.API, cmsEndpointReferer(candidate), timeout)
		if len(endpoints) > 1 {
			entry.Detail = strings.TrimSpace(fmt.Sprintf("endpoint %d/%d %s", i+1, len(endpoints), entry.Detail))
		}
		entries = append(entries, entry)
	}
	return entries
}

// cmsEndpointReferer returns the Referer to send to one configured endpoint,
// falling back to the endpoint's own origin like the adapter does.
func cmsEndpointReferer(endpoint config.CMSEndpoint) string {
	if referer := strings.TrimSpace(endpoint.Referer); referer != "" {
		return referer
	}
	parsed, err := url.Parse(endpoint.API)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host + "/"
}

// probeCMSEndpoint performs one ac=list GET against one endpoint.
func probeCMSEndpoint(ctx context.Context, siteKey, api, referer string, timeout time.Duration) sourceCheckEntry {
	entry := sourceCheckEntry{Site: siteKey, Kind: "cms", URL: api}
	endpoint, err := url.Parse(api)
	if err != nil {
		entry.Error = fmt.Sprintf("invalid API URL: %v", err)
		return entry
	}
	params := endpoint.Query()
	params.Set("ac", "list")
	endpoint.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		entry.Error = fmt.Sprintf("build request: %v", err)
		return entry
	}
	req.Header.Set("User-Agent", "ReelKeeper/1.0 (+rk source check)")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	client := &http.Client{Timeout: timeout}
	start := time.Now()
	resp, err := client.Do(req)
	entry.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		entry.Error = err.Error()
		return entry
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		entry.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return entry
	}
	entry.OK = true
	entry.Detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
	return entry
}

// checkPanSource probes one PanSou endpoint with a harmless keyword. It does
// not transfer anything: a search hit proves the instance and the configured
// cloud_types are reachable, nothing more.
func checkPanSource(ctx context.Context, site pan.Site, timeout time.Duration) (sourceCheckEntry, []string) {
	base := site.Base
	types := site.CloudTypes()
	entry := sourceCheckEntry{Site: site.Key, Kind: "pan-search", URL: base}
	client := pan.New(pan.Config{Base: base, Timeout: timeout, Types: types})

	start := time.Now()
	results, err := client.Search(ctx, defaultProbeQuery, 5)
	entry.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		entry.Error = err.Error()
		return entry, nil
	}
	entry.OK = true
	entry.Detail = fmt.Sprintf("search OK (query=%s, cloud_types=%s, results=%d%s)",
		defaultProbeQuery, strings.Join(types, "/"), len(results), truncatedNote(len(results), 5))
	return entry, nil
}

// truncatedNote makes it obvious that the probe capped the result list.
func truncatedNote(returned, limit int) string {
	if limit > 0 && returned >= limit {
		return ", truncated"
	}
	return ""
}

// checkPanMounts reads /proc/mounts once for every matched pan[] entry and
// compares the declared mount points. Missing mounts are warnings, not check
// failures: this dev machine legitimately has none, and a pan[] entry can be
// configured before 飞牛 mounts the drive.
func checkPanMounts(matched []pan.Site) (sourceCheckEntry, []pan.Mount, []string) {
	entry := sourceCheckEntry{Site: "rclone", Kind: "pan-mount", OK: true}
	warnings := make([]string, 0, len(matched))

	mounts, err := pan.DetectMounts()
	switch {
	case errors.Is(err, pan.ErrMountsUnsupported):
		entry.Detail = "/proc/mounts requires Linux"
		warnings = append(warnings, "skipped rclone mount check (Linux only)")
		return entry, mounts, warnings
	case err != nil:
		entry.OK = false
		entry.Error = err.Error()
		return entry, nil, warnings
	}

	if len(mounts) == 0 {
		entry.Detail = "no fuse.rclone mounts found"
		warnings = append(warnings, "no fuse.rclone mounts. Only PanSou search links are available")
	} else {
		paths := make([]string, 0, len(mounts))
		for _, mount := range mounts {
			paths = append(paths, mount.Path)
		}
		entry.Detail = fmt.Sprintf("found %d fuse.rclone mounts: %s", len(mounts), strings.Join(paths, ", "))
	}

	for _, site := range matched {
		if site.MountRoot == "" {
			continue
		}
		if !mountCovers(mounts, site.MountRoot) {
			warnings = append(warnings, fmt.Sprintf(
				"pan[%s].mount=%q is missing from fuse.rclone mounts. Check with mount | grep fuse.rclone",
				site.Key, site.MountRoot))
		}
	}
	return entry, mounts, warnings
}

// mountCovers reports whether path lives under one of the rclone mounts.
func mountCovers(mounts []pan.Mount, path string) bool {
	for _, mount := range mounts {
		if isUnder(path, mount.Path) {
			return true
		}
	}
	return false
}

// checkBTSource probes Prowlarr and qBittorrent for one bt[] entry. Neither
// probe mutates state: the search does not add anything, and qB only logs in
// and reads its version.
func checkBTSource(ctx context.Context, site config.BTSource, timeout time.Duration) ([]sourceCheckEntry, []string) {
	entries := make([]sourceCheckEntry, 0, 2)
	warnings := make([]string, 0, 1)

	keyEnv := strings.TrimSpace(site.APIKeyEnv)
	if keyEnv == "" {
		keyEnv = defaultProwlarrKeyEnv
	}
	index := config.Indexer{ID: site.Key, URL: site.URL, APIKeyEnv: keyEnv, Driver: "prowlarr"}
	if index.ID == "" {
		index.ID = "bt"
	}
	entries = append(entries, checkIndex(ctx, index, config.Credentials{}, timeout))

	qbEntry := sourceCheckEntry{Site: "qbittorrent", Kind: "bt-downloader", URL: site.Downloader.URL}
	userEnv := strings.TrimSpace(site.Downloader.UsernameEnv)
	if userEnv == "" {
		userEnv = defaultQBUserEnv
	}
	passEnv := strings.TrimSpace(site.Downloader.PasswordEnv)
	if passEnv == "" {
		passEnv = defaultQBPassEnv
	}
	username := os.Getenv(userEnv)
	password := os.Getenv(passEnv)
	if username == "" && password == "" {
		warnings = append(warnings, fmt.Sprintf(
			"%s or %s missing. qBittorrent may return 401 unless local authentication is bypassed", userEnv, passEnv))
	}
	switch {
	case strings.EqualFold(strings.TrimSpace(site.Downloader.Kind), "qbittorrent") ||
		strings.TrimSpace(site.Downloader.Kind) == "":
	case site.Downloader.Kind != "":
		qbEntry.Error = fmt.Sprintf("unsupported downloader %q (expected qbittorrent)", site.Downloader.Kind)
		entries = append(entries, qbEntry)
		return entries, warnings
	}
	if strings.TrimSpace(site.Downloader.URL) == "" {
		qbEntry.Error = "missing bt[].downloader.url in sources.yaml"
		entries = append(entries, qbEntry)
		return entries, warnings
	}

	client, err := bt.NewQB(bt.QBConfig{
		URL:      site.Downloader.URL,
		Username: username,
		Password: password,
		Timeout:  timeout,
	})
	if err != nil {
		qbEntry.Error = err.Error()
		entries = append(entries, qbEntry)
		return entries, warnings
	}
	start := time.Now()
	if err := client.Login(ctx); err != nil {
		qbEntry.LatencyMS = time.Since(start).Milliseconds()
		qbEntry.Error = err.Error()
		entries = append(entries, qbEntry)
		return entries, warnings
	}
	version, err := client.Version(ctx)
	qbEntry.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		qbEntry.Error = err.Error()
		entries = append(entries, qbEntry)
		return entries, warnings
	}
	qbEntry.OK = true
	qbEntry.Detail = "login OK, version " + version
	entries = append(entries, qbEntry)
	return entries, warnings
}
