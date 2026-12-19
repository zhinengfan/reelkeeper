package log

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestLoggerWritesJSONLines pins the wire contract every package relies on:
// one JSON object per line carrying level, msg, time and the caller's fields.
func TestLoggerWritesJSONLines(t *testing.T) {
	var buf bytes.Buffer
	logger := New(&buf, LevelInfo)
	logger.Info("lifecycle.step", map[string]any{
		"tmdb_id": int64(801),
		"from":    "Discovered",
		"to":      "Matched",
		"action":  "match",
	})
	logger.Debug("debug line is below the level", nil)

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, buf.String())
	}
	if line["level"] != "info" || line["msg"] != "lifecycle.step" {
		t.Errorf("level/msg = %v/%v, want info/lifecycle.step", line["level"], line["msg"])
	}
	if line["tmdb_id"] != float64(801) || line["from"] != "Discovered" || line["to"] != "Matched" || line["action"] != "match" {
		t.Errorf("fields = %v, want the caller's fields on the line", line)
	}
	if ts, ok := line["time"].(string); !ok || ts == "" {
		t.Errorf("time = %v, want an RFC3339 timestamp", line["time"])
	}
	if strings.Contains(buf.String(), "below the level") {
		t.Errorf("debug line was written at info level: %q", buf.String())
	}
}

// TestLoggerLevels pins the level filter and the wire names.
func TestLoggerLevels(t *testing.T) {
	var buf bytes.Buffer
	logger := New(&buf, LevelWarn)
	logger.Info("skipped", nil)
	logger.Warn("blocked", map[string]any{"reason": "permission"})
	logger.Error("failed", map[string]any{"error": "boom"})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2 (info filtered): %v", len(lines), lines)
	}
	for i, want := range []string{"warn", "error"} {
		var line map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &line); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if line["level"] != want {
			t.Errorf("line %d level = %v, want %s", i, line["level"], want)
		}
	}
}

// TestLoggerNilAndDiscard keep the zero-value traps silent instead of panicking.
func TestLoggerNilAndDiscard(t *testing.T) {
	var nilLogger *Logger
	nilLogger.Info("never panics", nil)
	New(discard{}, LevelError).Info("filtered", nil)
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// TestPayloadFlattensStructs pins the playback migration seam: one payload
// struct becomes one set of fields on the line, nested values included.
func TestPayloadFlattensStructs(t *testing.T) {
	type inner struct {
		StopReason string `json:"stop_reason,omitempty"`
	}
	type payload struct {
		RequestID string `json:"request_id"`
		Verified  bool   `json:"verified"`
		Diag      inner  `json:"diagnostics,omitempty"`
	}
	fields, err := Payload(payload{RequestID: "rk-abc", Verified: true, Diag: inner{StopReason: "quorum"}})
	if err != nil {
		t.Fatalf("Payload: %v", err)
	}
	if fields["request_id"] != "rk-abc" || fields["verified"] != true {
		t.Errorf("fields = %v, want the struct's fields", fields)
	}
	diag, ok := fields["diagnostics"].(map[string]any)
	if !ok || diag["stop_reason"] != "quorum" {
		t.Errorf("diagnostics = %v, want the nested object", fields["diagnostics"])
	}
	if _, err := Payload(make(chan int)); err == nil {
		t.Error("Payload of an unmarshalable value = nil error, want failure")
	}
}

// TestNewID pins the request-id shape the playback lines and event rows share.
func TestNewID(t *testing.T) {
	id := NewID("rk")
	if !strings.HasPrefix(id, "rk-") || len(id) != len("rk-")+12 {
		t.Errorf("id = %q, want rk- plus 12 hex characters", id)
	}
	if NewID("rk") == id {
		t.Errorf("two ids are identical: %q", id)
	}
}

// TestDefaultIsSilentUntilSet pins why tests and library use never write: the
// process-wide logger discards until a CLI entry point installs one.
func TestDefaultIsSilentUntilSet(t *testing.T) {
	original := Default()
	t.Cleanup(func() { SetDefault(original) })
	Default().Info("nothing is written", nil)
	var buf bytes.Buffer
	SetDefault(New(&buf, LevelInfo))
	Default().Info("installed", map[string]any{"component": "test"})
	if !strings.Contains(buf.String(), `"component":"test"`) {
		t.Errorf("installed line = %q, want the field on it", buf.String())
	}
}

// TestRedactKeepsHostsAndDropsSignatures pins the redaction contract for every
// diagnostic string that reaches the event stream or a log line.
func TestRedactKeepsHostsAndDropsSignatures(t *testing.T) {
	cases := map[string]string{
		"GET https://cdn.example.test/a/b.m3u8?auth_key=SECRET&t=1: HTTP 403": "GET https://cdn.example.test/a/b.m3u8?…: HTTP 403",
		"parse http://user:pass@host.test/x.ts#frag":                          "parse http://host.test/x.ts#…",
		"plain message": "plain message",
		// Phase 2 rework: the blind spots the review reproduced.
		"HTTPS://h.test/p?auth_key=SECRET": "https://h.test/p?…",
		"rtmp://h.test/live?token=SECRET":  "rtmp://h.test/live?…",
		"//h.test/p?sign=SECRET":           "//h.test/p?…",
		"upstream rejected: token=SECRET":  "upstream rejected: token=…",
		"cookie=SECRET and Set-Cookie":     "cookie=… and Set-Cookie",
	}
	for input, want := range cases {
		if got := Redact(input); got != want {
			t.Errorf("Redact(%q) = %q, want %q", input, got, want)
		}
	}
	for _, secret := range []string{"SECRET", "user:pass", "auth_key"} {
		if strings.Contains(Redact("https://h.test/p?auth_key=SECRET"), secret) {
			t.Errorf("Redact leaked %q", secret)
		}
	}
	// Prose that only looks URL-ish must survive untouched.
	if got := Redact("see //docs for the contract"); got != "see //docs for the contract" {
		t.Errorf("Redact mangled prose: %q", got)
	}
}

// TestRedactBareKeyCoverage pins the phase 2 tail rework of the bare key=value
// credential forms: the token family (access_token / refresh_token / id_token
// and the hyphen-joined shapes) is masked like token= always was, and so are
// session, sessionid, api-key, apikey and x-amz-credential. The Bearer header
// form — a credential with no key=value shape — is masked too.
func TestRedactBareKeyCoverage(t *testing.T) {
	cases := map[string]string{
		"upstream rejected: access_token=SECRET":   "upstream rejected: access_token=…",
		"refresh_token=SECRET and id_token=SECRET": "refresh_token=… and id_token=…",
		"session=SECRET; sessionid=SECRET":         "session=…; sessionid=…",
		"api-key=SECRET and apikey=SECRET":         "api-key=… and apikey=…",
		"X-Amz-Credential=SECRET":                  "X-Amz-Credential=…",
		"x-auth-token=SECRET":                      "x-auth-token=…",
		"Authorization: Bearer SECRET":             "Authorization: Bearer …",
	}
	for input, want := range cases {
		if got := Redact(input); got != want {
			t.Errorf("Redact(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestRedactBareKeyFalsePositiveBoundary pins the deliberate boundary of the
// bare key=value match: "sign" is no longer a bare key, so prose and paths that
// only look like one keep their text (every real sign= lives in a URL query,
// which urlPattern drops entirely). A fragment-shaped protocol-relative text is
// still truncated — dropping a little diagnosis is the accepted safe direction.
func TestRedactBareKeyFalsePositiveBoundary(t *testing.T) {
	cases := map[string]string{
		"the sign= convention": "the sign= convention",
		"/docs/sign=1":         "/docs/sign=1",
		"see //docs#section":   "see //docs#…",
	}
	for input, want := range cases {
		if got := Redact(input); got != want {
			t.Errorf("Redact(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestReservedKeysAreNotOverridden pins that level/msg/time always carry the
// logger's own values: a caller field with a reserved name is preserved under
// the nested "_fields" object instead of silently replacing the line's identity
// or vanishing.
func TestReservedKeysAreNotOverridden(t *testing.T) {
	var buf bytes.Buffer
	logger := New(&buf, LevelInfo)
	logger.Info("real-msg", map[string]any{
		"level": "debug",
		"msg":   "hijack",
		"time":  "1999",
		"safe":  "kept",
	})
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, buf.String())
	}
	if line["level"] != "info" || line["msg"] != "real-msg" {
		t.Errorf("level/msg = %v/%v, want info/real-msg (reserved keys must not be overridden)", line["level"], line["msg"])
	}
	ts, ok := line["time"].(string)
	if !ok {
		t.Fatalf("time = %v, want a string", line["time"])
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Errorf("time = %q, want the real RFC3339 timestamp, not the caller's", ts)
	}
	if line["safe"] != "kept" {
		t.Errorf("safe = %v, want the caller's non-reserved field kept", line["safe"])
	}
	kept, ok := line["_fields"].(map[string]any)
	if !ok || kept["level"] != "debug" || kept["msg"] != "hijack" || kept["time"] != "1999" {
		t.Errorf("_fields = %v, want the colliding caller values preserved", line["_fields"])
	}
}

// TestReservedCollisionKeepsCallerFieldsField pins that the collision container
// is named "_fields", a name no caller field uses: a caller that has its own
// "fields" field keeps it on the line even when a reserved-key collision moves
// the colliding values into the container (the old container name overwrote it).
func TestReservedCollisionKeepsCallerFieldsField(t *testing.T) {
	var buf bytes.Buffer
	logger := New(&buf, LevelInfo)
	logger.Info("real-msg", map[string]any{
		"fields": "caller-owned",
		"level":  "debug",
	})
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, buf.String())
	}
	if line["fields"] != "caller-owned" {
		t.Errorf("fields = %v, want the caller's own field kept", line["fields"])
	}
	kept, ok := line["_fields"].(map[string]any)
	if !ok || kept["level"] != "debug" {
		t.Errorf("_fields = %v, want the colliding caller values preserved", line["_fields"])
	}
}

// TestEncodeFailedKeepsOriginalLine pins the fallback: when a field value
// cannot be encoded, the fallback line still carries the original level and
// msg — the fact is never lost with the encoding.
func TestEncodeFailedKeepsOriginalLine(t *testing.T) {
	var buf bytes.Buffer
	logger := New(&buf, LevelInfo)
	logger.Warn("playback.selected", map[string]any{"payload": make(chan int)})
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("fallback line is not JSON: %v (%q)", err, buf.String())
	}
	if line["msg"] != "log.encode_failed" || line["level"] != "error" {
		t.Errorf("msg/level = %v/%v, want log.encode_failed/error", line["msg"], line["level"])
	}
	if line["original_msg"] != "playback.selected" || line["original_level"] != "warn" {
		t.Errorf("original_msg/original_level = %v/%v, want the original line's identity", line["original_msg"], line["original_level"])
	}
	if text, ok := line["error"].(string); !ok || text == "" {
		t.Errorf("error = %v, want the encoding failure reported", line["error"])
	}
}

// TestWriteFailureIsNotSwallowed pins that a broken writer is reported once per
// failure episode on the fallback surfaces instead of every line vanishing
// silently: stderr always, stdout additionally on the first failure (the broken
// writer is often stderr itself, and then the stderr note is lost with it). The
// note carries the write error and the lost line's msg.
func TestWriteFailureIsNotSwallowed(t *testing.T) {
	origStderr, origStdout := stderr, stdout
	var note, alsoOnStdout bytes.Buffer
	stderr, stdout = &note, &alsoOnStdout
	t.Cleanup(func() { stderr, stdout = origStderr, origStdout })

	logger := New(brokenWriter{}, LevelInfo)
	logger.Info("first", nil)
	logger.Info("second", nil)
	if got := strings.Count(note.String(), "log write failed"); got != 1 {
		t.Errorf("stderr reports = %d (%q), want exactly 1 for the episode", got, note.String())
	}
	if !strings.Contains(note.String(), "writer is broken") {
		t.Errorf("stderr note = %q, want the write error on it", note.String())
	}
	if !strings.Contains(note.String(), `msg="first"`) {
		t.Errorf("stderr note = %q, want the lost line's msg on it", note.String())
	}
	if got := strings.Count(alsoOnStdout.String(), "log write failed"); got != 1 {
		t.Errorf("stdout reports = %d (%q), want exactly 1 (the first failure)", got, alsoOnStdout.String())
	}
	if !strings.Contains(alsoOnStdout.String(), `msg="first"`) {
		t.Errorf("stdout note = %q, want the lost line's msg on it", alsoOnStdout.String())
	}
}

type brokenWriter struct{}

func (brokenWriter) Write(p []byte) (int, error) { return 0, errors.New("writer is broken") }

// TestWriteFailureNotesStayOffReportStream pins the --json boundary: when stdout
// carries the machine-readable report, a write-failure note stays on stderr
// only — a plain-text line mixed into the JSON document corrupts what an
// operator or an agent is parsing. The count still advances (the note on stderr
// carries it).
func TestWriteFailureNotesStayOffReportStream(t *testing.T) {
	origStderr, origStdout := stderr, stdout
	var note, alsoOnStdout bytes.Buffer
	stderr, stdout = &note, &alsoOnStdout
	t.Cleanup(func() { stderr, stdout = origStderr, origStdout })
	SetReportStdout(true)
	t.Cleanup(func() { SetReportStdout(false) })

	logger := New(brokenWriter{}, LevelInfo)
	logger.Info("first", nil)
	if got := strings.Count(note.String(), "log write failed"); got != 1 {
		t.Errorf("stderr reports = %d (%q), want exactly 1", got, note.String())
	}
	if alsoOnStdout.Len() != 0 {
		t.Errorf("stdout note = %q, want none while stdout is the report stream", alsoOnStdout.String())
	}
}

// TestRoundCorrelation pins the round/pass context seam: EnsureRound keeps one
// id per round, a stamped context is readable by every consumer, and an
// unstamped context carries none.
func TestRoundCorrelation(t *testing.T) {
	if got := RoundFrom(context.Background()); got != "" {
		t.Errorf("RoundFrom(unstamped) = %q, want empty", got)
	}
	ctx, round := EnsureRound(context.Background())
	if round == "" || RoundFrom(ctx) != round {
		t.Errorf("EnsureRound: round = %q, ctx round = %q, want the same id", round, RoundFrom(ctx))
	}
	ctx2, round2 := EnsureRound(ctx)
	if round2 != round || ctx2 != ctx {
		t.Errorf("EnsureRound stamped twice: %q then %q, want the existing round reused", round, round2)
	}
	if _, ok := PassFrom(ctx); ok {
		t.Error("PassFrom on a pass-less context = ok, want false")
	}
	passCtx := WithPass(context.Background(), 3)
	if pass, ok := PassFrom(passCtx); !ok || pass != 3 {
		t.Errorf("PassFrom = %d/%v, want 3/true", pass, ok)
	}
}
