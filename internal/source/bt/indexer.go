package bt

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Share one SearchBudget deadline between all indexers and manifest downloads.
const (
	SearchBudget    = 20 * time.Second
	sourceTimeout   = 6 * time.Second
	manifestReserve = 5 * time.Second
	maxSearchItems  = 1000
	maxSearchBody   = 8 << 20
	maxTorrentBytes = 16 << 20
)

type Indexer interface {
	SearchWithStatus(ctx context.Context, queries []string, categories []int, observe func(string, int, error)) (SearchResult, error)
	Download(ctx context.Context, downloadURL string) ([]byte, error)
}

type SearchStatus string

const (
	SearchOK        SearchStatus = "ok"
	SearchNoResults SearchStatus = "no_results"
	SearchPartial   SearchStatus = "partial"
	SearchFailed    SearchStatus = "search_failed"
	SourceDisabled  SearchStatus = "disabled"
	SourceSkipped   SearchStatus = "skipped"
)

// Only the receipt is serializable. Offers carry private links and GUIDs.
type SearchResult struct {
	Releases []Release      `json:"-"`
	Status   SearchStatus   `json:"status"`
	Sources  []SourceStatus `json:"sources"`
}

type SourceStatus struct {
	IndexerID int          `json:"indexer_id,omitempty"`
	Stage     string       `json:"stage"`
	Status    SearchStatus `json:"status"`
	Reason    string       `json:"reason,omitempty"`
	Returned  int          `json:"returned"`
	RetryAt   *time.Time   `json:"retry_at,omitempty"`
	Aggregate bool         `json:"aggregate,omitempty"`
}

var (
	ErrSearchFailed      = errors.New("bt: search failed")
	errNoIndexers        = errors.New("bt: no enabled indexers")
	errSourceUnavailable = errors.New("bt: indexer temporarily unavailable")
	errSearchBudget      = errors.New("bt: search budget exhausted")
	errUnsupportedSearch = errors.New("bt: unsupported search")
)

type searchSlotsKey struct{}

// WithSearchBudget shares four slots and one deadline across a round. Nested
// searches inherit the deadline so they don't reserve manifest time twice.
func WithSearchBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Value(searchSlotsKey{}) != nil {
		return context.WithCancel(ctx)
	}
	budget := SearchBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline))
	}
	ctx = context.WithValue(ctx, searchSlotsKey{}, make(chan struct{}, 4))
	return context.WithTimeout(ctx, budget-min(manifestReserve, budget/4))
}

func acquireSearchSlot(ctx context.Context) (func(), error) {
	slots := ctx.Value(searchSlotsKey{}).(chan struct{})
	select {
	case slots <- struct{}{}:
		if ctx.Err() == nil {
			return func() { <-slots }, nil
		}
		<-slots
	case <-ctx.Done():
	}
	return nil, ctx.Err()
}

func searchReason(err error) string {
	var httpErr *indexerHTTPError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrUnauthorized):
		return "unauthorized"
	case errors.As(err, &httpErr):
		return fmt.Sprintf("http_%d", httpErr.status)
	case errors.Is(err, errUnsafeTarget):
		return "unsafe_target"
	case errors.Is(err, errResponseSize):
		return "response_too_large"
	case errors.Is(err, errIndexerResponse):
		return "invalid_response"
	case errors.Is(err, errSearchBudget):
		return "search_budget"
	case errors.Is(err, errUnsupportedSearch):
		return "unsupported_search"
	default:
		return "request_failed"
	}
}

type sourceRun struct {
	SourceStatus
	groups   [][]Release
	failedAt int
	err      error
}

func (s *sourceRun) skipBudget(err error) {
	s.Status, s.Reason, s.err = SourceSkipped, "search_budget", err
	if errors.Is(err, context.Canceled) {
		s.Reason = "canceled"
	}
}

func (s *sourceRun) fail(err error) {
	s.err, s.Reason, s.Status = err, searchReason(err), SearchFailed
	if len(s.groups) > 0 {
		s.Status = SearchPartial
	}
}

func (s *sourceRun) search(ctx context.Context, queries []string, fetch func(context.Context, string) ([]Release, error)) {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	s.Status = SearchNoResults
	for i, q := range queries {
		hits, err := fetch(ctx, q)
		if err == nil || len(hits) > 0 {
			s.groups = append(s.groups, hits)
			s.Returned += len(hits)
		}
		if err != nil {
			s.fail(err)
			s.failedAt = i
			return
		}
	}
	if s.Returned > 0 {
		s.Status = SearchOK
	}
}

// Merge in query order, then source order, so a slow answer cannot change
// which alias wins. The runner's observer is called serially, once per alias.
func searchResult(queries []string, runs []sourceRun, observe func(string, int, error)) (SearchResult, error) {
	var result SearchResult
	var failure error
	for _, run := range runs {
		result.Sources = append(result.Sources, run.SourceStatus)
		if failure == nil {
			failure = run.err
		}
	}
	var groups [][]Release
	for i, q := range queries {
		count, attempted := 0, false
		var queryErr error
		for _, run := range runs {
			if i < len(run.groups) {
				groups = append(groups, run.groups[i])
				count += len(run.groups[i])
				attempted = true
			}
			if run.err != nil && i == run.failedAt {
				queryErr = run.err
			}
		}
		if observe != nil && (attempted || queryErr != nil) {
			observe(q, count, queryErr)
		}
	}
	result.Releases = mergeReleases(groups)
	switch {
	case len(groups) == 0:
		result.Status = SearchFailed
		if failure == nil {
			failure = errNoIndexers
		}
		return result, fmt.Errorf("%w: %w", ErrSearchFailed, failure)
	case failure != nil:
		result.Status = SearchPartial
	case len(result.Releases) == 0:
		result.Status = SearchNoResults
	default:
		result.Status = SearchOK
	}
	return result, nil
}
