package cms

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// maxSearchBody caps one search response. CMS detail responses are usually a
// few hundred KB; 16 MiB leaves room for large sites while keeping a hostile
// or broken server from exhausting memory.
const maxSearchBody = 16 << 20

// Item is the subset of one CMS list entry this project needs. All other
// fields of the JSON response are ignored.
type Item struct {
	FromCache  bool
	VodID      int64
	VodName    string
	VodYear    string // CMS may send a number, a string, or nothing at all.
	VodArea    string
	VodClass   string // Falls back to type_name on sites that use that field.
	VodActor   string // Used by selection's has_actor signal; often empty.
	VodRemarks string // e.g. "更新至第16集".
	VodScore   float64
	PlayFrom   string // Line names, "$$$"-separated on real sites.
	PlayURL    string // Line bodies: "$$$" lines, "#" episodes, "$" name/address.

	// Endpoint is the API endpoint that produced this item. A line fetched from
	// it needs that endpoint's Referer and query parameters (a mirror usually
	// requires its own domain), and its vod_id only means something inside that
	// endpoint's ID space (see DetailByID).
	Endpoint Endpoint
}

// Search calls {API}?ac=detail&wd={keyword} and returns list[].
//
// It only uses endpoints declared to share the site key's vod_id space
// (`shared_id: true`; the identity baseline always does). A search result can
// become a persisted locator (`site|vod`, written by `rk auto` and
// `rk episode fetch`) and is later resolved by DetailByID, so a catalog whose
// ID space is not confirmed must not issue one: its IDs would point at another
// work. Such a catalog belongs under its own cms[].key. The stable playback
// entry, which never persists a locator, uses SearchTitles.
//
// An empty result and code != 1 are normal outcomes (no match), so they return
// an empty slice and a nil error: content absence is not an endpoint failure.
// Transport, non-200, oversized, and malformed JSON responses return contextual
// errors and cool the failing endpoint down for a bounded time; the next
// configured endpoint is tried in order.
func (c *Client) Search(ctx context.Context, keyword string) ([]Item, error) {
	return c.search(ctx, keyword, useSharedIDEndpoints)
}

// SearchTitles is the title search the stable /hls?tmdb= entry runs: it may use
// any endpoint of the site, including a mirror whose vod_id space is not
// confirmed.
//
// The returned items are for the current playback selection. Persisted
// locators must come from Search. For same-site media failover, a caller
// may use an item's VodID with DetailByID only after confirming the issuing
// endpoint still belongs to the site's shared ID space (SharedIDSiblings).
func (c *Client) SearchTitles(ctx context.Context, keyword string) ([]Item, error) {
	return c.search(ctx, keyword, useAnyEndpoint)
}

// search is the shared implementation behind Search and SearchTitles.
func (c *Client) search(ctx context.Context, keyword string, use endpointUse) ([]Item, error) {
	if strings.TrimSpace(keyword) == "" {
		return nil, fmt.Errorf("cms %s: search: empty keyword", c.site())
	}
	what := fmt.Sprintf("search %q", keyword)
	fingerprint := c.ConfigFingerprint()
	semantics := "search_shared_id"
	if use == useAnyEndpoint {
		semantics = "search_titles"
	}
	key := searchCacheKey(fingerprint, c.site(), c.cfg.Purpose, semantics, keyword)
	if items, ok := c.cache.getSearch(key); ok {
		if err := c.requireCachedIDs(ctx, key, items, use); err != nil {
			return nil, err
		}
		for i := range items {
			items[i].FromCache = true
		}
		return items, nil
	}
	var items []Item
	_, err := c.fetchAPI(ctx, StageSearch, what, use,
		func(ep Endpoint) (string, error) { return c.searchURL(ep.API, keyword) },
		func(body []byte, ep Endpoint) (apiOutcome, error) {
			decoded, err := c.decodeItems(body, ep, what)
			if err != nil {
				return apiUnusable, err
			}
			items = decoded
			return apiUsable, nil
		})
	if err != nil {
		return nil, err
	}
	c.cache.putSearch(key, items, EmptySearchResultTTL)
	return items, nil
}

// requireCachedIDs refuses a remembered locator as soon as any issuing
// endpoint's shared ID declaration has been revoked.
func (c *Client) requireCachedIDs(ctx context.Context, key ResultCacheKey, items []Item, use endpointUse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, item := range items {
		if item.Endpoint.SharedID && !c.CanReplayID(item.Endpoint) {
			return fmt.Errorf("%w: cms %s: cached search endpoint lost shared vod_id eligibility", ErrIDSpaceUnconfirmed, c.site())
		}
	}
	return nil
}

// ListClass calls {API}?ac=detail&<key>=<value> on whichever shared-ID endpoint
// answers; it is the category-listing call the discovery source consumes. An
// empty list is "this category has no entries", exactly like an empty search.
//
// It exists here rather than in internal/discover so endpoint order, cooldown
// and headers have one implementation. It uses the shared-ID endpoint set for
// the same reason Search does: discovery persists Candidate.ExternalID as a
// dedupe alias key (`discover:cms:<site>:<vod>`), which is a site|vod-shaped ID
// and must come from the confirmed ID space.
func (c *Client) ListClass(ctx context.Context, key, value string) ([]Item, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("cms %s: list: empty category parameter", c.site())
	}
	what := fmt.Sprintf("list %s=%s", key, value)
	var items []Item
	_, err := c.fetchAPI(ctx, StageList, what, useSharedIDEndpoints,
		func(ep Endpoint) (string, error) { return c.classURL(ep.API, key, value) },
		func(body []byte, ep Endpoint) (apiOutcome, error) {
			decoded, err := c.decodeItemsIgnoringCode(body, ep, what)
			if err != nil {
				return apiUnusable, err
			}
			items = decoded
			return apiUsable, nil
		})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// decodeItems decodes the documented envelope and applies the Search rule: a
// code other than 1 or an empty list is a normal empty answer.
func (c *Client) decodeItems(body []byte, endpoint Endpoint, what string) ([]Item, error) {
	var payload apiResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, decodeJSONError(c.site(), what, err)
	}
	if int64(payload.Code) != 1 || len(payload.List) == 0 {
		return []Item{}, nil
	}
	return tagItems(payload.List, endpoint), nil
}

// decodeItemsIgnoringCode decodes the envelope and keeps any non-empty list.
// Category listings on real sites disagree about code (the AppleCMS API), so
// "list is empty" is the only usable signal; the discovery source has always
// behaved this way.
func (c *Client) decodeItemsIgnoringCode(body []byte, endpoint Endpoint, what string) ([]Item, error) {
	var payload apiResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, decodeJSONError(c.site(), what, err)
	}
	if len(payload.List) == 0 {
		return []Item{}, nil
	}
	return tagItems(payload.List, endpoint), nil
}

// tagItems maps the wire entries and stamps the endpoint that answered.
func tagItems(raw []rawItem, endpoint Endpoint) []Item {
	items := make([]Item, 0, len(raw))
	for _, entry := range raw {
		item := entry.item()
		item.Endpoint = endpoint
		items = append(items, item)
	}
	return items
}

// apiResponse is the envelope returned by AppleCMS.
type apiResponse struct {
	Code flexInt    `json:"code"`
	Msg  flexString `json:"msg"`
	List []rawItem  `json:"list"`
}

// rawItem mirrors the CMS field names. Flexible scalar types absorb the
// numeric/string inconsistency between AppleCMS versions.
type rawItem struct {
	VodID    flexInt    `json:"vod_id"`
	VodName  flexString `json:"vod_name"`
	VodYear  flexString `json:"vod_year"`
	VodArea  flexString `json:"vod_area"`
	VodClass flexString `json:"vod_class"`
	TypeName flexString `json:"type_name"`
	VodActor flexString `json:"vod_actor"`
	Remarks  flexString `json:"vod_remarks"`
	Score    flexFloat  `json:"vod_score"`
	PlayFrom flexString `json:"vod_play_from"`
	PlayURL  flexString `json:"vod_play_url"`
}

func (r rawItem) item() Item {
	class := string(r.VodClass)
	if class == "" {
		class = string(r.TypeName) // Some maccms themes expose type_name instead.
	}
	return Item{
		VodID:      int64(r.VodID),
		VodName:    string(r.VodName),
		VodYear:    string(r.VodYear),
		VodArea:    string(r.VodArea),
		VodClass:   class,
		VodActor:   string(r.VodActor),
		VodRemarks: string(r.Remarks),
		VodScore:   float64(r.Score),
		PlayFrom:   string(r.PlayFrom),
		PlayURL:    string(r.PlayURL),
	}
}

// flexInt decodes a JSON number or a numeric string ("39567"). CMS sites are
// inconsistent here and a typed struct would otherwise fail the whole search.
type flexInt int64

func (n *flexInt) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "null" {
		*n = 0
		return nil
	}
	if strings.HasPrefix(raw, `"`) {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("decode flexInt string: %w", err)
		}
		raw = strings.TrimSpace(s)
	}
	if raw == "" {
		*n = 0
		return nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		if _, ferr := strconv.ParseFloat(raw, 64); ferr != nil {
			return fmt.Errorf("decode flexInt: invalid number")
		}
		exact, ok := new(big.Rat).SetString(raw)
		if !ok || !exact.IsInt() || !exact.Num().IsInt64() {
			return fmt.Errorf("decode flexInt: expected an integer in the int64 range")
		}
		value = exact.Num().Int64()
	}
	*n = flexInt(value)
	return nil
}

// flexString decodes a JSON string, number, or null into a string.
type flexString string

func (s *flexString) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "null" {
		*s = ""
		return nil
	}
	if strings.HasPrefix(raw, `"`) {
		var value string
		if err := json.Unmarshal(b, &value); err != nil {
			return fmt.Errorf("decode flexString: %w", err)
		}
		*s = flexString(value)
		return nil
	}
	// Number or bool: keep the literal JSON text (e.g. a numeric year).
	*s = flexString(raw)
	return nil
}

// flexFloat decodes a numeric score sent as a number or a string. A value the
// site spells oddly becomes 0 rather than dropping the whole item.
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(raw, `"`) {
		var value string
		if err := json.Unmarshal(b, &value); err != nil {
			return fmt.Errorf("decode flexFloat: %w", err)
		}
		raw = strings.TrimSpace(value)
	}
	if raw == "" {
		*f = 0
		return nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		*f = 0
		return nil
	}
	*f = flexFloat(value)
	return nil
}
