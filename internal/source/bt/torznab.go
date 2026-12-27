package bt

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type TorznabConfig struct {
	URL     string
	APIKey  string `json:"-"`
	Timeout time.Duration
}

type TorznabClient struct {
	base      *url.URL
	hc        *http.Client
	aggregate bool
}

// URL is the Torznab API endpoint. Jackett also displays feeds without /api.
func NewTorznab(cfg TorznabConfig) (*TorznabClient, error) {
	base, err := parseBaseURL(cfg.URL)
	if err != nil || base.User != nil || base.Hostname() == "" {
		return nil, errors.New("torznab: invalid API URL")
	}
	path := strings.TrimSuffix(strings.ToLower(base.Path), "/")
	if strings.HasSuffix(path, "/results/torznab") {
		base = base.JoinPath("api")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = sourceTimeout
	}
	return &TorznabClient{
		base: base, hc: newIndexerHTTP(base, cfg.APIKey, true, cfg.Timeout),
		aggregate: strings.Contains(path, "/indexers/all/") || strings.Contains(path, "/indexers/tag:"),
	}, nil
}

func (c *TorznabClient) Download(ctx context.Context, raw string) ([]byte, error) {
	return downloadTorrent(ctx, c.hc, c.base, raw)
}

type torznabCategory struct {
	ID int `xml:"id,attr"`
}

type torznabCaps struct {
	XMLName    xml.Name          `xml:"caps"`
	Search     torznabMode       `xml:"searching>search"`
	TV         torznabMode       `xml:"searching>tv-search"`
	Categories []torznabCategory `xml:"categories>category"`
	Limits     struct {
		Max int `xml:"max,attr"`
	} `xml:"limits"`
}

type torznabMode struct {
	Available string `xml:"available,attr"`
	Params    string `xml:"supportedParams,attr"`
}

func (m torznabMode) supports(param string) bool {
	for _, s := range strings.Split(m.Params, ",") {
		if strings.EqualFold(strings.TrimSpace(s), param) {
			return true
		}
	}
	return false
}

func (m torznabMode) keyword() bool {
	return strings.EqualFold(m.Available, "yes") && (m.Params == "" || m.supports("q"))
}

var episodeSuffix = regexp.MustCompile(`(?i)^(.+)\s+S([0-9]{1,2})(?:E([0-9]{1,3}))?$`)

func (caps torznabCaps) params(query string, categories []int) (url.Values, error) {
	mode := caps.Search
	params := url.Values{"t": {"search"}}
	if MediaTypeForCategories(categories) == "tv" && caps.TV.keyword() {
		mode = caps.TV
		params.Set("t", "tvsearch")
		if parts := episodeSuffix.FindStringSubmatch(query); parts != nil && mode.supports("season") && (parts[3] == "" || mode.supports("ep")) {
			query = parts[1]
			params.Set("season", strconv.Itoa(atoiSafe(parts[2])))
			if parts[3] != "" {
				params.Set("ep", strconv.Itoa(atoiSafe(parts[3])))
			}
		}
	} else if !mode.keyword() {
		return nil, errUnsupportedSearch
	}
	params.Set("q", query)
	var ids []string
	for _, id := range categories {
		if mode.supports("cat") || slices.Contains(caps.Categories, torznabCategory{ID: id}) {
			ids = append(ids, strconv.Itoa(id))
		}
	}
	if len(ids) > 0 {
		params.Set("cat", strings.Join(ids, ","))
	}
	limit := caps.Limits.Max
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	params.Set("limit", strconv.Itoa(limit))
	return params, nil
}

func (c *TorznabClient) get(ctx context.Context, params url.Values, out any) error {
	endpoint := *c.base
	endpoint.RawQuery = params.Encode()
	body, err := indexerGET(ctx, c.hc, &endpoint, "application/xml, application/rss+xml", maxSearchBody)
	if err != nil {
		return err
	}
	return decodeTorznab(body, out)
}

func (c *TorznabClient) search(ctx context.Context, params url.Values) ([]Release, error) {
	var hits []Release
	const maxPages = 4
	for page := 0; page < maxPages; page++ {
		offset := len(hits)
		params.Set("offset", strconv.Itoa(offset))
		var feed torznabFeed
		if err := c.get(ctx, params, &feed); err != nil {
			return hits, err
		}
		channel := feed.Channel
		if channel == nil {
			return hits, errIndexerResponse
		}
		more := channel.Response
		if more != nil && (more.Offset != offset || more.Total < 0) {
			return hits, errIndexerResponse
		}
		for _, item := range channel.Items {
			if len(hits) == maxSearchItems {
				return hits, errSearchBudget
			}
			hits = append(hits, item.release(channel.Title))
		}
		if more == nil || len(hits) >= more.Total {
			return hits, nil
		}
		if len(channel.Items) == 0 {
			return hits, errIndexerResponse
		}
	}
	return hits, errSearchBudget
}

func (c *TorznabClient) SearchWithStatus(ctx context.Context, queries []string, categories []int, observe func(string, int, error)) (SearchResult, error) {
	queries = normalizeQueries(queries)
	if len(queries) == 0 {
		return SearchResult{Status: SearchFailed}, ErrSearchFailed
	}
	ctx, cancel := WithSearchBudget(ctx)
	defer cancel()
	run := sourceRun{SourceStatus: SourceStatus{Stage: "caps", Aggregate: c.aggregate}}
	release, err := acquireSearchSlot(ctx)
	if err != nil {
		run.skipBudget(err)
		return searchResult(queries, []sourceRun{run}, observe)
	}
	defer release()
	ctx, stop := context.WithTimeout(ctx, sourceTimeout)
	defer stop()
	var caps torznabCaps
	if err := c.get(ctx, url.Values{"t": {"caps"}}, &caps); err != nil {
		run.fail(err)
	} else {
		run.Stage = "search"
		run.search(ctx, queries, func(ctx context.Context, query string) ([]Release, error) {
			params, err := caps.params(query, categories)
			if err != nil {
				return nil, err
			}
			return c.search(ctx, params)
		})
	}
	return searchResult(queries, []sourceRun{run}, observe)
}
