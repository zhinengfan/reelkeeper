package events

import (
	"context"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

// EndpointObservation is the payload of one source.endpoint event: the
// endpoint/stage/error-kind facts the CMS adapter's runtime health recorded,
// with the time they were observed.
//
// It is deliberately separate from source.probe: a probe is a reachability test
// (`rk source check`), while this row is what real playback/automation traffic
// saw. `rk status` reads the newest row per (site, endpoint, purpose).
//
// Endpoint is the credential-free id (the same value playback URLs carry as
// e=), never the API base or its query — the stream is delivered to webhooks.
type EndpointObservation struct {
	Site          string `json:"site"`
	Endpoint      string `json:"endpoint"`
	SharedID      bool   `json:"shared_id,omitempty"`
	OK            bool   `json:"ok"`
	Cooling       bool   `json:"cooling,omitempty"`
	CoolingUntil  int64  `json:"cooling_until,omitempty"`
	Failures      int    `json:"failures,omitempty"`
	Stage         string `json:"stage,omitempty"`
	Purpose       string `json:"purpose,omitempty"`
	Action        string `json:"action,omitempty"`
	CooldownScope string `json:"cooldown_scope,omitempty"`
	NextProbeAt   int64  `json:"next_probe_at,omitempty"`
	SoftProbeAt   int64  `json:"soft_probe_at,omitempty"`
	QueryProbeAt  int64  `json:"query_probe_at,omitempty"`
	// Egress is the credential-free token for the physical API address.
	// Its presence distinguishes an open gate from a legacy row.
	Egress string `json:"egress,omitempty"`
	// EntryEgress identifies the configured API address before redirects, so
	// status can show a gate that rejects a request before its last known hop.
	EntryEgress             string `json:"entry_egress,omitempty"`
	EgressProbeAt           int64  `json:"egress_probe_at,omitempty"`
	BackgroundEgressProbeAt int64  `json:"background_egress_probe_at,omitempty"`
	// Pointer fields: the entry-level (configured API address) egress deadlines
	// one observation recorded. NULL = the row recorded no entry-level deadline,
	// and the status does not derive the entry view from it. A present value is
	// the recorded deadline; an explicit zero means the entry gate is open now
	// and clears any prior deadline. The distinction is data — recorded vs not
	// recorded — never row age.
	EntryEgressProbeAt           *int64 `json:"entry_egress_probe_at,omitempty"`
	EntryBackgroundEgressProbeAt *int64 `json:"entry_background_egress_probe_at,omitempty"`
	// Kind is the CMS error kind (access_denied/rate_limited/upstream_failed/
	// network/timeout/protocol/id_mismatch), empty after a success.
	Kind  string `json:"kind,omitempty"`
	Error string `json:"error,omitempty"`
	// Revoked marks a shared_id endpoint that a detail reply proved to be in
	// another vod_id space.
	Revoked bool `json:"id_space_revoked,omitempty"`
	// At is when the observation was made (filled when zero).
	At int64 `json:"at"`
	// ObservationOrder is assigned before the observation leaves the CMS lock.
	ObservationOrder int64 `json:"observation_order,string,omitempty"`
}

// RecordEndpointObservation appends one source.endpoint event. It is
// best-effort like RecordSourceProbe: the playback/automation request already
// happened, so a database problem must not turn into a playback failure.
// Callers log the returned error.
func RecordEndpointObservation(ctx context.Context, st *store.Store, obs EndpointObservation) error {
	if st == nil {
		return fmt.Errorf("record endpoint observation %q: nil store", obs.Site)
	}
	if obs.Site == "" || obs.Endpoint == "" {
		return fmt.Errorf("record endpoint observation: site and endpoint are required")
	}
	if obs.At == 0 {
		obs.At = time.Now().Unix()
	}
	if err := st.AppendEvent(ctx, TopicSourceEndpoint, obs); err != nil {
		return fmt.Errorf("record endpoint observation %q/%s: %w", obs.Site, obs.Endpoint, err)
	}
	return nil
}
