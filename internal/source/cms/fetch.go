package cms

import (
	"context"
	"fmt"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// FetchResult is one successful FetchItem: the chosen item, its playable line,
// and the probed URL.
//
// Choosing *which* item to play is not this package's job anymore:
// internal/select scores every candidate across every configured site, so the
// same rules (and the same error table) apply to `rk auto` and `rk episode
// fetch`. This type only carries the probe result for an item the caller has
// already chosen.
type FetchResult struct {
	Item Item
	Line Line
	URL  string
}

// FetchItem probes the play lines of one already-chosen item and returns the
// first line whose first episode really plays, in CMS line order.
//
// The caller is responsible for choosing item; see internal/select and
// FetchBest for the single-site convenience path.
func (c *Client) FetchItem(ctx context.Context, item Item) (*FetchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lines := ParseLines(item.PlayFrom, item.PlayURL)
	if len(lines) == 0 {
		return nil, fmt.Errorf("%w: cms %s: %q (vod_id=%d) has no play lines",
			ErrNoPlayableLine, c.site(), item.VodName, item.VodID)
	}

	for i := range lines {
		if len(lines[i].Episodes) == 0 {
			continue
		}
		// Probe with the endpoint that produced the item: a mirror's CDN can
		// require the mirror's own Referer. A probe failure is a media fact and
		// never cools the API endpoint down.
		real, ok := c.ProbeFrom(ctx, lines[i].Episodes[0].URL, item.Endpoint)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		return &FetchResult{Item: item, Line: lines[i], URL: real}, nil
	}

	return nil, fmt.Errorf("%w: cms %s: %q (vod_id=%d): none of %d lines played",
		ErrNoPlayableLine, c.site(), item.VodName, item.VodID, len(lines))
}

// FetchBest searches one site, picks with the built-in selection rules (no
// year), and probes the winner. It is kept for the playback integration test
// and for one-off single-site callers; `rk auto` / `rk episode fetch` search
// every configured site and call selector.Pick themselves so the decision is
// explainable and aggregated.
//
// It never falls back to "the first result": a candidate whose title merely
// contains the keyword scores 20 and stays below the default 60-point gate, and
// several same-name entries are reported as selector.ErrAmbiguous.
func (c *Client) FetchBest(ctx context.Context, keyword string) (*Item, *Line, string, error) {
	items, err := c.Search(ctx, keyword)
	if err != nil {
		return nil, nil, "", err
	}
	if len(items) == 0 {
		return nil, nil, "", fmt.Errorf("%w: cms %s: no search result for %q",
			ErrNoPlayableLine, c.site(), keyword)
	}

	candidates := make([]selector.Candidate, 0, len(items))
	for _, item := range items {
		candidates = append(candidates, selector.Candidate{
			Site:    c.site(),
			ID:      item.VodID,
			Title:   item.VodName,
			Year:    selector.ParseYear(item.VodYear),
			Area:    item.VodArea,
			Class:   item.VodClass,
			Actor:   item.VodActor,
			Remarks: item.VodRemarks,
		})
	}
	decision, err := selector.Pick(candidates, selector.Query{Title: keyword}, nil)
	if err != nil {
		return nil, nil, "", fmt.Errorf("cms %s: %w", c.site(), err)
	}

	result, err := c.FetchItem(ctx, items[decision.Index])
	if err != nil {
		return nil, nil, "", err
	}
	return &result.Item, &result.Line, result.URL, nil
}
