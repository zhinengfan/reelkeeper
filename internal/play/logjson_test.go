package play

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

// TestLogJSONKeepsNonObjectPayloads pins the phase 2 rework fallback: a
// payload that is not a JSON object (array/scalar) keeps its fact as a raw
// "payload" string instead of degrading the whole line to encode_failed; a
// value that cannot be encoded at all still reports the encoder failure with
// the originating event name.
func TestLogJSONKeepsNonObjectPayloads(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{Logger: rklog.New(&buf, rklog.LevelInfo)}

	s.logJSON("playback.selected", []string{"a", "b"})
	line := onePlayLogLine(t, &buf)
	if line["msg"] != "playback.selected" {
		t.Errorf("msg = %v, want playback.selected (the fact keeps its event name)", line["msg"])
	}
	if line["payload"] != `["a","b"]` {
		t.Errorf("payload = %v, want the raw value as a string", line["payload"])
	}

	buf.Reset()
	s.logJSON("playback.failed", make(chan int))
	line = onePlayLogLine(t, &buf)
	if line["msg"] != "log.encode_failed" {
		t.Errorf("msg = %v, want log.encode_failed for a value that cannot encode", line["msg"])
	}
	if line["event"] != "playback.failed" {
		t.Errorf("event = %v, want the originating event name", line["event"])
	}
}

// TestLogJSONRedactsAndBoundsRawFallback pins that the non-object fallback does
// not become a plaintext escape hatch: the raw "payload" string passes through
// Redact, so a signed URL inside an array payload is masked, and a huge payload
// is bounded by the redaction length cap instead of landing whole in the log.
func TestLogJSONRedactsAndBoundsRawFallback(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{Logger: rklog.New(&buf, rklog.LevelInfo)}

	s.logJSON("playback.selected", []string{"GET https://cdn.example.test/a.m3u8?auth_key=SECRET"})
	line := onePlayLogLine(t, &buf)
	payload, ok := line["payload"].(string)
	if !ok {
		t.Fatalf("payload = %v, want the raw value as a string", line["payload"])
	}
	if strings.Contains(payload, "SECRET") || strings.Contains(payload, "auth_key") {
		t.Errorf("payload = %q, want the signed URL redacted", payload)
	}
	if !strings.Contains(payload, "https://cdn.example.test/a.m3u8?…") {
		t.Errorf("payload = %q, want the redacted URL shape kept", payload)
	}

	buf.Reset()
	huge := strings.Repeat("x", 2000)
	s.logJSON("playback.selected", []string{huge})
	line = onePlayLogLine(t, &buf)
	payload, ok = line["payload"].(string)
	if !ok {
		t.Fatalf("payload = %v, want the raw value as a string", line["payload"])
	}
	if runes := len([]rune(payload)); runes > 401 || !strings.HasSuffix(payload, "…") {
		t.Errorf("payload = %d runes (suffix %q), want the redaction cap: 400 runes + ellipsis",
			runes, payload[max(0, len(payload)-4):])
	}
}

// onePlayLogLine decodes the single JSON line a test expects in the buffer.
func onePlayLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want exactly 1: %v", len(lines), lines)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, lines[0])
	}
	return line
}
