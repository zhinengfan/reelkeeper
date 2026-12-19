package main

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// buildDownloadRunner assembles the real BT adapter and executor from the
// first usable bt[] entry. Secrets are read from the environment named by
// apikey_env/username_env/password_env and are never logged or persisted by
// this function (only the env var names appear in errors).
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
	if len(sources.BT) == 0 {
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

	var reasons []string
	for _, site := range sources.BT {
		runner, built, buildErr := buildRunnerFromSite(deps, site, mediaRoot, privateDir, stagingDir, lockDir, timeout)
		if buildErr == nil {
			return runner, built, nil
		}
		reasons = append(reasons, fmt.Sprintf("bt[%s]: %v", site.Key, buildErr))
	}
	return nil, result, invalidArgument("downloads: %s has %d BT sources, none usable: %s",
		sourcesPath, len(sources.BT), strings.Join(reasons, "; "))
}

func buildRunnerFromSite(deps downloadWiringDeps, site config.BTSource, mediaRoot, privateDir, stagingDir, lockDir string, timeout time.Duration) (*download.Runner, downloadWiringResult, error) {
	var built downloadWiringResult
	label := site.Key
	if label == "" {
		label = "(unnamed)"
	}

	apiKeyEnv := strings.TrimSpace(site.APIKeyEnv)
	if apiKeyEnv == "" {
		apiKeyEnv = defaultProwlarrKeyEnv
	}
	apiKey := os.Getenv(apiKeyEnv)
	if apiKey == "" {
		return nil, built, fmt.Errorf("set %s to the Prowlarr API key", apiKeyEnv)
	}
	if strings.TrimSpace(site.URL) == "" {
		return nil, built, errors.New("missing bt[].url")
	}
	prowlarr, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: site.URL, APIKey: apiKey, Timeout: timeout})
	if err != nil {
		return nil, built, fmt.Errorf("Prowlarr client: %w", err)
	}

	kind := strings.ToLower(strings.TrimSpace(site.Downloader.Kind))
	if kind == "" {
		return nil, built, fmt.Errorf("%s: set bt[].downloader.kind to qbittorrent", label)
	}
	if kind != "qbittorrent" {
		return nil, built, fmt.Errorf("%s: unsupported downloader %q (expected qbittorrent)", label, site.Downloader.Kind)
	}
	if strings.TrimSpace(site.Downloader.URL) == "" {
		return nil, built, fmt.Errorf("%s: missing bt[].downloader.url", label)
	}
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
	if username == "" || password == "" {
		return nil, built, fmt.Errorf("%s: set both %s and %s even if qBittorrent allows anonymous access", label, userEnv, passEnv)
	}
	qb, err := bt.NewQB(bt.QBConfig{
		URL:      site.Downloader.URL,
		Username: username,
		Password: password,
		Timeout:  timeout,
	})
	if err != nil {
		return nil, built, fmt.Errorf("%s: qBittorrent client: %w", label, err)
	}

	savePath := effectiveSavePath(site, deps.SavePath)
	if savePath == "" || !filepath.IsAbs(savePath) {
		return nil, built, fmt.Errorf("%s: bt[].downloader.save_path or --download-save-path must be absolute", label)
	}
	category := effectiveCategory(site, deps.Category)
	if category == "" {
		return nil, built, fmt.Errorf("%s: set bt[].downloader.category or --download-category for reconciliation", label)
	}
	adapter, err := download.NewBTAdapter(download.BTAdapterConfig{
		Prowlarr: prowlarr, QB: qb, InstanceID: btInstanceID(site),
	})
	if err != nil {
		return nil, built, fmt.Errorf("%s: BT adapter: %w", label, err)
	}

	runner, err := download.New(download.Config{
		Policy:            deps.Policy,
		Store:             deps.Store,
		Adapter:           adapter,
		MediaRoot:         mediaRoot,
		PrivateDir:        privateDir,
		StagingDir:        stagingDir,
		LockDir:           lockDir,
		SavePath:          savePath,
		Category:          category,
		AdapterKind:       adapter.Kind(),
		AdapterInstanceID: adapter.InstanceID(),
		FFprobePath:       "ffprobe",
		FFMpegPath:        "ffmpeg",
		Logger:            rklog.Default(),
	})
	if err != nil {
		return nil, built, fmt.Errorf("%s: download.New: %w", label, err)
	}
	built = downloadWiringResult{InstanceID: adapter.InstanceID(), Kind: adapter.Kind(), SavePath: savePath, Category: category}
	built.Summary = fmt.Sprintf("BT executor ready: source=%s instance=%s kind=bt save_path=%s category=%s media_root=%s private=%s",
		site.Key, built.InstanceID, savePath, category, mediaRoot, privateDir)
	return runner, built, nil
}

func btInstanceID(site config.BTSource) string {
	if key := strings.TrimSpace(site.Key); key != "" {
		return key
	}
	return "bt"
}

func effectiveSavePath(site config.BTSource, override string) string {
	if value := strings.TrimSpace(override); value != "" {
		return filepath.Clean(value)
	}
	if value := strings.TrimSpace(site.Downloader.SavePath); value != "" {
		return filepath.Clean(value)
	}
	return ""
}

func effectiveCategory(site config.BTSource, override string) string {
	if value := strings.TrimSpace(override); value != "" {
		return value
	}
	return strings.TrimSpace(site.Downloader.Category)
}
