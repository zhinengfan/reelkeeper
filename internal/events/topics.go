// Package events implements the L3 lifecycle layer of ReelKeeper: an
// append-only event stream plus HTTP webhook delivery.
//
// The platform emits events and knows nothing about the systems that consume
// them: no IM adapter, no vendor SDK. A subscriber is a URL plus a topic
// filter; delivery is best-effort and never blocks the lifecycle transition
// that produced the event.
package events

import "strings"

// Topic names. Title topics follow "title.<state in lower case>", so every
// transition has exactly one stable name.
const (
	TopicTitleDiscovered   = "title.discovered"
	TopicTitleMatched      = "title.matched"
	TopicTitleSourced      = "title.sourced"
	TopicTitleMaterialized = "title.materialized"
	TopicTitleAvailable    = "title.available"
	TopicTitleWatching     = "title.watching"
	TopicTitleFinished     = "title.finished"
	TopicTitleDropped      = "title.dropped"
	TopicTitleStale        = "title.stale"
	TopicTitlePruned       = "title.pruned"
	TopicTitleFailed       = "title.failed"

	// TopicEpisodeMaterialized is one episode written into the media library.
	TopicEpisodeMaterialized = "episode.materialized"
	// TopicSourceEndpoint is one CMS endpoint observation recorded by the
	// runtime health (failure that started/extended a cooldown, or a recovery).
	// It carries endpoint/stage/error-kind/at so `rk status` can show the last
	// observation and its time; `rk source check` keeps writing source.probe
	// (reachability) separately.
	TopicSourceEndpoint = "source.endpoint"
	// TopicSourceProbe is one source probe result, successful or not
	// `rk status` reads the newest row per site instead of
	// guessing, and `rk source check` is the only producer.
	TopicSourceProbe = "source.probe"
	// TopicAutomationRun closes one `rk auto` round. Its payload
	// carries the duration and the per-step counts.
	TopicAutomationRun = "automation.run"
	// TopicArtifactMissing records that `rk doctor` found an artifact row whose
	// file is not on disk. The state change itself is still the
	// title.stale event written by store.TransitionTitle; this row carries the
	// reason (artifact id, path, from/to) that the transition payload cannot.
	TopicArtifactMissing = "artifact.missing"
	// TopicArtifactVerifyFailed records one failed re-verification of an
	// existing artifact. `rk artifact verify --apply` leaves
	// artifact.verified_at untouched on failure, so this row is the only place
	// the reason survives: the payload carries the artifact id, path, kind, ep
	// and one of the failure classes (loopback / http_4xx / http_5xx /
	// bad_manifest / timeout / unreachable / unreadable).
	// Success is deliberately not an event: artifact.verified_at is the fact.
	TopicArtifactVerifyFailed = "artifact.verify_failed"
	// TopicUserWatching is a watch-progress update synced from 飞牛.
	TopicUserWatching = "user.watching"
	// TopicPlayFailed records one playback request that produced no playable
	// line. Its payload carries the request id, the work/episode
	// identity, the failing stage and class, and each site's reason — never an
	// upstream URL (playlists are signed). A successful playback writes no
	// event: the selected line is a structured log line, not durable state.
	TopicPlayFailed = "play.failed"
	// TopicWebhookFailed records a delivery that exhausted its retries. It is
	// written to the event stream but never delivered to webhooks itself, so a
	// broken endpoint cannot create an endless failure loop.
	TopicWebhookFailed = "webhook.failed"

	// TopicAll is the wildcard that selects every topic.
	TopicAll = "*"
)

// MatchTopic reports whether an event topic is selected by a subscription
// pattern. Only two forms are defined:
//
//	"*"         selects every topic
//	"prefix.*"  selects every topic starting with "prefix."
//	anything else is an exact match
//
// The trailing dot is significant: "title.*" matches "title.available" but
// not "subtitle.available", and "title.*" does not match the bare "title".
func MatchTopic(pattern, topic string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == TopicAll {
		return true
	}
	if strings.HasSuffix(pattern, ".*") {
		prefix := strings.TrimSuffix(pattern, "*") // Keep the dot.
		return strings.HasPrefix(topic, prefix)
	}
	return pattern == topic
}
