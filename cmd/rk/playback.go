package main

// Shared registry access for playback and its event worker.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// playbackStoreOpen opens the registry database for the shared playback handle.
//
// It is a variable so tests can inject a blocking opener: store.Open ignores
// contexts, and a WAL wait can take tens of seconds. That blocking
// work must not be able to stall serve shutdown, which is why the handle below
// never holds its mutex across it.
var playbackStoreOpen = store.Open

// playbackRegistry is the lazy, shared registry handle used by /hls?tmdb= and
// by the serve event worker.
//
// Lifecycle rules:
//   - the blocking store.Open runs without p.mu, so Close never waits for a
//     database lock;
//   - concurrent callers single-flight on one open instead of each opening a
//     store;
//   - Close sets closing; an open that finishes afterwards is closed instead of
//     published, and a later open returns an error without opening again.
type playbackRegistry struct {
	path string

	mu      sync.Mutex
	st      *store.Store
	opening *playbackOpen
	closing bool
}

// newPlaybackRegistry returns a handle for the registry at path.
func newPlaybackRegistry(path string) *playbackRegistry {
	return &playbackRegistry{path: path}
}

type playbackOpen struct {
	done chan struct{}
	err  error
}

// open waits for the shared registry within the caller's budget.
func (p *playbackRegistry) open(ctx context.Context) (*store.Store, error) {
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: registry %s handle is closed", play.ErrRegistryUnavailable, p.path)
	}
	if st := p.st; st != nil {
		p.mu.Unlock()
		return st, nil
	}
	pending := p.opening
	if pending == nil {
		pending = &playbackOpen{done: make(chan struct{})}
		p.opening = pending
		go p.finishOpen(pending)
	}
	p.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: open %s: %w", play.ErrRegistryUnavailable, p.path, ctx.Err())
	case <-pending.done:
		if pending.err != nil {
			return nil, pending.err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return nil, fmt.Errorf("%w: registry %s handle is closed", play.ErrRegistryUnavailable, p.path)
	}
	return p.st, nil
}

func (p *playbackRegistry) finishOpen(pending *playbackOpen) {
	st, err := p.openStore()
	p.mu.Lock()
	p.opening = nil
	if p.closing {
		p.mu.Unlock()
		if st != nil {
			_ = st.Close()
		}
		pending.err = fmt.Errorf("%w: registry %s handle closed while opening", play.ErrRegistryUnavailable, p.path)
		close(pending.done)
		return
	}
	if err != nil {
		pending.err = fmt.Errorf("%w: open %s: %v", play.ErrRegistryUnavailable, p.path, err)
	} else {
		p.st = st
	}
	p.mu.Unlock()
	close(pending.done)
}

// openStore performs the blocking part: existence check + store.Open.
func (p *playbackRegistry) openStore() (*store.Store, error) {
	if _, statErr := os.Stat(p.path); statErr != nil {
		return nil, fmt.Errorf("registry %s is not available: %w", p.path, statErr)
	}
	return playbackStoreOpen(p.path)
}

// LookupTitle resolves one work for internal/play.
func (p *playbackRegistry) LookupTitle(ctx context.Context, tmdbID int64) (*play.WorkRef, error) {
	st, err := p.open(ctx)
	if err != nil {
		return nil, err
	}
	title, err := st.GetTitle(ctx, tmdbID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: tmdb %d is not in the registry", play.ErrTitleNotFound, tmdbID)
		}
		return nil, fmt.Errorf("%w: %v", play.ErrRegistryUnavailable, err)
	}
	return workRefFromTitle(title), nil
}

// EpisodeAirDate implements play.EpisodeAirDateLookup: the persisted broadcast
// date of one episode. It deliberately only reads:
// `episode.air_date` is filled by the metadata refresh (`rk episode dates` and
// rk auto's refresh step), so a playback request never calls TMDB. "" means
// unknown and the locator reports date_unmapped instead of guessing.
func (p *playbackRegistry) EpisodeAirDate(ctx context.Context, tmdbID int64, season, episode int) (string, error) {
	st, err := p.open(ctx)
	if err != nil {
		// A registry that cannot be read is still the reason the date is unknown;
		// playback degrades to the behaviour (numbered lines only) rather than
		// failing every request twice.
		return "", err
	}
	return st.EpisodeAirDate(ctx, tmdbID, season, episode)
}

// workRefFromTitle maps the registry row onto the playback identity. A title
// with no Chinese name falls back to the English one; only when both are empty
// is there nothing to search for, which the handler reports as a lookup failure.
func workRefFromTitle(title *registry.Title) *play.WorkRef {
	ref := &play.WorkRef{TMDBID: title.TMDBID, MediaType: strings.TrimSpace(title.MediaType)}
	if title.NameZH != nil {
		ref.NameZH = strings.TrimSpace(*title.NameZH)
	}
	if title.NameEN != nil {
		ref.NameEN = strings.TrimSpace(*title.NameEN)
	}
	if title.Year != nil {
		ref.Year = *title.Year
	}
	if title.Origin != nil {
		ref.Origin = strings.TrimSpace(*title.Origin)
	}
	return ref
}

// AppendEvent implements play.EventSink. A write failure is returned, not
// swallowed: internal/play reports it in its log line.
func (p *playbackRegistry) AppendEvent(ctx context.Context, topic string, payload any) error {
	st, err := p.open(ctx)
	if err != nil {
		return err
	}
	return st.AppendEvent(ctx, topic, payload)
}

// Close releases the handle (serve shutdown).
//
// It does not wait for an in-flight open: that open runs without p.mu, sees
// closing when it finishes, and releases the late handle itself. After Close no
// caller can publish or reuse a handle (open returns an error immediately).
func (p *playbackRegistry) Close() error {
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return nil
	}
	p.closing = true
	st := p.st
	p.st = nil
	p.mu.Unlock()

	if st == nil {
		// An open may still be in flight; it will close its own late handle.
		return nil
	}
	return st.Close()
}
