package play

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

const (
	stopReasonQuorum       = "quorum"
	stopReasonBudget       = "budget"
	stopReasonAllAttempted = "all_attempted"
	stopReasonCache        = "cache"
	DefaultSettleWindow    = 275 * time.Millisecond
	DefaultVerifiedQuorum  = 2
)

type selectionDiagnostics struct {
	StopReason     string   `json:"stop_reason,omitempty"`
	NotAttempted   []string `json:"not_attempted,omitempty"`
	CanceledProbes []string `json:"canceled_probes,omitempty"`
	VerifiedQuorum int      `json:"verified_quorum,omitempty"`
	SettleMS       int64    `json:"settle_ms,omitempty"`
}

func probeIdentity(line candidateLine) string {
	return line.Site + "\x00" + cms.EndpointToken(line.Endpoint) + "\x00" + line.URL
}

func isExplicitM3U8(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(parsed.Path), ".m3u8")
}

// orderCandidates keeps each site+vod+episode group deterministic, preferring
// lines without recent failure, then explicit HLS, then the original stable
// order. Unrelated sites retain their own first-round opportunity.
func orderCandidates(lines []candidateLine, failed func(candidateLine) bool) []candidateLine {
	out := append([]candidateLine(nil), lines...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Site != b.Site {
			return a.Site < b.Site
		}
		if failed != nil {
			aFailed, bFailed := failed(a), failed(b)
			if aFailed != bFailed {
				return !aFailed
			}
		}
		if isExplicitM3U8(a.URL) != isExplicitM3U8(b.URL) {
			return isExplicitM3U8(a.URL)
		}
		if a.VodID != b.VodID {
			return a.VodID < b.VodID
		}
		if episodeKey(a) != episodeKey(b) {
			return episodeKey(a) < episodeKey(b)
		}
		return false
	})
	return out
}

// fairSchedule returns one candidate per station first, then rotates stations.
// Callers filter and deduplicate before invoking it and truncate afterwards.
func fairSchedule(lines []candidateLine) []candidateLine {
	return fairScheduleOrdered(orderCandidates(lines, nil))
}

func fairScheduleOrdered(ordered []candidateLine) []candidateLine {
	bySite := make(map[string][]candidateLine)
	var sites []string
	for _, line := range ordered {
		if _, seen := bySite[line.Site]; !seen {
			sites = append(sites, line.Site)
		}
		bySite[line.Site] = append(bySite[line.Site], line)
	}
	out := make([]candidateLine, 0, len(ordered))
	for round := 0; ; round++ {
		progress := false
		for _, site := range sites {
			if round >= len(bySite[site]) {
				continue
			}
			progress = true
			out = append(out, bySite[site][round])
		}
		if !progress {
			return out
		}
	}
}

func episodeKey(line candidateLine) string {
	if line.Episode > 0 {
		return fmt.Sprintf("%s\x00%d\x00%d", line.Site, line.VodID, line.Episode)
	}
	return fmt.Sprintf("%s\x00%d\x00%s", line.Site, line.VodID, line.EpisodeName)
}

func filterCandidates(lines []candidateLine) []candidateLine {
	primary, _ := splitCandidatePool(lines)
	return primary
}

func splitCandidatePool(lines []candidateLine) (primary, fallback []candidateLine) {
	// One explicit HLS address suppresses parser-page candidates for the same
	// site+vod+episode. Sites without explicit HLS retain the bounded fallback.
	explicit := make(map[string]bool)
	for _, line := range lines {
		if isHTTPURL(line.URL) && isExplicitM3U8(line.URL) {
			explicit[episodeKey(line)] = true
		}
	}
	primary = make([]candidateLine, 0, len(lines))
	for _, line := range lines {
		if !isHTTPURL(line.URL) {
			continue
		}
		if explicit[episodeKey(line)] && !isExplicitM3U8(line.URL) {
			fallback = append(fallback, line)
			continue
		}
		primary = append(primary, line)
	}
	return dedupeLines(primary), dedupeLines(fallback)
}

func prepareCandidates(lines []candidateLine, limit int) ([]candidateLine, int) {
	filtered := filterCandidates(lines)
	considered := len(filtered)
	filtered = fairSchedule(filtered)
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered, considered
}

// prepareCandidatePool keeps the post-filter, post-dedupe candidates that were
// omitted by MaxCandidates so diagnostics can name them as not_attempted.
func (s *Server) prepareCandidatePool(lines []candidateLine, limit int) (selected []candidateLine, considered int, omitted, fallback []candidateLine) {
	filtered, fallback := splitCandidatePool(lines)
	considered = len(filtered)
	ordered := orderCandidates(filtered, func(line candidateLine) bool {
		return s.lineState(line).Failures > 0
	})
	ordered = fairScheduleOrdered(ordered)
	selected = ordered
	if limit > 0 && len(ordered) > limit {
		selected, omitted = ordered[:limit], ordered[limit:]
	}
	return selected, considered, omitted, fallback
}

func candidateLabel(line candidateLine) string {
	label := line.Site + "/" + cms.EndpointToken(line.Endpoint)
	if line.VodID > 0 {
		label += fmt.Sprintf("/vod=%d", line.VodID)
	}
	if line.LineName != "" {
		label += "/" + line.LineName
	}
	return label
}

func goodEnough(metrics lineMetrics, state lineState, rules config.PlaybackRules) bool {
	return metrics.Sampled && metrics.Verified && metrics.PlaylistOK &&
		metrics.FailureClass == "" && state.Failures == 0 &&
		metrics.TTFB <= rules.TargetTTFB && metrics.ThroughputKBps >= float64(rules.TargetThroughputKBps)
}

func firstSegmentOrigin(metrics lineMetrics) string {
	raw := metrics.FirstSegmentURL
	if raw == "" && metrics.Playlist != nil && len(metrics.Playlist.Segments) > 0 {
		raw = metrics.Playlist.Segments[0].URI
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Scheme + "://" + parsed.Host)
}

func verifiedQuorumCount(metrics []lineMetrics, states map[string]lineState, rules config.PlaybackRules, singleSiteSupply bool) int {
	var good []lineMetrics
	for _, item := range metrics {
		if goodEnough(item, states[lineMemoryKey(item.Line)], rules) {
			good = append(good, item)
		}
	}
	for i := 0; i < len(good); i++ {
		for j := i + 1; j < len(good); j++ {
			a, b := good[i], good[j]
			if a.Line.Site != b.Line.Site {
				aOrigin, bOrigin := firstSegmentOrigin(a), firstSegmentOrigin(b)
				if aOrigin != "" && bOrigin != "" && aOrigin != bOrigin {
					return 2
				}
				continue
			}
			// Only a candidate pool supplied by one site may form quorum from
			// same-site candidates, and the endpoint+URL pair must be distinct.
			if singleSiteSupply && (cms.EndpointToken(a.Line.Endpoint) != cms.EndpointToken(b.Line.Endpoint) || a.Line.URL != b.Line.URL) {
				return 2
			}
		}
	}
	return 0
}

type candidateBatch struct {
	lines, omitted []candidateLine
	considered     int
}

func (s *Server) candidateBatches(lines []candidateLine, limit int) []candidateBatch {
	primary, count, omitted, fallback := s.prepareCandidatePool(lines, limit)
	batches := []candidateBatch{{primary, omitted, count}}
	if remaining := limit - len(primary); remaining > 0 && len(fallback) > 0 {
		extra, n, skipped, _ := s.prepareCandidatePool(fallback, remaining)
		batches = append(batches, candidateBatch{extra, skipped, n})
	}
	return batches
}
