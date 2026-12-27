package bt

import (
	"cmp"
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
)

type prowlarrIndexer struct {
	ID             int    `json:"id"`
	Enable         *bool  `json:"enable"`
	Protocol       string `json:"protocol"`
	SupportsSearch *bool  `json:"supportsSearch"`
}

type prowlarrStatus struct {
	IndexerID    int        `json:"indexerId"`
	DisabledTill *time.Time `json:"disabledTill"`
}

// Discovery must positively identify an enabled torrent indexer. A failed
// health check permits only those IDs and leaves a diagnostic in the receipt.
func (c *ProwlarrClient) discover(ctx context.Context) []sourceRun {
	var discovery sourceRun
	discovery.Stage = "indexers"
	release, err := acquireSearchSlot(ctx)
	if err != nil {
		discovery.skipBudget(err)
		return []sourceRun{discovery}
	}
	defer release()
	deadline, _ := ctx.Deadline()
	ctx, cancel := context.WithTimeout(ctx, min(3*time.Second, time.Until(deadline)/3))
	defer cancel()
	indexers, err := prowlarrList[prowlarrIndexer](ctx, c, "indexer")
	if err != nil {
		discovery.fail(err)
		return []sourceRun{discovery}
	}
	if len(indexers) == 0 {
		discovery.Status, discovery.Reason = SourceDisabled, "no_indexers"
		return []sourceRun{discovery}
	}
	runs := make([]sourceRun, 0, len(indexers))
	enabled := make(map[int]*sourceRun)
	slices.SortFunc(indexers, func(a, b prowlarrIndexer) int { return cmp.Compare(a.ID, b.ID) })
	for i, item := range indexers {
		if i > 0 && item.ID == indexers[i-1].ID {
			continue
		}
		runs = append(runs, sourceRun{})
		r := &runs[len(runs)-1]
		r.IndexerID, r.Stage = item.ID, "search"
		duplicate := i+1 < len(indexers) && item.ID == indexers[i+1].ID
		switch {
		case item.ID <= 0 || item.Enable == nil || duplicate:
			r.Stage = "indexers"
			r.fail(errIndexerResponse)
		case len(c.cfg.IndexerIDs) > 0 && !slices.Contains(c.cfg.IndexerIDs, item.ID):
			r.Status, r.Reason = SourceDisabled, "not_selected"
		case !*item.Enable:
			r.Status, r.Reason = SourceDisabled, "disabled"
		case item.Protocol != "" && !strings.EqualFold(item.Protocol, "torrent"),
			item.SupportsSearch != nil && !*item.SupportsSearch:
			r.Status, r.Reason = SourceDisabled, "unsupported_search"
		default:
			enabled[item.ID] = r
		}
	}
	if len(enabled) == 0 {
		return runs
	}
	statuses, err := prowlarrList[prowlarrStatus](ctx, c, "indexerstatus")
	for _, status := range statuses {
		if status.IndexerID <= 0 {
			err = errIndexerResponse
			continue
		}
		r := enabled[status.IndexerID]
		if r != nil && status.DisabledTill != nil && status.DisabledTill.After(time.Now()) {
			r.Status, r.Reason, r.RetryAt = SourceSkipped, "upstream_disabled", status.DisabledTill
			r.err = errSourceUnavailable
		}
	}
	if err != nil {
		discovery.Stage = "health"
		discovery.fail(err)
		runs = append(runs, discovery)
	}
	return runs
}

func prowlarrList[T any](ctx context.Context, c *ProwlarrClient, path string) ([]T, error) {
	data, err := indexerGET(ctx, c.hc, c.base.JoinPath("api/v1", path), "application/json", maxSearchBody)
	if err != nil {
		return nil, err
	}
	return decodeList[T](data)
}

type indexerHealth struct {
	mu     sync.Mutex
	nextID int
	waits  map[int]indexerWait
}

type indexerWait struct {
	until    time.Time
	failures int
}

func (h *indexerHealth) schedule(runs []sourceRun) []*sourceRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	var pending []*sourceRun
	active := make(map[int]indexerWait, len(h.waits))
	start := 0
	for i := range runs {
		r := &runs[i]
		if r.Status != "" {
			continue
		}
		wait, exists := h.waits[r.IndexerID]
		if exists {
			active[r.IndexerID] = wait
		}
		if time.Now().Before(wait.until) {
			r.Status, r.Reason, r.RetryAt = SourceSkipped, "cooldown", &wait.until
			r.err = errSourceUnavailable
			continue
		}
		if r.IndexerID == h.nextID {
			start = len(pending)
		}
		pending = append(pending, r)
	}
	if len(pending) > 0 || len(active) > 0 {
		h.waits = active
	}
	return append(pending[start:], pending[:start]...)
}

func (h *indexerHealth) record(pending []*sourceRun, stopErr error) {
	if len(pending) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID = 0
	for _, r := range pending {
		if r.Status == "" {
			if h.nextID == 0 {
				h.nextID = r.IndexerID
			}
			r.skipBudget(stopErr)
			continue
		}
		if r.err == nil {
			delete(h.waits, r.IndexerID)
			continue
		}
		if errors.Is(r.err, context.Canceled) {
			continue
		}
		wait := h.waits[r.IndexerID]
		delay := time.Minute << min(wait.failures, 9)
		wait.until = time.Now().Add(min(6*time.Hour, delay+rand.N(delay/10)))
		var httpErr *indexerHTTPError
		if errors.As(r.err, &httpErr) && httpErr.retryAt.After(wait.until) {
			wait.until = httpErr.retryAt
		}
		wait.failures++
		h.waits[r.IndexerID] = wait
		r.RetryAt = &wait.until
	}
}

// SearchWithStatus never issues a search without an explicit indexer ID.
func (c *ProwlarrClient) SearchWithStatus(ctx context.Context, queries []string, categories []int, observe func(string, int, error)) (SearchResult, error) {
	queries = normalizeQueries(queries)
	if len(queries) == 0 {
		return SearchResult{Status: SearchFailed}, ErrSearchFailed
	}
	ctx, cancel := WithSearchBudget(ctx)
	defer cancel()
	runs := c.discover(ctx)
	pending := c.health.schedule(runs)
	var wg sync.WaitGroup
launch:
	for _, r := range pending {
		select {
		case c.slots <- struct{}{}:
		case <-ctx.Done():
			break launch
		}
		release, err := acquireSearchSlot(ctx)
		if err != nil {
			<-c.slots
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-c.slots }()
			defer release()
			if ctx.Err() != nil {
				return
			}
			r.search(ctx, queries, func(ctx context.Context, q string) ([]Release, error) {
				return c.search(ctx, q, categories, r.IndexerID)
			})
		}()
	}
	wg.Wait()
	c.health.record(pending, ctx.Err())
	return searchResult(queries, runs, observe)
}
