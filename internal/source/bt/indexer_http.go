package bt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	errUnsafeTarget     = errors.New("bt: indexer target not allowed")
	errIndexerResponse  = errors.New("bt: invalid indexer response")
	errResponseSize     = errors.New("bt: indexer response exceeds size limit")
	errIndexerTransport = errors.New("bt: indexer request failed")
)

func newIndexerHTTP(base *url.URL, key string, queryKey bool, timeout time.Duration) *http.Client {
	// Check the resolved address at connect time, including on DNS changes.
	// A proxy would move name resolution outside this check.
	dialer := &net.Dialer{ControlContext: checkIndexerAddress}
	return &http.Client{
		Timeout: timeout,
		Transport: &prowlarrTransport{
			origin: prowlarrOrigin(base), apiKey: key, queryKey: queryKey,
			next: &http.Transport{
				DialContext:       dialer.DialContext,
				IdleConnTimeout:   90 * time.Second,
				ForceAttemptHTTP2: true,
			},
		},
		CheckRedirect: checkIndexerRedirect,
	}
}

func checkIndexerRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 5 {
		return errUnsafeTarget
	}
	first := via[0].URL
	path := strings.TrimRight(strings.ToLower(req.URL.Path), "/")
	if first.Query().Get("indexerIds") == "" || !strings.HasSuffix(path, "/api/v1/search") {
		return nil
	}
	if prowlarrOrigin(req.URL) != prowlarrOrigin(first) || req.URL.Query().Encode() != first.Query().Encode() {
		return errUnsafeTarget
	}
	return nil
}

type prowlarrTransport struct {
	origin   string
	apiKey   string
	queryKey bool
	next     http.RoundTripper
}

type configuredOrigin struct{}

// RoundTrip runs after net/http adds redirect headers and cookies.
func (t *prowlarrTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, errUnsafeTarget
	}
	own := prowlarrOrigin(u) == t.origin
	clean := req.Clone(context.WithValue(req.Context(), configuredOrigin{}, own))
	clean.Header = make(http.Header)
	clean.Header.Set("Accept", req.Header.Get("Accept"))
	clean.Host = ""
	clean.URL.Fragment, clean.URL.RawFragment = "", ""
	switch {
	case !own:
		if t.apiKey != "" && strings.Contains(u.Host+u.Path, t.apiKey) {
			return nil, errUnsafeTarget
		}
		clean.URL.RawQuery = foreignQuery(u, t.apiKey)
	case t.queryKey && t.apiKey != "":
		params := u.Query()
		params.Set("apikey", t.apiKey)
		clean.URL.RawQuery = params.Encode()
	case t.apiKey != "":
		clean.Header.Set("X-Api-Key", t.apiKey)
	}
	return t.next.RoundTrip(clean)
}

// Only file identifiers may cross origins. Strip credentials and nested URLs.
func foreignQuery(u *url.URL, apiKey string) string {
	params := url.Values{}
	for name, values := range u.Query() {
		switch strings.ToLower(name) {
		case "id", "file", "torrentid", "hash", "download":
		default:
			continue
		}
		for _, v := range values {
			if !strings.ContainsAny(v, ":/?&=%") && (apiKey == "" || !strings.Contains(v, apiKey)) {
				params.Add(name, v)
			}
		}
	}
	return params.Encode()
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func checkIndexerAddress(ctx context.Context, _, address string, _ syscall.RawConn) error {
	if ctx.Value(configuredOrigin{}) == true {
		return nil
	}
	endpoint, err := netip.ParseAddrPort(address)
	if err != nil {
		return errUnsafeTarget
	}
	ip := endpoint.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return errUnsafeTarget
	}
	for _, prefix := range specialNetworks {
		if prefix.Contains(ip) {
			return errUnsafeTarget
		}
	}
	return nil
}

type indexerHTTPError struct {
	status  int
	retryAt time.Time
}

func (e *indexerHTTPError) Error() string {
	return fmt.Sprintf("bt: indexer HTTP %d", e.status)
}

func (e *indexerHTTPError) Is(target error) bool {
	return target == ErrUnauthorized && (e.status == http.StatusUnauthorized || e.status == http.StatusForbidden)
}

func indexerRequestError(err error) error {
	var netErr net.Error
	switch {
	case errors.Is(err, errUnsafeTarget):
		return errUnsafeTarget
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return fmt.Errorf("%w: %w", ErrTimeout, context.DeadlineExceeded)
	default:
		return errIndexerTransport
	}
}

func indexerGET(ctx context.Context, hc *http.Client, endpoint *url.URL, accept string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errUnsafeTarget
	}
	req.Header.Set("Accept", accept)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, indexerRequestError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retry := resp.Header.Get("Retry-After")
		at, _ := http.ParseTime(retry)
		if secs, err := strconv.ParseUint(retry, 10, 32); err == nil {
			at = time.Now().Add(time.Duration(secs) * time.Second)
		}
		return nil, &indexerHTTPError{resp.StatusCode, at}
	}
	if resp.ContentLength > limit {
		return nil, errResponseSize
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, indexerRequestError(err)
	}
	if int64(len(body)) > limit {
		return nil, errResponseSize
	}
	return body, nil
}

func downloadTorrent(ctx context.Context, hc *http.Client, base *url.URL, raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errUnsafeTarget
	}
	target, err := base.Parse(raw)
	if err != nil {
		return nil, errUnsafeTarget
	}
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	body, err := indexerGET(ctx, hc, target, "application/x-bittorrent", maxTorrentBytes)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, errIndexerResponse
	}
	return body, nil
}
