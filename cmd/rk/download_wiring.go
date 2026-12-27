package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

type downloadOps interface {
	download.Planner
	download.Executor
}

var errNoBTSource = errors.New("no download device or drive configured")

// downloadWiringDeps are the already-open collaborators the wiring needs.
// The registry handle and rules document are owned by the caller so a stack
// never opens a second connection to the same database.
type downloadWiringDeps struct {
	Health      *roundHealth
	Policy      *rules.Engine
	Store       *store.Store
	DataDir     string
	SourcesPath string
	MediaRoot   string
	// SavePath / Category override the YAML values (CLI flags). Empty keeps
	// the bt[].downloader values.
	SavePath string
	Category string
	Timeout  time.Duration
}

// downloadWiringResult describes what was built. It contains no credentials:
// only the env var *names* are ever reported when one is missing.
type downloadWiringResult struct {
	PlanBlock  string
	InstanceID string
	Kind       string
	SavePath   string
	Category   string
	Summary    string
}

type downloadTargets struct {
	mediaRoot string
	instances map[string]download.Instance
	target    download.Instance
	indexers  []config.Indexer
	drives    []download.Drive
	warnings  []string
}

func (t downloadTargets) planBlock(policy rules.DownloadRules) string {
	if len(t.drives) > 0 && slices.Contains(policy.Kinds, rules.SourceKindPan) {
		return ""
	}
	if t.target.Driver == nil || !slices.Contains(policy.Kinds, rules.SourceKindBT) {
		return "downloader_required"
	}
	if !t.target.Driver.Capabilities().Submit {
		return "manual_delivery_required"
	}
	return ""
}

func downloadDestinations(sources *config.Sources, mediaRoot string, vault config.Credentials, overrides setup.DownloadOverrides, timeout time.Duration) (downloadTargets, error) {
	var out downloadTargets
	if len(sources.BT) == 0 && len(sources.Downloaders) == 0 &&
		!slices.ContainsFunc(sources.Drives, func(d config.Drive) bool { return !d.Disabled }) {
		return out, errNoBTSource
	}
	mediaRoot = strings.TrimSpace(mediaRoot)
	if mediaRoot == "" {
		mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
	}
	if !filepath.IsAbs(mediaRoot) {
		return out, errors.New("download wiring: media root must be an absolute path (--media-root or fntv.media_root)")
	}
	out.mediaRoot = filepath.Clean(mediaRoot)
	catalog := sources.Services
	if len(sources.BT) > 0 {
		if len(catalog.Downloaders) > 0 || len(catalog.Indexers) > 0 {
			return out, errors.New("download wiring: migrate bt[] before adding separate downloaders and indexers")
		}
		var err error
		catalog, err = legacyBT(sources.BT, vault, timeout, overrides.SavePath, overrides.Category)
		catalog.Drives = sources.Drives
		if err != nil {
			return out, err
		}
	}
	if err := catalog.Validate(); err != nil {
		return out, err
	}
	out.indexers = catalog.Indexers
	out.drives, out.warnings = configuredDrives(catalog, vault)
	out.instances = make(map[string]download.Instance)
	var defaultErr error
	for _, d := range catalog.Downloaders {
		d = overrides.Resolve(d)
		driver, err := buildDriver(d, vault, timeout)
		if err != nil {
			if d.ID == catalog.DefaultDownloaderID {
				defaultErr = fmt.Errorf("downloader %s: %w", d.ID, err)
			}
			out.warnings = append(out.warnings, fmt.Sprintf("downloader %s unavailable", d.ID))
			continue
		}
		out.instances[d.ID] = download.Instance{Driver: driver, SavePath: d.SavePath, Category: d.Category, Identity: d.Identity()}
	}
	if len(out.instances) == 0 && len(out.drives) == 0 {
		if defaultErr != nil {
			return out, defaultErr
		}
		return out, errNoBTSource
	}
	out.target = out.instances[catalog.DefaultDownloaderID]
	return out, nil
}

func buildDownloadRunner(deps downloadWiringDeps) (*download.Runner, downloadWiringResult, error) {
	var result downloadWiringResult
	if deps.Policy == nil || deps.Store == nil {
		return nil, result, errors.New("download wiring: policy and registry store are required")
	}
	sourcesPath := deps.SourcesPath
	sources, err := config.LoadSources(sourcesPath)
	if err != nil {
		return nil, result, invalidArgument("download wiring: %s: %w", sourcesPath, err)
	}
	timeout := deps.Timeout
	if timeout <= 0 {
		timeout = autoSourceTimeout
	}
	dataDir, err := filepath.Abs(deps.DataDir)
	if err != nil {
		return nil, result, fmt.Errorf("download wiring: resolve data directory: %w", err)
	}
	privateDir := filepath.Join(dataDir, "downloads", "private")
	stagingDir := filepath.Join(dataDir, "downloads", "staging")
	lockDir := filepath.Join(dataDir, "downloads", "locks")

	vault := config.Credentials{DataDir: dataDir}
	overrides := setup.DownloadOverrides{SavePath: deps.SavePath, Category: deps.Category}
	targets, err := downloadDestinations(sources, deps.MediaRoot, vault, overrides, timeout)
	if err != nil {
		return nil, result, err
	}
	target, drives, warnings := targets.target, targets.drives, targets.warnings
	var indexes download.Indexers
	for _, i := range targets.indexers {
		if i.Disabled {
			continue
		}
		client, err := buildIndex(i, vault, timeout)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("indexer %s unavailable: %v", i.ID, err))
			continue
		}
		indexes = append(indexes, download.ReleaseIndex{ID: i.ID, Client: client})
	}
	loc := time.Local
	if sources.Automation.TimeZone != "" {
		loc, err = time.LoadLocation(sources.Automation.TimeZone)
		if err != nil {
			return nil, result, errors.New("unknown library time zone")
		}
	}
	cfg := download.Config{
		ScanNotifier: scanAfterSave(dataDir, sources),
		Location:     loc, RefreshDates: seasonDates(deps.Store, tmdb.Config{APIKey: tmdbKey(dataDir, sources, "")}),
		Policy: deps.Policy, Store: deps.Store, Adapter: target.Driver, Drives: drives,
		MediaRoot: targets.mediaRoot, PrivateDir: privateDir, StagingDir: stagingDir, LockDir: lockDir,
		SavePath: target.SavePath, Category: target.Category, Instances: targets.instances,
		LegacyDefault: len(sources.BT) > 0 && len(targets.instances) == 1, FFprobePath: "ffprobe", FFMpegPath: "ffmpeg", Logger: rklog.Default(),
	}
	for _, d := range drives {
		if d.Official && d.Client != nil {
			cfg.SearchShares = driveSearch(dataDir, sourcesPath, sources, timeout, deps.Health)
			break
		}
	}
	if len(indexes) > 0 {
		cfg.Indexer = indexes
		cfg.ObserveIndex = deps.Health.index
	}
	runner, err := download.New(cfg)
	if err != nil {
		return nil, result, err
	}
	if target.Driver != nil {
		result = downloadWiringResult{InstanceID: target.Driver.InstanceID(), Kind: target.Driver.Kind(), SavePath: target.SavePath, Category: target.Category}
		result.Summary = fmt.Sprintf("BT executor ready: instance=%s category=%s downloaders=%d indexers=%d", result.InstanceID, result.Category, len(targets.instances), len(indexes))
		if !target.Driver.Capabilities().Submit {
			result.Summary = fmt.Sprintf("BT requires manual file handoff for %s", result.InstanceID)
		}
	} else if len(drives) == 0 {
		result.Kind = rules.SourceKindBT
		result.Summary = "BT can only continue jobs bound to an available downloader"
	} else {
		result.Kind = rules.SourceKindPan
	}
	result.PlanBlock = targets.planBlock(deps.Policy.DownloadConfig())
	if len(drives) > 0 {
		result.Summary = strings.TrimSpace(fmt.Sprintf("%s drives=%d", result.Summary, len(drives)))
	}
	if len(warnings) > 0 {
		result.Summary += ". " + strings.Join(warnings, ". ")
	}
	return runner, result, nil
}

func legacyBTPair(n int, site config.BTSource) (config.Indexer, config.Downloader, error) {
	id := strings.TrimSpace(site.Key)
	if id == "" {
		return config.Indexer{}, config.Downloader{}, fmt.Errorf("bt[%d] has no key. Verify the original instance before using it", n)
	}
	i := config.Indexer{ID: id, Driver: "prowlarr", URL: site.URL, APIKeyEnv: site.APIKeyEnv}
	if i.APIKeyEnv == "" {
		i.APIKeyEnv = defaultProwlarrKeyEnv
	}
	legacy := site.Downloader
	d := config.Downloader{ID: id, Driver: strings.ToLower(strings.TrimSpace(legacy.Kind)), URL: legacy.URL,
		UsernameEnv: legacy.UsernameEnv, PasswordEnv: legacy.PasswordEnv, SavePath: legacy.SavePath, Category: legacy.Category}
	if d.UsernameEnv == "" {
		d.UsernameEnv = defaultQBUserEnv
	}
	if d.PasswordEnv == "" {
		d.PasswordEnv = defaultQBPassEnv
	}
	return i, d, nil
}

func legacyBT(sites []config.BTSource, vault config.Credentials, timeout time.Duration, savePath, category string) (config.Services, error) {
	var catalog config.Services
	var reasons []string
	seen := map[string]bool{}
	for n, site := range sites {
		i, d, err := legacyBTPair(n, site)
		if err != nil {
			return catalog, err
		}
		if seen[d.ID] {
			return catalog, fmt.Errorf("bt[] repeats downloader id %q; reconcile the old instances first", d.ID)
		}
		seen[d.ID] = true
		d = (setup.DownloadOverrides{SavePath: savePath, Category: category}).Resolve(d)
		if d.Driver != "qbittorrent" {
			reasons = append(reasons, "bt[].downloader.kind must be qbittorrent")
			continue
		}
		if _, err := buildIndex(i, vault, timeout); err != nil {
			reasons = append(reasons, err.Error())
			continue
		}
		if _, err := buildDriver(d, vault, timeout); err != nil {
			reasons = append(reasons, err.Error())
			continue
		}
		if catalog.DefaultDownloaderID == "" {
			catalog.DefaultDownloaderID = d.ID
		}
		catalog.Indexers = append(catalog.Indexers, i)
		catalog.Downloaders = append(catalog.Downloaders, d)
	}
	if len(catalog.Downloaders) == 0 {
		return catalog, invalidArgument("downloads: no usable BT source: %s", strings.Join(reasons, ". "))
	}
	return catalog, catalog.Validate()
}

func buildIndex(i config.Indexer, vault config.Credentials, timeout time.Duration) (bt.Indexer, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	key, err := vault.Value(i.Scope(), i.Credential, "api_key", i.APIKeyEnv)
	if err != nil {
		return nil, err
	}
	if i.Driver == "torznab" {
		return bt.NewTorznab(bt.TorznabConfig{URL: i.URL, APIKey: key, Timeout: timeout})
	}
	if key == "" {
		return nil, fmt.Errorf("set %s or authorize Prowlarr", i.APIKeyEnv)
	}
	return bt.NewProwlarr(bt.ProwlarrConfig{URL: i.URL, APIKey: key, Timeout: timeout, IndexerIDs: i.IndexerIDs})
}

func buildDriver(d config.Downloader, vault config.Credentials, timeout time.Duration) (download.BTDownloader, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	user, err := vault.Value(d.Scope(), d.Credential, "username", d.UsernameEnv)
	if err != nil {
		return nil, err
	}
	pass, err := vault.Value(d.Scope(), d.Credential, "password", d.PasswordEnv)
	if err != nil {
		return nil, err
	}
	switch d.Driver {
	case "fnos":
		client, err := bt.NewFNOS(bt.FNOSConfig{Profile: d.ID, URL: d.URL, Timeout: timeout})
		if err != nil {
			return nil, err
		}
		return download.NewFNOSDownloader(d.ID, client)
	case "transmission":
		client, err := bt.NewTransmission(bt.TransmissionConfig{URL: d.URL, Username: user, Password: pass, Timeout: timeout})
		if err != nil {
			return nil, err
		}
		return download.NewTransmissionDownloader(d.ID, client)
	case "qbittorrent":
		if user == "" || pass == "" {
			return nil, errors.New("configure qBittorrent username and password")
		}
		qb, err := bt.NewQB(bt.QBConfig{URL: d.URL, Username: user, Password: pass, Timeout: timeout})
		if err != nil {
			return nil, err
		}
		return download.NewQBDownloader(d.ID, qb)
	default:
		return nil, fmt.Errorf("unsupported downloader %s", d.Driver)
	}
}
