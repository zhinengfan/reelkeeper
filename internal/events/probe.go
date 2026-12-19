package events

import (
	"context"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

// SourceProbe is the payload of one source.probe event.
//
// Probe results used to exist only in the `rk source check` process memory, so
// `rk status` could never show a real last_probe. Recording them in the event
// stream needs no new table: the stream is already the durable trace and its
// schema is shared with other event producers.
//
// Kind is the same vocabulary `rk source check` prints: cms, bt-indexer,
// bt-downloader, pan-search, pan-mount.
type SourceProbe struct {
	Site      string `json:"site"`
	Kind      string `json:"kind"`
	URL       string `json:"url,omitempty"`
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Error     string `json:"error,omitempty"`
	// At is filled by RecordSourceProbe so `rk status` can show when the probe
	// ran even though the event row has its own timestamp.
	At int64 `json:"at"`
}

// RecordSourceProbe appends one source.probe event. An empty site is rejected:
// a probe that cannot be attributed to a configured site is useless to status.
//
// The call is best-effort by design — the probe itself already succeeded or
// failed independently, and `rk source check` must not turn a database problem
// into a check failure. Callers surface the error as a warning.
func RecordSourceProbe(ctx context.Context, st *store.Store, probe SourceProbe) error {
	if st == nil {
		return fmt.Errorf("record source probe %q: nil store", probe.Site)
	}
	if probe.Site == "" {
		return fmt.Errorf("record source probe: empty site")
	}
	if probe.At == 0 {
		probe.At = time.Now().Unix()
	}
	if err := st.AppendEvent(ctx, TopicSourceProbe, probe); err != nil {
		return fmt.Errorf("record source probe %q: %w", probe.Site, err)
	}
	return nil
}
