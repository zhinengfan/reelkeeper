package pan

// QAS runs an inline task without saving it to the operator's task list.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// QAS paths, verbatim from the official client.
const (
	qasPathRunNow           = "/run_script_now"
	qasPathSavePathDetail   = "/get_savepath_detail"
	qasDefaultTimeout       = 30 * time.Second
	qasMaxEnvelopeBytes     = 8 << 20
	qasMaxRunStreamBytes    = 1 << 20
	qasMaxRunStreamLines    = 4000
	qasRunStreamDoneToken   = "[DONE]"
	qasRunStreamDataPrefix  = "data: "
	qasErrMessageMaxRunes   = 400
	qasRedactedTokenReplace = "***"
)

// ErrQASUnauthorized marks a 401/403 from QAS: the token is wrong or missing.
// It is a configuration answer, not a transfer failure, and callers must not
// retry it in a loop.
var ErrQASUnauthorized = errors.New("pan: quark-auto-save rejected the token")

// ErrQASRejected marks a well-formed response with success=false (a bad share
// link, a banned share, an unknown task name). The message is sanitized and
// bounded; it is meant to be shown to the operator.
var ErrQASRejected = errors.New("pan: quark-auto-save rejected the request")

// ErrQASBadResponse marks a response that is not the documented envelope.
var ErrQASBadResponse = errors.New("pan: quark-auto-save returned an unexpected response")

// QASTask is one QAS task. The required fields (taskname, shareurl, savepath)
// and the optional ones are the documented schema; only the fields this adapter
// sets are modelled, so an unmodelled optional field can never be sent by
// accident.
type QASTask struct {
	TaskName string `json:"taskname"`
	ShareURL string `json:"shareurl"`
	SavePath string `json:"savepath"`
	// Pattern is QAS's file filter/rename regex. ".*" means "save every file
	// unchanged", which is what a landing copy wants: the library copy keeps the
	// share's own naming.
	Pattern string `json:"pattern,omitempty"`
}

// QASFile is one entry of a save-path listing. Only the facts the handoff uses
// are decoded; `dir` and `size` are the documented fields of the official
// client's output.
type QASFile struct {
	Name string `json:"file_name"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
}

// QASSavePath is what /get_savepath_detail reports for one cloud directory. The
// documented payload is {"paths": [{"name": …}], "list": [{"file_name": …}]};
// Path is filled from the single reported path when there is exactly one.
type QASSavePath struct {
	Path  string    `json:"path,omitempty"`
	Files []QASFile `json:"list"`
}

// Count reports how many entries (files and directories) the listing holds.
func (p QASSavePath) Count() int { return len(p.Files) }

// QASRunStream is the evidence /run_script_now produced: the SSE payload lines
// (already stripped of the "data: " prefix) and whether the stream ended with
// the documented [DONE] token.
//
// The stream is *evidence*, not a success verdict: QAS's line format is log
// text, not a machine-readable status. The handoff therefore decides success by
// reading the save path and the mount, and keeps these lines for the step
// detail/diagnostics.
type QASRunStream struct {
	Lines   []string `json:"lines,omitempty"`
	Done    bool     `json:"done"`
	Elapsed time.Duration
}

// QASClient is the concrete HTTP client. Construct it with NewQAS.
type QASClient struct {
	baseURL string
	token   string
	http    *http.Client
	timeout time.Duration
}

// QASConfig configures NewQAS.
type QASConfig struct {
	// BaseURL is the QAS web root, e.g. http://qas:5005. Required.
	BaseURL string
	// Token is the QAS API token. It is sent as the `token` query parameter and
	// is never logged, echoed in an error, or copied into a JSON payload.
	Token string
	// HTTPClient overrides the default transport and client policy.
	HTTPClient *http.Client
	// Timeout bounds a directory listing (default 30s). RunTask uses the
	// transfer deadline because its stream lasts as long as the transfer.
	Timeout time.Duration
}

// NewQAS validates the configuration and returns a client.
//
// A missing/invalid base URL or an empty token is an error here rather than a
// surprise at the first transfer: assembling the channel with a half
// configuration is how a deployment believes a channel works when it does not.
func NewQAS(cfg QASConfig) (*QASClient, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		return nil, errors.New("pan: quark-auto-save base URL is empty")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("pan: quark-auto-save base URL %q: %w", base, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("pan: quark-auto-save base URL %q must be http(s)", base)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return nil, fmt.Errorf("pan: quark-auto-save base URL %q has no host", base)
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("pan: quark-auto-save token is empty")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = qasDefaultTimeout
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &QASClient{
		baseURL: strings.TrimRight(base, "/"),
		token:   token,
		http:    httpClient,
		timeout: timeout,
	}, nil
}

// BaseURL is the configured root (no token, safe to log).
func (c *QASClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// RunTask runs the given task now, without saving it (the official direct-task
// mode: `/run_script_now` forwards the inline list as TASKLIST and writes no
// configuration). QAS answers with an SSE-ish text stream; the documented end
// marker is `data: [DONE]`.
//
// Re-running the same task is safe: QAS skips files it already saved, and newer
// episodes are picked up. Nothing accumulates in the operator's tasklist.
func (c *QASClient) RunTask(ctx context.Context, task QASTask) (QASRunStream, error) {
	stream := QASRunStream{}
	if err := validateQASTask(task); err != nil {
		return stream, err
	}
	started := time.Now()
	body, err := c.doRawQuery(ctx, http.MethodPost, qasPathRunNow, nil, map[string]any{"tasklist": []QASTask{task}})
	stream.Elapsed = time.Since(started)
	if err != nil {
		return stream, err
	}
	lines, done := parseQASRunStream(body)
	stream.Lines = lines
	stream.Done = done
	return stream, nil
}

// SavePathDetail reads what one cloud directory currently holds. It is the
// "did the transfer actually produce files?" evidence that separates a slow
// mount from a transfer that saved nothing.
func (c *QASClient) SavePathDetail(ctx context.Context, savePath string) (QASSavePath, error) {
	path := strings.TrimSpace(savePath)
	if path == "" {
		return QASSavePath{}, errors.New("pan: quark-auto-save save path is empty")
	}
	var envelope struct {
		Success *bool  `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Paths []struct {
				Name string `json:"name"`
			} `json:"paths"`
			List json.RawMessage `json:"list"`
		} `json:"data"`
	}
	query := url.Values{}
	query.Set("path", path)
	payload, err := c.doRawQuery(ctx, http.MethodGet, qasPathSavePathDetail, query, nil)
	if err != nil {
		return QASSavePath{}, err
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return QASSavePath{}, fmt.Errorf("pan: decode QAS save-path response: %w: %w", ErrQASBadResponse, err)
	}
	if envelope.Success == nil {
		return QASSavePath{}, fmt.Errorf("pan: QAS save-path response is missing success: %w", ErrQASBadResponse)
	}
	if !*envelope.Success {
		return QASSavePath{}, c.rejected("read save path", envelope.Message)
	}
	var detail QASSavePath
	if err := json.Unmarshal(envelope.Data.List, &detail.Files); err != nil {
		return QASSavePath{}, fmt.Errorf("pan: decode QAS save-path list: %w: %w", ErrQASBadResponse, err)
	}
	if len(envelope.Data.Paths) == 1 {
		detail.Path = envelope.Data.Paths[0].Name
	}
	return detail, nil
}

// validateQASTask enforces the documented required fields before any request:
// a task missing shareurl/savepath would be accepted by the HTTP layer and fail
// later inside QAS, where the error is harder to attribute.
func validateQASTask(task QASTask) error {
	if strings.TrimSpace(task.TaskName) == "" {
		return errors.New("pan: quark-auto-save task name is empty")
	}
	if strings.TrimSpace(task.SavePath) == "" {
		return errors.New("pan: quark-auto-save task save path is empty")
	}
	if err := ValidateShareURL(task.ShareURL); err != nil {
		return err
	}
	return nil
}

// ValidateShareURL checks the shape of a PanSou share link: an absolute http(s)
// URL with a host. It is deliberately shape-only — whether the share still
// exists, is banned or needs a password is QAS's answer, not this build's guess.
func ValidateShareURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("pan: share url is empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("pan: share url %q: %w", trimmed, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("pan: share url %q must be http(s)", trimmed)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return fmt.Errorf("pan: share url %q has no host", trimmed)
	}
	return nil
}

// doRawQuery is the single HTTP entry point: it builds the URL (token in the
// query, never the body), bounds the response, maps status codes and sanitizes
// every error message.
func (c *QASClient) doRawQuery(ctx context.Context, method, path string, query url.Values, body any) ([]byte, error) {
	if c == nil {
		return nil, errors.New("pan: quark-auto-save client is nil")
	}
	endpoint := c.baseURL + path
	params := url.Values{}
	for key, values := range query {
		for _, value := range values {
			params.Add(key, value)
		}
	}
	params.Set("token", c.token)

	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("pan: encode quark-auto-save request for %s: %w", path, err)
		}
		reader = bytes.NewReader(encoded)
	}

	timeout := c.timeout
	if path == qasPathRunNow {
		timeout = defaultRunTimeout
		if deadline, ok := ctx.Deadline(); ok {
			timeout = time.Until(deadline)
		}
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, method, endpoint+"?"+params.Encode(), reader)
	if err != nil {
		return nil, fmt.Errorf("pan: build quark-auto-save request for %s: %w", path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Transport errors include the URL and the URL carries the token, so the
		// text is sanitized before it can reach a log or a step detail.
		return nil, fmt.Errorf("pan: quark-auto-save %s %s: %w", method, path, c.sanitizeError(err))
	}
	defer resp.Body.Close()

	limit := int64(qasMaxEnvelopeBytes)
	if path == qasPathRunNow {
		limit = qasMaxRunStreamBytes
	}
	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if readErr != nil {
		return nil, fmt.Errorf("pan: read quark-auto-save %s: %w", path, c.sanitizeError(readErr))
	}
	if int64(len(payload)) > limit {
		return nil, fmt.Errorf("pan: quark-auto-save %s returned more than %d bytes: %w",
			path, limit, ErrQASBadResponse)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("pan: quark-auto-save %s: HTTP %d: %w",
			path, resp.StatusCode, ErrQASUnauthorized)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("pan: quark-auto-save %s: HTTP %d %s: %w",
			path, resp.StatusCode, c.sanitize(string(payload)), ErrQASRejected)
	}
	return payload, nil
}

// rejected builds the sanitized error for a success=false envelope.
func (c *QASClient) rejected(op, message string) error {
	msg := c.sanitize(message)
	if msg == "" {
		msg = "no message"
	}
	return fmt.Errorf("pan: quark-auto-save %s: %s: %w", op, msg, ErrQASRejected)
}

// sanitize removes the token from any text that may be logged.
func (c *QASClient) sanitize(text string) string {
	trimmed := strings.TrimSpace(text)
	if c != nil && c.token != "" {
		trimmed = strings.ReplaceAll(trimmed, c.token, qasRedactedTokenReplace)
	}
	if len([]rune(trimmed)) > qasErrMessageMaxRunes {
		trimmed = string([]rune(trimmed)[:qasErrMessageMaxRunes]) + "…"
	}
	return trimmed
}

// sanitizedError keeps the original error reachable (errors.Is for
// context.Canceled / net timeouts must keep working) while presenting a message
// with the token redacted: transport errors contain the request URL, and the URL
// carries the token.
type sanitizedError struct {
	original error
	message  string
}

func (e *sanitizedError) Error() string { return e.message }
func (e *sanitizedError) Unwrap() error { return e.original }

// sanitizeError strips the token from a transport error.
func (c *QASClient) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	if c != nil && c.token != "" {
		message = strings.ReplaceAll(message, c.token, qasRedactedTokenReplace)
		message = strings.ReplaceAll(message, url.QueryEscape(c.token), qasRedactedTokenReplace)
	}
	return &sanitizedError{original: err, message: message}
}

// parseQASRunStream turns the documented SSE-ish body into lines. Unrecognized
// lines are kept (they are QAS log output and useful in a step detail) but a
// body that is not a stream at all yields no lines and Done=false, which the
// caller reports as "no run evidence" instead of success.
func parseQASRunStream(body []byte) ([]string, bool) {
	lines := make([]string, 0, 16)
	done := false
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		text := scanner.Text()
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, qasRunStreamDataPrefix) {
			content := strings.TrimSpace(strings.TrimPrefix(trimmed, qasRunStreamDataPrefix))
			if content == qasRunStreamDoneToken {
				done = true
				continue
			}
			if content != "" {
				lines = append(lines, content)
			}
			continue
		}
		if trimmed == qasRunStreamDoneToken {
			done = true
			continue
		}
		lines = append(lines, trimmed)
	}
	if len(lines) > qasMaxRunStreamLines {
		lines = lines[len(lines)-qasMaxRunStreamLines:]
	}
	return lines, done
}
