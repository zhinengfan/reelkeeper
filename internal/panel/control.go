package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

const (
	controlDir = "control"
	agentDir   = "agent"
)

func socketPath(dir, name string) string {
	return filepath.Join(dir, name, "rk.sock")
}

type Status struct {
	Open   bool   `json:"open"`
	URL    string `json:"url,omitempty"`
	Paired bool   `json:"paired,omitempty"`
}

// Opening is returned only to the administrator who requested this open.
type Opening struct {
	URL       string    `json:"url"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
}

type Control struct{ DataDir string }

func (c Control) Open(ctx context.Context) (Opening, error) {
	var result Opening
	err := localRequest(ctx, c.DataDir, controlDir, "/panel/open", struct{}{}, &result)
	return result, err
}

func (c Control) Status(ctx context.Context) (Status, error) {
	var result Status
	err := localRequest(ctx, c.DataDir, controlDir, "/panel/status", nil, &result)
	return result, err
}

func (c Control) Close(ctx context.Context) error {
	return localRequest(ctx, c.DataDir, controlDir, "/panel/close", struct{}{}, &Status{})
}

type AgentClient struct{ DataDir string }

func (c AgentClient) Status(ctx context.Context) (AgentReport, error) {
	var report AgentReport
	err := localRequest(ctx, c.DataDir, agentDir, "/agent/status", nil, &report)
	return report, err
}

func (c AgentClient) Preview(ctx context.Context, change Change[AgentDraft]) (AgentReport, error) {
	var report AgentReport
	if !ValidAgentChange(change, false) {
		return report, ErrInvalid
	}
	err := localRequest(ctx, c.DataDir, agentDir, "/agent/preview", change, &report)
	return report, err
}

func (c AgentClient) Apply(ctx context.Context, change Change[AgentDraft]) (AgentReport, error) {
	var report AgentReport
	if !ValidAgentChange(change, true) {
		return report, ErrInvalid
	}
	err := localRequest(ctx, c.DataDir, agentDir, "/agent/apply", change, &report)
	return report, err
}

func localRequest(ctx context.Context, dir, name, path string, input, output any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	method := http.MethodGet
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return ErrInvalid
		}
		body = bytes.NewReader(data)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://rk"+path, body)
	if err != nil {
		return ErrInvalid
	}
	req.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socketPath(dir, name))
		},
	}
	res, err := transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(output) != nil {
			return ErrUnavailable
		}
		return nil
	case http.StatusBadRequest:
		return ErrInvalid
	case http.StatusForbidden:
		return ErrDenied
	case http.StatusConflict:
		return ErrConflict
	case http.StatusBadGateway:
		return ErrListen
	default:
		return ErrUnavailable
	}
}

func (s *Service) controlAPI(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/panel/status":
		if r.Method != http.MethodGet {
			reject(w, http.StatusMethodNotAllowed)
			return
		}
		s.mu.Lock()
		var status Status
		if win := s.window; win != nil {
			status = Status{Open: true, URL: win.origin.String(), Paired: win.session != ""}
		}
		s.mu.Unlock()
		respond(w, status, nil)
	case "/panel/open", "/panel/close":
		if !readJSON(w, r, 1024, &struct{}{}) {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.URL.Path == "/panel/open" {
			opening, err := s.openLocked()
			respond(w, opening, err)
			return
		}
		s.stopLocked()
		respond(w, Status{}, nil)
	default:
		reject(w, http.StatusNotFound)
	}
}
