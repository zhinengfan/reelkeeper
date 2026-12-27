// Package log is ReelKeeper's structured logging seam (minimal observability).
// One call writes one JSON object per line, so an operator or an agent can grep
// and jq the operational trace: the event table stays the durable copy of the
// facts, the log is how a round is reconstructed while it is still running.
// Extracted from internal/play (machine-readable lines, a request id tying a
// line to an event row, signed-URL redaction); deliberately thin — standard
// library only, one mutex, one writer, no third-party dependency. Round
// correlation: one orchestration round stamps a round id into its context
// (WithRound / EnsureRound); every line written during the round carries it, so
// a round is reconstructable from the log alone; the ids carry no authority.
package log

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"
)

// Reserved keys: the logger always owns these three on a line. A caller field
// with one of these names never replaces them; its value is kept under the
// nested "_fields" object instead of being silently dropped. The container is
// deliberately named "_fields" — no caller field uses that name, so a caller
// that has its own "fields" field keeps it on the line whether or not a
// collision happens.
const (
	reservedLevel = "level"
	reservedMsg   = "msg"
	reservedTime  = "time"
)

// Level ranks log lines. A logger writes a line when level >= its own level.
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

// String is the wire form of the level ("debug" / "info" / "warn" / "error").
func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "debug"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	default:
		return "info"
	}
}

// Logger writes one JSON object per line to one writer. The zero value is not
// usable; build one with New. It is safe for concurrent use.
type Logger struct {
	w                  io.Writer
	level              Level
	mu                 sync.Mutex
	permissionWarnings sync.Map
	// writeFails counts consecutive write failures since the last success,
	// soft-capped so it cannot wrap around on a 32-bit build. It exists so a
	// broken writer is reported once per episode instead of every line
	// vanishing silently (see write).
	writeFails int
}

// New returns a Logger writing to w, keeping lines at or above level.
func New(w io.Writer, level Level) *Logger {
	return &Logger{w: w, level: level}
}

// Enabled reports whether level would be written. Callers use it to skip
// building expensive field maps for lines nobody will read.
func (l *Logger) Enabled(level Level) bool {
	return l != nil && level >= l.level
}

// Log writes one line: the fields, then level, msg and time. json.Marshal
// sorts map keys, so two identical calls produce byte-identical lines.
// level/msg/time are reserved: a caller field with one of those names never
// replaces them — its value is preserved under a nested "_fields" object rather
// than silently dropped. When a field value cannot be encoded, a plain error
// line is written instead that still carries the original level and msg — the
// fact is never lost with the encoding.
func (l *Logger) Log(level Level, msg string, fields map[string]any) {
	if l == nil || l.w == nil || level < l.level {
		return
	}
	line := make(map[string]any, len(fields)+4)
	collisions := 0
	for k, v := range fields {
		if k == reservedLevel || k == reservedMsg || k == reservedTime {
			collisions++
			continue
		}
		line[k] = v
	}
	line["level"] = level.String()
	line["msg"] = msg
	line["time"] = time.Now().Format(time.RFC3339)
	if collisions > 0 {
		// The colliding caller values are kept instead of dropped: the line
		// keeps its own identity, and the caller's intent stays readable. The
		// container name cannot collide with a caller field: "_fields" is not
		// a name callers use (and the old "fields" name overwrote a caller's
		// own "fields" field only when a collision happened).
		kept := make(map[string]any, collisions)
		for k, v := range fields {
			if k == reservedLevel || k == reservedMsg || k == reservedTime {
				kept[k] = v
			}
		}
		line["_fields"] = kept
	}
	body, err := json.Marshal(line)
	if err != nil {
		body = encodeFailed(level, msg, err)
	}
	l.write(body, msg)
}

// encodeFailed builds the fallback line for a value the encoder refuses: the
// failure itself is reported at error level, and the original level/msg travel
// with it (original_level/original_msg) so the fact survives the encoder.
// Every value here is a string, so this map cannot fail to marshal; the
// literal line is only a guard for an encoder that is broken beyond reason.
func encodeFailed(level Level, msg string, err error) []byte {
	fallback := map[string]any{
		"level":          LevelError.String(),
		"msg":            "log.encode_failed",
		"time":           time.Now().Format(time.RFC3339),
		"error":          err.Error(),
		"original_level": level.String(),
		"original_msg":   msg,
	}
	body, marshalErr := json.Marshal(fallback)
	if marshalErr != nil {
		return []byte(`{"level":"error","msg":"log.encode_failed"}`)
	}
	return body
}

// stderr and stdout are the fallback surfaces for write-failure notes: when the
// logger's own writer is broken, the note goes here instead of vanishing. The
// first failure of an episode is reported on both, because the broken writer is
// often stderr itself (a closed pipe, a systemd/journal restart) and then the
// note on stderr is lost with it — unless stdout is the machine-readable report
// stream (see SetReportStdout), where a plain-text note would corrupt the JSON
// an operator or an agent is parsing. They are variables so tests can capture
// the notes; production always writes to os.Stderr / os.Stdout.
var (
	stderr io.Writer = os.Stderr
	stdout io.Writer = os.Stdout
)

// reportStdoutMu guards reportStdout, set once by the CLI entry before any
// round runs.
var (
	reportStdoutMu sync.Mutex
	reportStdout   bool
)

// SetReportStdout marks stdout as the machine-readable report stream (the CLI
// --json mode). Write-failure notes then stay on stderr only: a plain-text note
// mixed into the JSON document corrupts the one thing being parsed. The default
// (false) keeps the stdout fallback, which exists for the broken-stderr case.
func SetReportStdout(on bool) {
	reportStdoutMu.Lock()
	defer reportStdoutMu.Unlock()
	reportStdout = on
}

// ReportStdout reports whether stdout is currently the machine-readable report
// stream (see SetReportStdout). write() consults it to keep write-failure notes
// off the JSON document; the CLI entry sets it from --json.
func ReportStdout() bool {
	reportStdoutMu.Lock()
	defer reportStdoutMu.Unlock()
	return reportStdout
}

// write emits one already-encoded line. A failing writer is counted and
// reported instead of swallowed: the first failure of an episode says so on
// stderr (and on stdout as well, unless stdout carries the machine-readable
// report — see SetReportStdout), and every 100th failure after that, so a
// permanently broken writer cannot spam), and the first success resets the
// count. The note carries the lost line's msg, so an operator can tell which
// fact did not make it to the log. The line itself is written exactly once — it
// is never retried. The failure count has a soft cap so it can never wrap
// around on a 32-bit build; past the cap the episode is still reported on its
// first failure, it just stops counting further.
func (l *Logger) write(body []byte, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.w.Write(append(body, '\n')); err != nil {
		if l.writeFails < 1<<30 {
			l.writeFails++
		}
		if l.writeFails == 1 || l.writeFails%100 == 0 {
			note := fmt.Sprintf("rklog: log write failed (%d consecutive): %v; lost line msg=%q\n", l.writeFails, err, msg)
			fmt.Fprint(stderr, note)
			if l.writeFails == 1 && !ReportStdout() {
				fmt.Fprint(stdout, note)
			}
		}
		return
	}
	l.writeFails = 0
}

// Round correlation: the id of one orchestration round and the pass index
// inside it, carried on the context so every consumer that logs during the
// round can stamp the same identifiers without threading them through every
// call signature.
type ctxRoundKey struct{}
type ctxPassKey struct{}

// WithRound returns ctx carrying the round id. An empty id leaves ctx as it
// was.
func WithRound(ctx context.Context, round string) context.Context {
	if round == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxRoundKey{}, round)
}

// RoundFrom returns the round id ctx carries, or "" when the context carries
// no round (a manual single-step call, a test, a library embed).
func RoundFrom(ctx context.Context) string {
	round, _ := ctx.Value(ctxRoundKey{}).(string)
	return round
}

// EnsureRound returns ctx carrying a fresh round id when none is present yet,
// and the id either way. The entry points of a round call it once so nested
// calls (pipeline → engine → download) share one id.
func EnsureRound(ctx context.Context) (context.Context, string) {
	if round := RoundFrom(ctx); round != "" {
		return ctx, round
	}
	round := NewID("round")
	return WithRound(ctx, round), round
}

// WithPass returns ctx carrying the pass index inside one round (one
// AdvanceAll pass). Negative or zero values are meaningful: the first pass is
// 0.
func WithPass(ctx context.Context, pass int) context.Context {
	return context.WithValue(ctx, ctxPassKey{}, pass)
}

// PassFrom returns the pass index ctx carries, and whether one was set.
func PassFrom(ctx context.Context) (int, bool) {
	pass, ok := ctx.Value(ctxPassKey{}).(int)
	return pass, ok
}

// Debug / Info / Warn / Error are level shortcuts around Log.
func (l *Logger) Debug(msg string, fields map[string]any) { l.Log(LevelDebug, msg, fields) }
func (l *Logger) Info(msg string, fields map[string]any)  { l.Log(LevelInfo, msg, fields) }
func (l *Logger) Warn(msg string, fields map[string]any)  { l.Log(LevelWarn, msg, fields) }
func (l *Logger) Error(msg string, fields map[string]any) { l.Log(LevelError, msg, fields) }

// WarnDocumentPermissions permits the usual read-only sharing of YAML and the live registry.
func WarnDocumentPermissions(area string, mode os.FileMode) {
	if mode.Perm()&^0644 != 0 {
		WarnPermissions(area, mode)
	}
}

// WarnPermissions groups private data warnings by purpose and mode. Never pass
// a path or a credential reference as the purpose.
func WarnPermissions(area string, mode os.FileMode) {
	recommended, kind := os.FileMode(0600), "file"
	if mode.IsDir() {
		recommended, kind = 0700, "directory"
	}
	if mode.Perm()&^recommended == 0 {
		return
	}
	l := Default()
	if !l.Enabled(LevelWarn) {
		return
	}
	key := struct {
		area string
		mode os.FileMode
	}{area, mode.Perm() | mode&os.ModeDir}
	if _, seen := l.permissionWarnings.LoadOrStore(key, struct{}{}); seen {
		return
	}
	warning := "Owner execute permission is set on a data file"
	if mode.Perm()&0077 != 0 {
		warning = "Group or other users have access permissions. Check that sharing is intentional"
	}
	l.Warn("storage.permissions", map[string]any{
		"area": area, "kind": kind, "mode": fmt.Sprintf("%04o", mode.Perm()),
		"recommended_mode": fmt.Sprintf("%04o", recommended), "warning": warning,
	})
}

// Payload converts a JSON-shaped value (struct or map) into the field map of a
// log line. It is what the playback records use: one payload stays one shape
// in the event stream and in the log.
func Payload(value any) (map[string]any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

// NewID returns a short random id ("rk-" + 12 hex characters, or a nanosecond
// fallback when the reader fails). The id carries no authority; it only
// correlates a log line with an event row or a request.
func NewID(prefix string) string {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return prefix + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return prefix + "-" + hex.EncodeToString(raw[:])
}

// default is the process-wide logger packages use when no logger is injected
// (store schema lines and the CLI wiring). It is silent until a CLI entry
// point calls SetDefault, so tests and library use never write to an operator's
// terminal by surprise.
var (
	defaultMu     sync.RWMutex
	defaultLogger = New(io.Discard, LevelInfo)
)

// Default returns the current process-wide logger.
func Default() *Logger {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultLogger
}

// SetDefault installs the process-wide logger. A nil logger resets it to the
// silent default.
func SetDefault(l *Logger) {
	if l == nil {
		l = New(io.Discard, LevelInfo)
	}
	defaultMu.Lock()
	defer defaultMu.Unlock()
	defaultLogger = l
}
