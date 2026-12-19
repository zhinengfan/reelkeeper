package play

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

type startupTarget struct {
	work         WorkRef
	episode      cms.EpisodeTarget
	config       [sha256.Size]byte
	flights      *startupFlights
	failedProbes []failedCacheProbe
}

type startupFlights struct {
	search flightGroup[searchFlightKey, []cms.Item]
	detail flightGroup[detailFlightKey, *cms.Item]
	probe  flightGroup[probeFlightKey, lineMetrics]
}

type searchFlightKey struct {
	config        [sha256.Size]byte
	work          WorkRef
	target        cms.EpisodeTarget
	site, keyword string
}

type detailFlightKey struct {
	config   [sha256.Size]byte
	work     WorkRef
	target   cms.EpisodeTarget
	site     string
	source   cms.Endpoint
	endpoint cms.Endpoint
	vod      int64
}

type probeFlightKey struct {
	config   [sha256.Size]byte
	work     WorkRef
	target   cms.EpisodeTarget
	site     string
	endpoint cms.Endpoint
	vod      int64
	url      string
}

// Flights retain only work in progress. With no idle TTL, a later request
// always receives a new upstream response, even when the old URL was signed.
const maxStartupFlights = 64

type flightGroup[K comparable, V any] struct {
	mu     sync.Mutex
	active map[K]*flight[V]
}

type flight[V any] struct {
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	value   V
	err     error
}

// run bounds the work independently of any one player's deadline. The last
// waiter removes and cancels abandoned work. New callers cannot join it while
// the upstream operation unwinds.
func (g *flightGroup[K, V]) run(ctx context.Context, key K, limit time.Duration, fn func(context.Context) (V, error)) (value V, shared bool, err error) {
	value, shared, err, _ = g.runWithCancelState(ctx, key, limit, fn)
	return value, shared, err
}

// runWithCancelState also reports whether this waiter's departure canceled the
// shared upstream work. Callers use that fact for stop diagnostics without
// guessing from a key that another waiter may have just left.
func (g *flightGroup[K, V]) runWithCancelState(ctx context.Context, key K, limit time.Duration, fn func(context.Context) (V, error)) (value V, shared bool, err error, exclusiveCanceled bool) {
	if ctx.Err() != nil {
		return value, false, ctx.Err(), false
	}

	g.mu.Lock()
	call := g.active[key]
	if call != nil {
		deadline, bounded := call.ctx.Deadline()
		if call.ctx.Err() != nil || bounded && !time.Now().Before(deadline) {
			delete(g.active, key)
			call.cancel()
			call = nil
		}
	}
	switch {
	case call != nil:
		call.waiters++
		shared = true
	case len(g.active) >= maxStartupFlights:
		g.mu.Unlock()
		// Capacity fallback is exclusive to this caller. Run it detached from the
		// caller's cancellation so even a transport that ignores context cannot
		// prevent the caller from reporting its stop; cancel still releases
		// cooperative upstream work immediately.
		workCtx, cancel := bounded(context.WithoutCancel(ctx), limit)
		type fallbackResult struct {
			value V
			err   error
		}
		done := make(chan fallbackResult, 1)
		go func() {
			v, err := fn(workCtx)
			done <- fallbackResult{v, err}
		}()
		select {
		case <-ctx.Done():
			cancel()
			return value, false, ctx.Err(), true
		case result := <-done:
			cancel()
			if ctx.Err() != nil {
				return value, false, ctx.Err(), false
			}
			return result.value, false, result.err, false
		}
	default:
		workCtx, cancel := bounded(context.WithoutCancel(ctx), limit)
		call = &flight[V]{done: make(chan struct{}), ctx: workCtx, cancel: cancel, waiters: 1}
		if g.active == nil {
			g.active = make(map[K]*flight[V])
		}
		g.active[key] = call
		go func() {
			defer cancel()
			call.value, call.err = fn(workCtx)
			g.mu.Lock()
			if g.active[key] == call {
				delete(g.active, key)
			}
			close(call.done)
			g.mu.Unlock()
		}()
	}
	g.mu.Unlock()

	select {
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters == 0 && g.active[key] == call {
			delete(g.active, key)
			call.cancel()
			exclusiveCanceled = true
		}
		g.mu.Unlock()
		return value, shared, ctx.Err(), exclusiveCanceled
	case <-call.done:
		if ctx.Err() != nil {
			return value, shared, ctx.Err(), false
		}
		return call.value, shared, call.err, false
	}
}

func (s *Server) startupConfig() [sha256.Size]byte {
	sites := append([]cms.Config(nil), s.Sites...)
	sortSites(sites)
	data, _ := json.Marshal(struct {
		Sites            []cms.Config
		Playback         config.PlaybackRules
		Selection        *selector.Rules
		MaxPlaylistBytes int64
	}{sites, s.Playback, s.Selection, s.MaxPlaylistBytes})
	return sha256.Sum256(data)
}

func (s *Server) searchStartup(ctx context.Context, cfg cms.Config, target startupTarget, keyword string) ([]cms.Item, error) {
	search := func(ctx context.Context) ([]cms.Item, error) {
		return s.cmsClient(cfg).SearchTitles(ctx, keyword)
	}
	limit := s.playbackRules().SearchTimeout
	if target.flights == nil {
		searchCtx, cancel := bounded(ctx, limit)
		defer cancel()
		return search(searchCtx)
	}

	key := searchFlightKey{target.config, target.work, target.episode, cfg.Key, keyword}
	items, _, err := target.flights.search.run(ctx, key, limit, search)
	return items, err
}

func (s *Server) detailStartup(ctx context.Context, cfg cms.Config, target startupTarget, source candidateLine, endpoint cms.Endpoint) (*cms.Item, error) {
	detail := func(ctx context.Context) (*cms.Item, error) {
		client := s.cmsClient(cfg.ForEndpoint(endpoint))
		full := s.cmsClient(cfg)
		if !full.CanReplayID(source.Endpoint) || !full.CanReplayID(endpoint) {
			return nil, cms.ErrIDSpaceUnconfirmed
		}
		return client.DetailByID(ctx, source.VodID)
	}
	limit := s.playbackRules().SearchTimeout
	if target.flights == nil {
		detailCtx, cancel := bounded(ctx, limit)
		defer cancel()
		return detail(detailCtx)
	}

	key := detailFlightKey{target.config, target.work, target.episode, cfg.Key, source.Endpoint, endpoint, source.VodID}
	item, _, err := target.flights.detail.run(ctx, key, limit, detail)
	return item, err
}

func (s *Server) probeStartup(ctx context.Context, cfg cms.Config, target startupTarget, line candidateLine) (lineMetrics, bool) {
	if target.flights == nil {
		metrics := s.probeLine(ctx, cfg, line)
		return metrics, ctx.Err() != nil && metrics.FailureClass == failClassCanceled
	}

	// The cache check may already have tried this signed address on this click.
	// A refreshed address from the CMS should receive its own probe.
	for _, failed := range target.failedProbes {
		metrics := failed.metrics
		if metrics.Line.Site == line.Site && metrics.Line.Endpoint == line.Endpoint &&
			metrics.Line.VodID == line.VodID && metrics.Line.URL == line.URL {
			metrics.Line = line
			metrics.reusedCacheFailure = failed.failure
			return metrics, false
		}
	}

	key := probeFlightKey{target.config, target.work, target.episode, cfg.Key, line.Endpoint, line.VodID, line.URL}
	metrics, shared, err, exclusiveCanceled := target.flights.probe.runWithCancelState(ctx, key, s.playbackRules().Budget,
		func(ctx context.Context) (lineMetrics, error) { return s.probeLine(ctx, cfg, line), nil })
	if err != nil {
		return lineMetrics{Line: line, FailureStage: failStageProbe, FailureClass: classifyProbeFailure(ctx, err, 0), FailureDetail: err.Error()}, exclusiveCanceled
	}
	metrics.Line = line
	metrics.SharedSample = shared
	return metrics, exclusiveCanceled
}
