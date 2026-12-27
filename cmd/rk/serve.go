package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// defaultDataDir is the fallback for native installs. Explicit --config and
// --sources paths take precedence.
const defaultDataDir = "/var/lib/reelkeeper"

// serveOptions holds the flags of "rk serve".
type serveOptions struct {
	panel   panelFlags
	addr    string
	sources string

	// autoInterval is the `rk auto` timer cadence. 0 disables the
	// timer entirely, which keeps the previous "HTTP only" behaviour.
	autoInterval     time.Duration
	autoExplicit     bool
	downloadExplicit bool
	// autoServeURL is the address written into strm by the auto timer. It must be
	// reachable from the player (the TV), NOT 127.0.0.1 — the default is only
	// correct when the player runs on the same host as rk.
	autoServeURL string
	// autoDiscover forces each timer round to pull a ranking list first. A
	// non-empty sources.yaml discover: section turns discovery on by itself, so a
	// deployment that configured the rows no longer needs this flag.
	autoDiscover bool
	// autoMediaRoot overrides fntv.media_root for materialization.
	autoMediaRoot string

	// downloadInterval is the separate download-executor cadence. 0 (default)
	// starts no goroutine, opens no BT clients and creates no jobs.
	downloadInterval time.Duration
	// downloadSavePath / downloadCategory override bt[].downloader values when
	// an operator must point the executor at a different qB label/directory.
	downloadSavePath string
	downloadCategory string
}

func newServeCmd(global *globalOptions) *cobra.Command {
	opts := &serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve playback and schedule automatic and download rounds",
		Long:  "Serve /health, /hls and /seg.ts over HTTP. Playback by TMDB ID requires registry.db or /hls returns 503.\nUse --auto-interval and --download-interval to schedule background work.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.autoExplicit = cmd.Flags().Changed("auto-interval")
			opts.downloadExplicit = cmd.Flags().Changed("download-interval")
			if opts.autoInterval < 0 || opts.downloadInterval < 0 {
				return invalidArgument("serve intervals cannot be negative")
			}
			return runServe(cmd.Context(), global, opts)
		},
	}

	opts.panel.bind(cmd)
	cmd.Flags().StringVar(&opts.addr, "addr", ":7570", "HTTP listen address")
	cmd.Flags().StringVar(&opts.sources, "sources", "",
		sourcesHelp)
	cmd.Flags().StringVar(&opts.autoServeURL, "serve-url", "", serveURLHelp)
	cmd.Flags().DurationVar(&opts.autoInterval, "auto-interval", defaultAutoInterval,
		"Time between auto rounds (0 disables)")
	cmd.Flags().BoolVar(&opts.autoDiscover, "auto-discover", false,
		"Pull lists before each round (enabled by default with discover in sources.yaml)")
	cmd.Flags().StringVar(&opts.autoMediaRoot, "media-root", "",
		"Absolute local media root for automatic writes (defaults to fntv.media_root)")
	cmd.Flags().DurationVar(&opts.downloadInterval, "download-interval", 0,
		"Override the saved execution interval (explicit 0 disables downloads)")
	cmd.Flags().StringVar(&opts.downloadSavePath, "download-save-path", "",
		"Override bt[].downloader.save_path with an absolute path visible to qBittorrent")
	cmd.Flags().StringVar(&opts.downloadCategory, "download-category", "",
		"Override bt[].downloader.category for reconciliation")
	return cmd
}

func runServe(ctx context.Context, global *globalOptions, opts *serveOptions) error {
	dir := resolveDataDir(global)
	if err := store.CheckDispatch(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("serve: create configuration directory: %w", err)
	}
	if err := rules.RecoverDocuments(ctx, dir); err != nil {
		return fmt.Errorf("serve: recover configuration: %w", err)
	}
	// Resolve titles lazily within each playback request budget.
	playbackStore := newPlaybackRegistry(filepath.Join(dir, "registry.db"))
	defer playbackStore.Close()

	// Playback failures use the same event stream + webhook subscribers as the
	// lifecycle. The sink opens the registry lazily, so `--auto-interval 0`
	// playback keeps working without one; endpoint observations are persisted
	// from a bounded background queue (see playback_events.go).
	playEvents := newPlaybackEvents(playbackStore, playbackHooksPath(dir), log.Default())
	defer playEvents.Close()
	if playEvents.WebhookSubscribers() > 0 {
		log.Printf("rk serve: loaded %d webhook subscriptions for play.failed and source.endpoint",
			playEvents.WebhookSubscribers())
	}
	// The observer only enqueues (see playback_events.go); stop it before the
	// sink drains so no new observation races the queue close.
	stopHealthObserver := playEvents.StartHealthObserver()
	defer stopHealthObserver()

	saves := newSaveController(global, opts)
	rt := &serveRuntime{saves: saves, store: playbackStore, events: playEvents}
	if current, err := rules.ReadSnapshot(dir); err == nil {
		rt.initialRevision = current.Revision()
	}
	initial, err := rt.prepare()
	if err != nil {
		return err
	}
	rt.initial = initial
	rt.active.Store(initial)
	saves.runtime = rt

	shutdownCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	downloadDone := saves.start(shutdownCtx)
	snapshotDone := startSnapshotLoop(shutdownCtx, dir)
	defer func() {
		stop()
		waitDownloadLoop(downloadDone, 5*time.Second)
		waitAutoLoop(snapshotDone, 5*time.Second)
	}()
	service, err := startPanel(saves)
	if err != nil {
		log.Printf("rk serve: local setup and agent control unavailable: %v", err)
	} else {
		defer service.Close()
	}
	httpServer := &http.Server{
		Addr:              opts.addr,
		Handler:           rt,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("rk serve: listening on %s (%d CMS sites)", opts.addr, initial.sites)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("serve on %s: %w", opts.addr, err)
		}
		return nil
	case <-shutdownCtx.Done():
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(timeoutCtx); err != nil {
			return fmt.Errorf("shutdown server: %w", err)
		}
		<-errCh
		return nil
	}
}

type serveGeneration struct {
	handler  http.Handler
	stack    *autoStack
	sites    int
	discover bool
}

type serveRuntime struct {
	saves           *saveController
	store           *playbackRegistry
	events          *playbackEvents
	initial         *serveGeneration
	initialRevision string
	active          atomic.Pointer[serveGeneration]
}

func (rt *serveRuntime) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	rt.active.Load().handler.ServeHTTP(w, req)
}

func (rt *serveRuntime) prepare() (*serveGeneration, error) {
	saves := rt.saves
	global, opts := saves.global, saves.opts
	newInstall := false
	sites, siteList, playbackRules, err := loadPlaybackSetup(global, opts)
	if err != nil {
		if !missingInitialSources(global, opts) {
			return nil, err
		}
		newInstall = true
		playbackRules = config.PlaybackRules{}.WithDefaults()
	}
	serveURL := resolveServeURL(opts.autoServeURL, playbackRules)
	if serveURL.Source == "--serve-url" {
		log.Print("warn: --serve-url applies only to this process. Set playback.serve_url in sources.yaml or RK_SERVE_URL for other processes.")
	}
	if len(sites) == 0 {
		fmt.Fprintln(os.Stderr,
			"warn: no enabled CMS sites in sources.yaml. "+
				"No sites available for /hls or /seg.ts")
	}

	// A rules load error blocks selection and leaves the listener available.
	selectionRules, selectionErr := config.LoadSelectionForOrDefault(resolveDataDir(global), selector.KindCMS)
	if selectionErr != nil {
		log.Printf("warn: cannot load selection.cms.yaml. /hls?tmdb= returns 503 (selection_rules_invalid). "+
			"/seg.ts and auto rounds remain available: %v", selectionErr)
		selectionRules = nil
	}

	playServer := play.NewServer(func(site string) (cms.Config, bool) {
		cfg, ok := sites[site]
		return cfg, ok
	})
	playServer.Sites = siteList
	playServer.LookupTitle = rt.store.LookupTitle
	// The stable entry's persisted broadcast date (registry read only).
	playServer.EpisodeAirDate = rt.store.EpisodeAirDate
	// One bounded async sink for play.failed on both entries (SQLite event
	// plus webhook), so a request never waits on a slow registry/webhook write.
	playServer.Events = rt.events
	playServer.Selection = selectionRules
	playServer.SelectionError = selectionErr
	playServer.Playback = playbackRules
	log.Printf("rk serve: playback policy: budget=%s cms_concurrency=%d media_concurrency=%d max_candidates=%d sample=%dKiB cache_ttl=%s failure_ttl=%s",
		playbackRules.Budget, playbackRules.CMSConcurrency, playbackRules.MediaConcurrency,
		playbackRules.MaxCandidates, playbackRules.SampleBytes/1024,
		playbackRules.EffectiveCacheTTL(), playbackRules.EffectiveFailureTTL())

	var stack *autoStack
	var autoDegraded string
	if opts.autoInterval > 0 && !newInstall {
		if rejection := serveURL.rejection("serve"); rejection != "" {
			log.Printf("warn: %s. Auto rounds cannot write episodes.", rejection)
		}
		stack, err = newAutoStack(global, autoBuildOptions{
			sourcesPath:      opts.sources,
			mediaRoot:        opts.autoMediaRoot,
			resolvedServeURL: serveURL,
			// The timer runs the same favorites-first catch-up as `rk auto`,
			// with the shared default budget (no separate flag to keep the timer
			// and the CLI on one number).
			maintainLimit: defaultMaintainLimit,
			reports:       &saves.reports,
			timeout:       autoSourceTimeout,
			warnf:         func(format string, args ...any) { log.Printf("warn: "+format, args...) },
			infof:         func(format string, args ...any) { log.Printf("rk serve: "+format, args...) },
		})
		if err != nil {
			// Distinguish "the registry itself is unusable" (degrade) from every
			// other wiring failure (fatal, as before). The probe opens the same
			// database the timer just failed on; if it opens now, the failure was
			// rules.yaml or another component and the previous behaviour stays.
			if openErr := probeRegistryOpen(global); openErr != nil {
				stack = nil
				autoDegraded = healthDegradationReason(openErr)
				log.Printf("warn: auto rounds disabled. Cannot open registry: %v", openErr)
				log.Printf("rk serve: /health available. /hls returns 503 while the registry is unavailable." +
					"hint: restart with a compatible registry to resume auto rounds")
			} else {
				return nil, fmt.Errorf("serve: start auto/download timer: %w", err)
			}
		}
	}
	gen := &serveGeneration{handler: playServer.Handler(), stack: stack, sites: len(sites)}
	if autoDegraded != "" {
		gen.handler = withHealthDegradation(gen.handler, autoDegraded)
	}
	if newInstall {
		log.Print("rk serve: run rk panel open in the local administrator terminal to configure this installation")
	} else if opts.autoInterval > 0 && stack == nil {
		log.Printf("rk serve: auto timer off (registry unavailable; HTTP listener still on)")
	} else if opts.autoInterval > 0 {
		stack.syncController = saves
		stack.librarySync = newRoundLibrarySync(resolveSourcesPath(global, opts.sources), func(format string, args ...any) {
			log.Printf("rk serve: "+format, args...)
		})
		// rows in sources.yaml mean the deployment wants automatic
		// discovery, so a production compose without --auto-discover is no longer
		// silently discovery-less. Without the section nothing changes: the flag is
		// the only switch, exactly as before.
		discoverEnabled := opts.autoDiscover || stack.discoverConfigured()
		gen.discover = discoverEnabled
		log.Printf("rk serve: auto timer on, every %s (discover=%t)", opts.autoInterval, discoverEnabled)
		// Say *why* discovery is on: "the config asked for it" and "the operator
		// passed the flag" are very different signals during an incident.
		switch {
		case opts.autoDiscover && stack.discoverConfigured():
			log.Printf("rk serve: discovery enabled by --auto-discover and sources.yaml")
		case opts.autoDiscover:
			log.Printf("rk serve: discovery enabled by --auto-discover")
		case stack.discoverConfigured():
			log.Printf("rk serve: discovery enabled by sources.yaml")
		default:
			log.Printf("rk serve: discovery disabled (no discover entries or --auto-discover)")
		}
		// show the real discovery list, so an operator can tell
		// from the log whether their region/class/tag configuration took effect.
		log.Printf("rk serve: discovery sources: %s", stack.discover.Summary())
	} else {
		log.Printf("rk serve: auto timer off (--auto-interval 0)")
	}

	return gen, nil
}

func missingInitialSources(global *globalOptions, opts *serveOptions) bool {
	path := resolveSourcesPath(global, opts.sources)
	if opts.sources != "" || path != filepath.Join(resolveDataDir(global), rules.SourcesFile) {
		return false
	}
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

func (rt *serveRuntime) releaseInitial() {
	if rt.initial != nil {
		rt.initial.stack.Close()
		rt.initial = nil
	}
}

func (rt *serveRuntime) activate(ctx context.Context, revision string) (func(), error) {
	if rt.initial != nil && rt.initialRevision != revision {
		rt.releaseInitial()
	}
	gen := rt.initial
	rt.initial = nil
	if gen == nil {
		var err error
		gen, err = rt.prepare()
		if err != nil {
			if ctx.Err() == nil {
				// Never use removed credentials for new playback requests after a failed reload.
				unavailable := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "configuration unavailable", http.StatusServiceUnavailable)
				})
				rt.active.Store(&serveGeneration{handler: withHealthDegradation(unavailable, "configuration_reload_failed")})
			}
			return nil, err
		}
	}
	if ctx.Err() != nil {
		gen.stack.Close()
		return nil, ctx.Err()
	}
	rt.active.Store(gen)
	done := startAutoLoop(ctx, gen.stack, rt.saves.opts.autoInterval, pipeline.Options{
		Discover: gen.discover, MatchLimit: 20, AdvanceLimit: 50,
	})
	return func() {
		if done != nil {
			<-done
		}
		gen.stack.Close()
	}, nil
}

// probeRegistryOpen answers the one question that decides between degradation
// and a fatal exit: is registry.db itself unusable right now? It opens and
// closes the same database the automation timer just failed on.
//
// A true result means "keep serving playback, stop the timer": a
// registry that cannot be opened is an automation problem, not a playback one.
// A nil result means the failure was some other wiring (rules.yaml, selection
// rules, …) and the previous fatal behaviour stays.
func probeRegistryOpen(global *globalOptions) error {
	path := filepath.Join(resolveDataDir(global), "registry.db")
	st, err := store.Open(path)
	if err != nil {
		return err
	}
	if err := st.Close(); err != nil {
		return fmt.Errorf("close registry probe: %w", err)
	}
	return nil
}

// healthDegradationReason turns an error into one line safe for an HTTP body:
// whitespace collapsed (a wrapped SQLite error carries newlines) and bounded so
// one bad migration cannot produce a megabyte /health response.
func healthDegradationReason(err error) string {
	reason := strings.Join(strings.Fields(err.Error()), " ")
	const maxRunes = 300
	runes := []rune(reason)
	if len(runes) > maxRunes {
		reason = string(runes[:maxRunes]) + "…"
	}
	return reason
}

// withHealthDegradation appends the degraded automation state to /health.
//
// It is a wrapper rather than a change in internal/play on purpose: the
// playback endpoints and their exact bytes are the deployment contract, and the
// task's write boundary does not include internal/play. The normal path is not
// wrapped at all, so /health keeps answering the literal "ok" it always did
// (Content-Length: 2). Only a degraded startup produces:
//
//	ok
//	auto: degraded: <reason>
//
// Status stays 200 so a Docker healthcheck does not mark the container
// unhealthy over an automation problem. Every other path is passed through
// untouched. GET and HEAD answer here; other methods fall through to the
// playback handler's own 405.
func withHealthDegradation(next http.Handler, reason string) http.Handler {
	body := "ok\nauto: degraded: " + reason
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		// Mirror internal/play.withCORS: this wrapper answers /health itself, so
		// it must not drop the headers a browser player expects.
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "*")
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, body)
		}
	})
}

// startAutoLoop runs one `rk auto` round every interval until ctx ends.
//
// A time.Ticker is used on purpose: a single fixed cadence does not justify a
// cron library. The first round happens after one
// interval, not immediately, so a restart loop cannot hammer the sources.
// An interval <= 0 returns a nil channel and starts no goroutine.
func startAutoLoop(ctx context.Context, stack *autoStack, interval time.Duration, opts pipeline.Options) <-chan struct{} {
	if interval <= 0 || stack == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runAutoRound(ctx, stack, opts)
			}
		}
	}()
	return done
}

// waitDownloadLoop is the executor twin of waitAutoLoop. It keeps shutdown
// bounded so a stuck qB request cannot hold the process forever.
func waitDownloadLoop(done <-chan struct{}, timeout time.Duration) {
	if done == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Printf("rk serve: download round still running after %s; shutting down anyway", timeout)
	}
}

// runAutoRound runs one round and logs its summary. A round error never stops
// the timer: the next tick simply tries again.
func runAutoRound(ctx context.Context, stack *autoStack, opts pipeline.Options) {
	// refresh 飞牛 favorites/progress before the pipeline, so the
	// routing rules ("download only what is favorited") and the lifecycle edge
	// "watched → Watching" see this round's user_state instead of whatever the
	// last manual `rk library sync` left behind. The sync never returns an error:
	// a missing token, an unreachable host or an expired token is logged and the
	// round below runs exactly as it would have without this step.
	if stack.syncController == nil || !stack.syncController.snapshot().Configured {
		stack.librarySync.run(ctx, stack)
	}

	report, err := stack.Run(ctx, opts)
	if ctx.Err() == nil {
		stack.syncController.recordMaintenance(report, err)
	}
	if err != nil {
		log.Printf("rk serve: auto round failed: %v", err)
		return
	}
	if len(report.ErrorMessages) > 0 {
		for _, message := range report.ErrorMessages {
			log.Printf("rk serve: auto: %s", message)
		}
	}
	log.Printf("rk serve: auto round done in %dms: discovered=%d matched=%d sourced=%d materialized=%d available=%d failed=%d skipped=%d deferred=%d visited=%d",
		report.DurationMS, report.Discovered, report.Matched, report.Sourced,
		report.Materialized, report.Available, report.Failed, report.Skipped,
		report.Deferred, report.Visited)
	if maintain := report.Maintain; maintain != nil {
		log.Printf("rk serve: favorites first limit=%d favorites=%d others=%d deferred=%d filled=%d already=%d no_source=%d needs_repair=%d failed=%d",
			maintain.Limit, maintain.Favorites, maintain.Others, maintain.Deferred,
			maintain.Filled, maintain.AlreadyComplete, maintain.NoSource,
			maintain.NeedsRepair, maintain.Failed)
	}
}

// roundLibrarySyncTimeout bounds one 飞牛 request during a round. It matches the
// `rk library sync --timeout` default: the sync is two or three small requests,
// so a slow 飞牛 must not hold the timer far past a minute.
const roundLibrarySyncTimeout = 20 * time.Second

// roundLibrarySync is the 飞牛 favorites/progress sync that runs at the head of
// every `rk serve` round. It exists because SyncLibrary used to
// have exactly one caller — the manual `rk library sync` — so the user_state
// table stayed empty unless someone typed the command, which left favorited
// always false and watched_to always null.
//
// Everything that cannot change without a restart (switch, token, address) is
// resolved once, exactly like the rest of `rk serve`'s startup: the site table,
// the media root and the discovery plan.
type roundLibrarySync struct {
	// enabled is sources.yaml fntv.sync_user_state (default true).
	// false = the timer makes no request and prints no per-round line.
	enabled bool
	// skipReason is non-empty when the switch is on but this process cannot sync
	// (no FNTV_TOKEN, no address). The round logs it: a user_state table that is
	// silently never refreshed is the bug this wiring removes.
	skipReason string
	client     *lifecycle.FeiniuClient
	logf       func(format string, args ...any)
}

// newRoundLibrarySync resolves the switch, the token and the address once.
// sourcesPath is the document this process serves from (--sources wins), not
// the global --config one: serving a site table from one file and a sync
// address from another would be two answers to one question.
func newRoundLibrarySync(sourcesPath string, logf func(string, ...any)) *roundLibrarySync {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	sync := &roundLibrarySync{enabled: config.DefaultSyncUserState, logf: logf}

	doc, err := config.LoadSources(sourcesPath)
	if err != nil {
		// loadPlaySites already refused an unreadable document at startup, so this
		// branch is unreachable in practice. Keep the default (on) and let the
		// token / address checks below produce the skip reason.
		doc = &config.Sources{}
	}
	sync.enabled = doc.SyncUserStateEnabled()
	if !sync.enabled {
		return sync
	}

	base := fntv.BaseFromEnv()
	if base == "" {
		base = strings.TrimSpace(doc.FNTv.Base)
	}
	settings, err := fntvSettings(filepath.Dir(sourcesPath), doc, base)
	if err != nil {
		sync.skipReason = err.Error()
		return sync
	}
	if settings.Token == "" {
		sync.skipReason = "FNTV_TOKEN missing"
		return sync
	}
	if base == "" {
		sync.skipReason = fmt.Sprintf("%s has no fntv.base and FNTV_BASE is unset", sourcesPath)
		return sync
	}
	sync.client = lifecycle.NewFeiniuClient(lifecycle.FeiniuConfig{
		BaseURL: base,
		Token:   settings.Token,
		Signing: settings.Signing,
		Timeout: roundLibrarySyncTimeout,
	})
	if err := sync.client.SigningError(); err != nil {
		sync.skipReason = err.Error()
	}
	return sync
}

func (s *roundLibrarySync) run(ctx context.Context, stack *autoStack) (int, string) {
	if s == nil || !s.enabled || stack == nil || stack.engine == nil {
		return 0, "sync_disabled"
	}
	if s.skipReason != "" {
		s.logf("sync skipped: %s (FNTV still detects new files via inotify)", s.skipReason)
		return 0, "sync_not_configured"
	}

	// Snapshot before the sync: SyncResult carries only a count of the
	// Available→Watching moves, and the log has to name the shows.
	before := watchingTitles(ctx, stack.store)
	result, err := lifecycle.SyncLibrary(ctx, stack.engine, s.client)
	if result != nil {
		for _, message := range result.Warnings {
			s.logf("warn: sync: %s", message)
		}
		for _, note := range result.Notes {
			s.logf("sync: %s", note)
		}
	}
	if err != nil {
		// 飞牛 is down / the token expired / an endpoint broke. The next tick
		// tries again and this round's discovery, matching and sourcing are
		// untouched: user_state is an input, not a precondition.
		s.logf("warn: sync failed, continuing: %v", err)
		return 0, "sync_failed"
	}
	if result == nil {
		s.logf("warn: sync returned no result, continuing")
		return 0, "sync_no_result"
	}

	// favorited is the whole user_state table, not just this round's records:
	// it is the number the routing rules will see ("收藏才下载").
	if counts, countErr := lifecycle.CountUserStates(ctx, stack.engine); countErr != nil {
		s.logf("sync: records=%d watching=%d user_states=%d skipped=%d warnings=%d reachable=%t (user_state count failed: %v)",
			result.Records, result.Watching, result.UserStates, result.Skipped,
			len(result.Warnings), result.FeiniuReachable, countErr)
	} else {
		s.logf("sync: records=%d favorited=%d watching=%d user_states=%d skipped=%d warnings=%d reachable=%t",
			result.Records, counts.Favorited, result.Watching, result.UserStates,
			result.Skipped, len(result.Warnings), result.FeiniuReachable)
	}
	if names := newWatchingNames(before, watchingTitles(ctx, stack.store)); len(names) > 0 {
		s.logf("sync: now Watching: %s", strings.Join(names, ", "))
	}
	if result.Favorites != nil && result.Favorites.Reason != "" {
		return result.UserStates, result.Favorites.Reason
	}
	return result.UserStates, ""
}

// watchingTitles snapshots the titles currently in Watching, keyed by TMDB id.
// Names come from the title row; an unnamed title falls back to its id.
func watchingTitles(ctx context.Context, st *store.Store) map[int64]string {
	titles := make(map[int64]string)
	if st == nil {
		return titles
	}
	rows, err := st.ListTitlesByState(ctx, registry.StateWatching, 0)
	if err != nil {
		// A failed snapshot must not turn a successful sync into a failure; the
		// count in the summary line still tells the operator what moved.
		return titles
	}
	for i := range rows {
		titles[rows[i].TMDBID] = autoDisplayName(&rows[i])
	}
	return titles
}

// newWatchingNames lists the titles that appeared between two snapshots.
// Sorted so two identical rounds print identical lines (useful when grepping a
// long serve log).
func newWatchingNames(before, after map[int64]string) []string {
	names := make([]string, 0, len(after))
	for tmdbID, name := range after {
		if _, seen := before[tmdbID]; seen {
			continue
		}
		if strings.TrimSpace(name) == "" {
			name = "tmdb=" + strconv.FormatInt(tmdbID, 10)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// waitAutoLoop waits for the loop to exit, but never longer than timeout: a
// round stuck inside an HTTP probe must not hold shutdown forever.
func waitAutoLoop(done <-chan struct{}, timeout time.Duration) {
	if done == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Printf("rk serve: auto round still running after %s; shutting down anyway", timeout)
	}
}

// loadPlaySites builds the site -> CMS config table used by the playback
// endpoints. The table comes from sources.yaml via config.LoadSources; the old
// "--site key=referer" stopgap is gone.
func loadPlaySites(global *globalOptions, opts *serveOptions) (map[string]cms.Config, error) {
	sites, _, _, err := loadPlaybackSetup(global, opts)
	return sites, err
}

// loadPlaybackSetup returns the site table in both shapes the playback
// endpoints need:
//
//   - byKey for the /seg.ts proxy;
//   - a stable-order list for the stable entry, which searches every
//     enabled site and must not depend on map iteration order;
//
// plus the effective `playback:` policy from the same document, so one file
// answers "which sites" and "how to talk to them".
func loadPlaybackSetup(global *globalOptions, opts *serveOptions) (map[string]cms.Config, []cms.Config, config.PlaybackRules, error) {
	path := resolveSourcesPath(global, opts.sources)
	sources, err := config.LoadSources(path)
	if err != nil {
		return nil, nil, config.PlaybackRules{}, invalidArgument("load sources %q: %w (use --sources or --config)", path, err)
	}

	sites := make(map[string]cms.Config, len(sources.CMS))
	list := make([]cms.Config, 0, len(sources.CMS))
	for _, site := range sources.CMS {
		if !site.Alive {
			continue
		}
		cfg := cmsConfigFromSite(site)
		if len(cfg.Endpoints) == 0 {
			continue
		}
		sites[site.Key] = cfg
		list = append(list, cfg)
	}
	return sites, list, sources.PlaybackSettings(), nil
}

// resolveSourcesPath picks the sources.yaml path for commands that need a site
// table. Precedence: the command's --sources, then the global --config (a
// directory or a YAML file, defaulting to RK_CONFIG), then the native data directory.
func resolveSourcesPath(global *globalOptions, explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return filepath.Clean(explicit)
	}
	if global != nil && strings.TrimSpace(global.config) != "" {
		return configFileIn(global.config, "sources.yaml")
	}
	return filepath.Join(defaultDataDir, "sources.yaml")
}

// configFileIn treats path as a directory when it exists as one or has no YAML
// extension, and as the config file itself otherwise. The global --config flag
// is documented as accepting either form.
func configFileIn(path, name string) string {
	cleaned := filepath.Clean(path)
	if info, err := os.Stat(cleaned); err == nil && info.IsDir() {
		return filepath.Join(cleaned, name)
	}
	switch strings.ToLower(filepath.Ext(cleaned)) {
	case ".yaml", ".yml":
		return cleaned
	default:
		return filepath.Join(cleaned, name)
	}
}
