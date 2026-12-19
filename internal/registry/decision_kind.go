package registry

// Decision queue kinds (decision_queue.kind). This block is the single source
// of the string literals on purpose: the no_match literal
// was written twice (internal/match and internal/lifecycle) and neither place
// was in the consumer's validKinds list, so every `rk queue resolve` on a
// backlog failed with `unknown kind`. Producers and consumers now both reference
// these constants, so a rename cannot leave one side behind.
//
// KindNoMatch was added for "TMDB search produced no usable
// candidate".
const (
	KindMatchAmbiguous = "match_ambiguous"
	KindNoMatch        = "no_match"
	KindNoSource       = "no_source"
	KindScanFailed     = "scan_failed"
	KindDownloadStuck  = "download_stuck"
	// KindPlaybackUnhealthy is the playback to-do: one item per *scope* of a
	// playback failure whose class has an evidence-backed manual action (a
	// title's coordinates, one site's broken media, or a shared outage). A
	// generic "some playback failed" queue is deliberately not created.
	KindPlaybackUnhealthy = "playback_unhealthy"
)

// DecisionKinds lists every declared kind in the order decision code should
// report them. It is a copy: callers must not be able to mutate the canonical
// order.
var DecisionKinds = []string{
	KindMatchAmbiguous,
	KindNoMatch,
	KindNoSource,
	KindScanFailed,
	KindDownloadStuck,
	KindPlaybackUnhealthy,
}
