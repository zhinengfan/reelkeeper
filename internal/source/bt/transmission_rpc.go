package bt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// TransmissionConfig accepts the server origin or its complete RPC URL.
type TransmissionConfig struct {
	URL                string
	Username, Password string `json:"-"`
	Timeout            time.Duration
}

type TransmissionClient struct {
	endpoint, username, password string
	http                         *http.Client
	session                      atomic.Pointer[transmissionSession]
	nextID                       atomic.Int64
}

type transmissionSession struct {
	token     string
	modern    bool
	addLabels bool
}

var errTransmissionResponse = errors.New("transmission: incomplete or invalid response")

func NewTransmission(cfg TransmissionConfig) (*TransmissionClient, error) {
	u, err := parseBaseURL(cfg.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || strings.Contains(cfg.Username, ":") {
		return nil, errors.New("transmission: invalid RPC endpoint or username")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/transmission/rpc"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &TransmissionClient{
		endpoint: u.String(), username: cfg.Username, password: cfg.Password,
		http: &http.Client{
			Timeout:       cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type transmissionResult map[string]json.RawMessage

func (s transmissionSession) key(legacy, modern string) string {
	if s.modern {
		return modern
	}
	return legacy
}

func (s transmissionSession) request(method string, params map[string]any, id int64) ([]byte, error) {
	if s.modern {
		return json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	}
	return json.Marshal(map[string]any{"method": strings.ReplaceAll(method, "_", "-"), "arguments": params})
}

func (s transmissionSession) response(data []byte, id int64) (transmissionResult, error) {
	var reply struct {
		JSONRPC   string
		ID        int64
		Error     json.RawMessage
		Arguments transmissionResult
		Result    json.RawMessage
	}
	if json.Unmarshal(data, &reply) != nil || reply.Error != nil {
		return nil, errTransmissionResponse
	}
	if s.modern {
		var result transmissionResult
		if reply.JSONRPC != "2.0" || reply.ID != id || json.Unmarshal(reply.Result, &result) != nil || result == nil {
			return nil, errTransmissionResponse
		}
		return result, nil
	}
	if reply.JSONRPC != "" || string(reply.Result) != `"success"` {
		return nil, errors.New("transmission: RPC rejected")
	}
	return reply.Arguments, nil
}

const transmissionSessionHeader = "X-Transmission-Session-Id"

type transmissionChallenge struct{ session transmissionSession }

func (*transmissionChallenge) Error() string { return "transmission: session changed" }
func (*transmissionChallenge) Unwrap() error { return ErrCommandNotSent }

// One POST only. A 409 with a fresh token is a rejection before dispatch.
// Only reads can continue across a daemon restart without rechecking ownership.
func (c *TransmissionClient) call(ctx context.Context, s *transmissionSession, method string, params map[string]any) (transmissionResult, error) {
	id := c.nextID.Add(1)
	data, err := s.request(method, params, id)
	if err != nil {
		return nil, errors.Join(ErrCommandNotSent, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(data))
	if err != nil || ctx.Err() != nil {
		return nil, errors.Join(ErrCommandNotSent, ctx.Err())
	}
	req.Header.Set("Content-Type", "application/json")
	if s.token != "" {
		req.Header.Set(transmissionSessionHeader, s.token)
	}
	if c.username != "" || c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return nil, errors.Join(ErrTimeout, context.DeadlineExceeded)
		case errors.Is(err, context.Canceled):
			return nil, context.Canceled
		default:
			return nil, errors.New("transmission: request failed")
		}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrUnauthorized
	case http.StatusConflict:
		token := resp.Header.Get(transmissionSessionHeader)
		if token == "" || token == s.token {
			return nil, errTransmissionResponse
		}
		c.session.Store(nil)
		return nil, &transmissionChallenge{transmissionSession{
			token: token, modern: strings.HasPrefix(resp.Header.Get("X-Transmission-Rpc-Version"), "6."),
		}}
	default:
		return nil, fmt.Errorf("transmission: HTTP %d", resp.StatusCode)
	}
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil, errTransmissionResponse
	}
	return s.response(body, id)
}

var transmissionSemver = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func (c *TransmissionClient) protocol(ctx context.Context) (*transmissionSession, error) {
	if s := c.session.Load(); s != nil {
		return s, nil
	}
	return c.negotiate(ctx, transmissionSession{})
}

func (c *TransmissionClient) negotiate(ctx context.Context, s transmissionSession) (*transmissionSession, error) {
	number := s.key("rpc-version", "rpc_version")
	semantic := s.key("rpc-version-semver", "rpc_version_semver")
	result, err := c.call(ctx, &s, "session_get", map[string]any{"fields": []string{number, semantic}})
	if challenge, ok := err.(*transmissionChallenge); ok && s.token == "" {
		return c.negotiate(ctx, challenge.session)
	}
	if err != nil {
		return nil, err
	}
	var version int
	var semver string
	if result[number] != nil && !result.read(number, &version) ||
		result[semantic] != nil && (!result.read(semantic, &semver) || !transmissionSemver.MatchString(semver)) {
		return nil, errTransmissionResponse
	}
	switch {
	case !s.modern && version >= 14 && version <= 16 && semver == "":
		// Read-only. These versions cannot set labels on torrent-add.
	case !s.modern && version == 17 && (semver == "" || strings.HasPrefix(semver, "5.3.")):
		s.addLabels = true
	case (version == 0 || version >= 18) && strings.HasPrefix(semver, "6."):
		s.modern = true
		s.addLabels = true
	default:
		return nil, errors.New("transmission: unsupported RPC version")
	}
	c.session.Store(&s)
	return &s, nil
}
