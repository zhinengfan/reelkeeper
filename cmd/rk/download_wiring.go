package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// downloadOps is the executor seam used by every command and by the auto
// stack. *download.Runner satisfies it; tests inject a counting fake so no
// Prowlarr/qB request ever leaves the process.
type downloadOps interface {
	RunDue(context.Context, int) (download.RunReport, error)
	Recover(context.Context) (download.RecoveryReport, error)
	Cancel(context.Context, int64, int64) (registry.DownloadJob, error)
	PlanTitle(context.Context, time.Time, int64) (download.PlanReport, error)
}

// errNoBTSource is the one "degrade" case: sources.yaml carries no bt[] entry
// at all. Callers keep the channel-unsupported behaviour. A bt[]
// entry that exists but is unusable is a *different* error and is loud.
var errNoBTSource = errors.New("no bt[] source configured")

// downloadWiringDeps are the already-open collaborators the wiring needs.
// The registry handle and rules document are owned by the caller so a stack
// never opens a second connection to the same database.
type downloadWiringDeps struct {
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
	InstanceID string
	Kind       string
	SavePath   string
	Category   string
	Summary    string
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
	if len(sources.BT) == 0 && len(sources.Downloaders) == 0 {
		return nil, result, errNoBTSource
	}

	mediaRoot := strings.TrimSpace(deps.MediaRoot)
	if mediaRoot == "" {
		mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
	}
	if mediaRoot == "" || !filepath.IsAbs(mediaRoot) {
		return nil, result, errors.New("download wiring: media root must be an absolute path (--media-root or fntv.media_root)")
	}
	mediaRoot = filepath.Clean(mediaRoot)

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
	catalog := sources.Services
	legacy := len(sources.BT) > 0
	if legacy {
		if len(catalog.Downloaders) > 0 || len(catalog.Indexers) > 0 {
			return nil, result, errors.New("download wiring: migrate bt[] before adding separate downloaders and indexers")
		}
		catalog, err = legacyBT(sources.BT, vault, timeout, deps.SavePath, deps.Category)
		if err != nil {
			return nil, result, err
		}
	}
	if err := catalog.Validate(); err != nil {
		return nil, result, err
	}
	var indexes download.Indexers
	var warnings []string
	for _, i := range catalog.Indexers {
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
	instances := map[string]download.Instance{}
	for _, d := range catalog.Downloaders {
		if deps.SavePath != "" {
			d.SavePath = filepath.Clean(deps.SavePath)
		}
		if deps.Category != "" {
			d.Category = strings.TrimSpace(deps.Category)
		}
		driver, err := buildDriver(d, vault, timeout)
		if err != nil {
			if d.ID == catalog.DefaultDownloaderID {
				return nil, result, fmt.Errorf("downloader %s: %w", d.ID, err)
			}
			warnings = append(warnings, fmt.Sprintf("downloader %s unavailable", d.ID))
			continue
		}
		instances[d.ID] = download.Instance{Driver: driver, SavePath: d.SavePath, Category: d.Category, Identity: d.Identity()}
	}
	target, ok := instances[catalog.DefaultDownloaderID]
	if !ok {
		return nil, result, errNoBTSource
	}
	cfg := download.Config{
		Policy: deps.Policy, Store: deps.Store, Adapter: target.Driver,
		MediaRoot: mediaRoot, PrivateDir: privateDir, StagingDir: stagingDir, LockDir: lockDir,
		SavePath: target.SavePath, Category: target.Category, Instances: instances,
		LegacyDefault: legacy && len(catalog.Downloaders) == 1, FFprobePath: "ffprobe", FFMpegPath: "ffmpeg", Logger: rklog.Default(),
	}
	if len(indexes) > 0 {
		cfg.Indexer = indexes
	}
	runner, err := download.New(cfg)
	if err != nil {
		return nil, result, err
	}
	result = downloadWiringResult{InstanceID: target.Driver.InstanceID(), Kind: target.Driver.Kind(), SavePath: target.SavePath, Category: target.Category}
	result.Summary = fmt.Sprintf("BT executor ready: instance=%s category=%s downloaders=%d indexers=%d", result.InstanceID, result.Category, len(instances), len(indexes))
	if len(warnings) > 0 {
		result.Summary += ". " + strings.Join(warnings, ". ")
	}
	return runner, result, nil
}

func legacyBT(sites []config.BTSource, vault config.Credentials, timeout time.Duration, savePath, category string) (config.Services, error) {
	var catalog config.Services
	var reasons []string
	seen := map[string]bool{}
	for _, site := range sites {
		id := strings.TrimSpace(site.Key)
		if id == "" {
			id = "bt"
		}
		if seen[id] {
			return catalog, fmt.Errorf("bt[] repeats downloader id %q; reconcile the old instances first", id)
		}
		seen[id] = true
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
		if savePath != "" {
			d.SavePath = filepath.Clean(savePath)
		}
		if category != "" {
			d.Category = category
		}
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

func buildIndex(i config.Indexer, vault config.Credentials, timeout time.Duration) (download.ReleaseClient, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	key, err := vault.Value(i.Scope(), i.Credential, "api_key", i.APIKeyEnv)
	if err != nil {
		return nil, err
	}
	if i.Driver != "prowlarr" {
		return nil, errors.New("unsupported indexer")
	}
	if key == "" {
		return nil, fmt.Errorf("set %s or authorize Prowlarr", i.APIKeyEnv)
	}
	return bt.NewProwlarr(bt.ProwlarrConfig{URL: i.URL, APIKey: key, Timeout: timeout})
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
