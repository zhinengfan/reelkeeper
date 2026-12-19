package cms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// DetailByID asks the site for one item by its internal CMS ID:
//
//	{API}?ac=detail&ids=39567
//
// The locator recorded in source rows uses this site-specific ID.
// resolves it to a fresh address at request time because CMS m3u8 URLs expire.
//
// A vod_id is only meaningful inside the ID space of the endpoint that issued
// it. The endpoint list is therefore filtered to endpoints declared
// `shared_id: true` (the site's identity baseline is always shared): replaying an
// old locator on a mirror without that evidence could play another work. When a
// declared-shared endpoint contradicts the declaration by answering with a
// different vod_id, it is revoked for detail replay for the rest of the process.
//
// The reply must confirm the identity: every returned entry must carry the
// requested vod_id. An omitted vod_id (the site ignored ids=) or a different one
// is rejected and revokes the endpoint for ID replay in this process. An answer
// without the ID cannot establish that the endpoint honored ids=.
//
// An empty result (code != 1 or list == []) wraps ErrNotFound so the playback
// endpoint can answer 404 instead of a generic upstream failure. Not found is a
// content answer: it does not cool the endpoint down. It is replayed on the
// next shared endpoint because mirrors synchronise at different times.
func (c *Client) DetailByID(ctx context.Context, vodID int64) (*Item, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if vodID <= 0 {
		return nil, fmt.Errorf("cms %s: detail: invalid vod id %d", c.site(), vodID)
	}
	endpoints := c.endpointList()
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("cms %s: Config.API is empty", c.site())
	}
	what := fmt.Sprintf("detail id=%d", vodID)
	fingerprint := c.ConfigFingerprint()
	for _, endpoint := range endpoints {
		if !endpoint.SharedID {
			continue
		}
		key := detailCacheKey(fingerprint, c.site(), c.cfg.Purpose, endpoint, vodID)
		if item, ok := c.cache.getDetail(key); ok && c.CanReplayID(endpoint) {
			item.FromCache = true
			return item, nil
		}
	}

	// Only endpoints with evidence of the same vod_id space may replay an ID.
	unconfirmed := 0
	for _, endpoint := range endpoints {
		if !endpoint.SharedID {
			unconfirmed++
		}
	}
	if unconfirmed == len(endpoints) {
		return nil, fmt.Errorf("%w: cms %s: %s: no endpoint is declared to share the site's vod_id space",
			ErrIDSpaceUnconfirmed, c.site(), what)
	}

	var item *Item
	_, err := c.fetchAPI(ctx, StageDetail, what, useSharedIDEndpoints,
		func(ep Endpoint) (string, error) { return c.detailURL(ep.API, vodID) },
		func(body []byte, ep Endpoint) (apiOutcome, error) {
			var payload apiResponse
			if err := json.Unmarshal(body, &payload); err != nil {
				return apiUnusable, decodeJSONError(c.site(), what, err)
			}
			if int64(payload.Code) != 1 || len(payload.List) == 0 {
				// Content absence: the endpoint answered, so it stays healthy, but
				// another shared endpoint may have synchronised this id already.
				return apiAbsent, nil
			}
			// A reply only proves the ID space when every entry carries the
			// requested vod_id. A bad reply revokes the locator identity across
			// playback and automation.
			decodedItems := make([]Item, 0, len(payload.List))
			for i, raw := range payload.List {
				candidate := raw.item()
				if candidate.VodID == 0 {
					return apiUnusable, fmt.Errorf(
						"%w: cms %s: %s: item %d has no vod_id; cannot confirm the requested id",
						errIDMismatch, c.site(), what, i)
				}
				if candidate.VodID != vodID {
					return apiUnusable, fmt.Errorf("%w: cms %s: %s: site returned vod_id=%d",
						errIDMismatch, c.site(), what, candidate.VodID)
				}
				candidate.Endpoint = ep
				decodedItems = append(decodedItems, candidate)
			}
			first := decodedItems[0]
			item = &first
			return apiUsable, nil
		})
	switch {
	case errors.Is(err, errAllAbsent):
		return nil, fmt.Errorf("%w: cms %s: %s: no item", ErrNotFound, c.site(), what)
	case err != nil:
		if unconfirmed > 0 {
			// Say why other mirrors were not consulted: without the note the
			// operator sees only the primary's failure and would add a mirror that
			// is silently ineligible.
			return nil, fmt.Errorf("%w (cms %s: %s: %d endpoint(s) skipped: vod_id space not confirmed with shared_id)",
				err, c.site(), what, unconfirmed)
		}
		return nil, err
	}
	if item == nil {
		return nil, fmt.Errorf("%w: cms %s: %s: no item", ErrNotFound, c.site(), what)
	}
	c.cache.putDetail(detailCacheKey(fingerprint, c.site(), c.cfg.Purpose, item.Endpoint, vodID), item)
	return item, nil
}
