package play

// rank the measured lines. Rules are relative weights, not percentages; every
// accepted line is reported with the numbers behind its score. Hard constraints
// run first (valid playlist required; throughput below min_throughput_kbps
// refused), then order follows what is *known* before how good it looked:
// known bad < untried < measured, no failure. Real recent failures beat old
// measurements; among measured lines a recognized container beats one that
// only proved the network. Must not regress: an unmeasured line never outranks
// a measured line with no recent failure — 403-every-segment playlists must
// not beat lines that really played; unmeasured components are pessimistic
// (0.25). No measured line → best untried served, never silently "measured".

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// lineAvailability is the first ordering key: what the package knows about one
// candidate right now. It is the single place the three states are defined, so
// a cache hit and a fresh ranking cannot drift apart.
type lineAvailability int

const (
	// availabilityFailed: a real failure was observed within failure_ttl. The
	// line is served only when nothing better exists, whatever its old speed.
	availabilityFailed lineAvailability = iota
	// availabilityUnproven: no usable first-segment sample this time and no recent
	// failure — untried, the network failed, the container was unrecognizable, or
	// the sample was interrupted by a cancellation. It is unknown, not bad, and it
	// must not be confused with failed.
	availabilityUnproven
	// availabilityMeasured: the network was measured but the container was not
	// (ciphertext), so the bytes are only "probably media".
	availabilityMeasured
	// availabilityVerified: a real first segment arrived and its bytes are a
	// recognized media container. This is the strongest evidence a probe can give.
	availabilityVerified
)

// String renders the state for the structured log and the diagnostics.
func (a lineAvailability) String() string {
	switch a {
	case availabilityFailed:
		return "known_bad"
	case availabilityUnproven:
		return "unproven"
	case availabilityMeasured:
		return "measured"
	default:
		return "verified"
	}
}

// availabilityOf decides one line's group from its measurements and its
// remembered health. A recent real failure outranks a fresh first-segment sample
// on purpose: a CMS line often serves segment 1 and refuses segment 5, so the
// sample alone would keep picking the same broken line.
func availabilityOf(item lineMetrics, state lineState) lineAvailability {
	switch {
	case state.knownBad():
		return availabilityFailed
	case item.Verified:
		return availabilityVerified
	case item.Sampled:
		return availabilityMeasured
	default:
		return availabilityUnproven
	}
}

// rankedLine is one accepted candidate with its score explanation.
type rankedLine struct {
	Metrics      lineMetrics
	Score        float64
	Reasons      []string
	Failures     int
	Availability lineAvailability
}

// rankLines returns the accepted lines best-first plus the rejected ones (with
// their reason), so the caller can report why a candidate did not play.
func (s *Server) rankLines(metrics []lineMetrics) ([]rankedLine, []rankedLine) {
	rules := s.playbackRules()

	var accepted []rankedLine
	var rejected []rankedLine
	for _, item := range metrics {
		if item.Line.Endpoint.SharedID || item.Line.MirrorOf.API != "" {
			if _, eligible := s.lineConfig(item.Line); !eligible {
				item.StartupRejected = true
				item.FailureStage, item.FailureClass = failStageMatch, failClassIDSpaceUnconfirmed
				item.FailureDetail = "shared vod_id endpoint became ineligible"
			}
		}
		ranked := s.scoreLine(item, s.lineState(item.Line), rules)
		if !item.PlaylistOK {
			ranked.Reasons = []string{fmt.Sprintf("manifest unavailable (%s: %s)", item.FailureClass, item.FailureDetail)}
			rejected = append(rejected, ranked)
			continue
		}
		if item.FailureClass == failClassNotMedia {
			// The bytes are an image, a document or an error page. A valid playlist
			// cannot make that playable, so proven non-media is never served and
			// never cached — not even as the last candidate. (A network failure, an
			// unrecognized container or a cancellation stays "untried": unknown is
			// not the same as false.)
			ranked.Reasons = []string{fmt.Sprintf("segment is not media (%s)", item.FailureDetail)}
			rejected = append(rejected, ranked)
			continue
		}
		if item.StartupRejected {
			ranked.Reasons = []string{fmt.Sprintf("first segment failed verification (%s: %s)", item.FailureClass, item.FailureDetail)}
			rejected = append(rejected, ranked)
			continue
		}
		if rules.MinThroughputKBps > 0 && item.Sampled && item.ThroughputKBps < float64(rules.MinThroughputKBps) {
			ranked.Reasons = []string{fmt.Sprintf("throughput %.0f KB/s below minimum %d KB/s", item.ThroughputKBps, rules.MinThroughputKBps)}
			rejected = append(rejected, ranked)
			continue
		}
		accepted = append(accepted, ranked)
	}

	sortRanked(accepted, rules.PreferSites)
	sortRanked(rejected, rules.PreferSites)
	return accepted, rejected
}

// scoreLine builds one candidate's score, reasons and availability group. It is
// used by the fresh ranking and by the cache-hit path, so a cached line is
// reported with the same numbers a fresh selection would produce.
func (s *Server) scoreLine(item lineMetrics, state lineState, rules config.PlaybackRules) rankedLine {
	weights := rules.Weights
	targetKBps := float64(rules.TargetThroughputKBps)
	if targetKBps <= 0 {
		targetKBps = 2000
	}
	targetTTFB := rules.TargetTTFB
	if targetTTFB <= 0 {
		targetTTFB = 500_000_000 // 500ms in nanoseconds
	}

	ranked := rankedLine{
		Metrics:      item,
		Failures:     state.Failures,
		Availability: availabilityOf(item, state),
	}
	var score float64

	// Unmeasured lines get a pessimistic component, not a neutral one: an
	// unsampled line may be broken (403/HTML), and "unknown" must not look
	// like "average".
	const unmeasuredComponent = 0.25
	throughputScore := unmeasuredComponent
	if item.Sampled {
		throughputScore = clamp01(item.ThroughputKBps / targetKBps)
		ranked.Reasons = append(ranked.Reasons, fmt.Sprintf("throughput %.0f KB/s (%.2f)",
			item.ThroughputKBps, throughputScore*weights.Throughput))
	} else {
		ranked.Reasons = append(ranked.Reasons, fmt.Sprintf("throughput unmeasured, using conservative score %.2f%s",
			unmeasuredComponent, sampleReason(item)))
	}
	score += throughputScore * weights.Throughput

	ttfbScore := unmeasuredComponent
	if item.Sampled && targetTTFB > 0 {
		ttfbScore = clamp01(1 - float64(item.TTFB)/float64(targetTTFB))
		ranked.Reasons = append(ranked.Reasons, fmt.Sprintf("first byte %s (%.2f)",
			item.TTFB.Round(ttfbResolution), ttfbScore*weights.TTFB))
	}
	score += ttfbScore * weights.TTFB

	healthScore := 1.0
	if ranked.Failures > 0 {
		healthScore = clamp01(1 - float64(ranked.Failures)/2)
		ranked.Reasons = append(ranked.Reasons, fmt.Sprintf("recent failures: %d (%s, %.2f)",
			ranked.Failures, state.LastClass, healthScore*weights.Health))
	}
	score += healthScore * weights.Health

	switch {
	case item.Verified:
		ranked.Reasons = append(ranked.Reasons, "first segment media container confirmed")
	case item.EncryptedSample && item.Sampled:
		// Honest about what was measured: the body is ciphertext, so the container
		// is judged on the decrypted bytes in the segment proxy, not here.
		ranked.Reasons = append(ranked.Reasons, "speed only: encrypted segment, proxy checks container after decryption")
	}

	if bonus := s.qualityBonus(item.Line, rules); bonus > 0 {
		score += bonus
		ranked.Reasons = append(ranked.Reasons, fmt.Sprintf("line quality tag +%.2f", bonus))
	}
	if bonus, why := s.sitePreference(item.Line.Site, rules); bonus > 0 {
		score += bonus
		ranked.Reasons = append(ranked.Reasons, fmt.Sprintf("%s +%.2f", why, bonus))
	}

	ranked.Score = math.Round(score*1000) / 1000
	return ranked
}

// ttfbResolution keeps the log readable: microsecond detail is meaningless
// next to a network measurement.
const ttfbResolution = 10 * 1000 // 10ms as a time.Duration

// sampleReason renders the sample failure carried by an unmeasured line. A
// canceled sample is called canceled, not failed: the package must be able to
// tell "nobody tried this line" / "the player hung up" from "this line is broken".
func sampleReason(item lineMetrics) string {
	if item.FailureClass == "" {
		return ""
	}
	return fmt.Sprintf(" (%s: %s)", item.FailureClass, item.FailureDetail)
}

// clamp01 bounds a score component to [0,1].
func clamp01(value float64) float64 {
	switch {
	case math.IsNaN(value) || value < 0:
		return 0
	case value > 1:
		return 1
	default:
		return value
	}
}

// qualityBonus adds a small preference when the line or episode name advertises
// a quality keyword. It is capped at two keywords: the name is a hint, not a
// measurement.
func (s *Server) qualityBonus(line candidateLine, rules config.PlaybackRules) float64 {
	text := strings.ToLower(strings.TrimSpace(line.LineName) + " " + strings.TrimSpace(line.EpisodeName))
	if text == "" {
		return 0
	}
	hits := 0
	for _, keyword := range rules.QualityKeywords {
		keyword = strings.ToLower(strings.TrimSpace(keyword))
		if keyword == "" {
			continue
		}
		if strings.Contains(text, keyword) {
			hits++
		}
	}
	if hits > 2 {
		hits = 2
	}
	return float64(hits) * rules.QualityWeight
}

// sitePreference returns the tie-breaking bonus and its explanation for one
// site. Earlier entries in playback.prefer_sites win over later ones.
func (s *Server) sitePreference(site string, rules config.PlaybackRules) (float64, string) {
	for i, preferred := range rules.PreferSites {
		if strings.TrimSpace(preferred) != site {
			continue
		}
		return 0.25 / float64(i+1), fmt.Sprintf("preferred site rank %d", i+1)
	}
	return 0, ""
}

// rejectedClass names the class a request reports when every candidate was refused
// for the same concrete reason. Today that is proven non-media: "no playable line"
// would hide that the site answered with JPEG images. An empty result means the
// caller should keep its generic class.
func rejectedClass(rejected []rankedLine) string {
	if len(rejected) == 0 {
		return ""
	}
	for _, item := range rejected {
		if item.Metrics.FailureClass != failClassNotMedia {
			return ""
		}
	}
	return failClassNotMedia
}

// sortRanked orders best-first with a deterministic tail: score, then the
// operator's site preference, then site/vod/line/ep so two identical requests
// produce the same decision.
func sortRanked(lines []rankedLine, preferSites []string) {
	rank := func(site string) int {
		for i, preferred := range preferSites {
			if strings.TrimSpace(preferred) == site {
				return i
			}
		}
		return len(preferSites)
	}
	sort.SliceStable(lines, func(i, j int) bool {
		a, b := lines[i], lines[j]
		// What is known about the line beats how good it used to look: a line that
		// just failed for real is the last choice (even if an old sample was fast),
		// and an untried line is a better bet than one that is known to be failing.
		// The one rule that must not regress: an unmeasured line never outranks a
		// measured one with no recent failure.
		if a.Availability != b.Availability {
			return a.Availability > b.Availability
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if rank(a.Metrics.Line.Site) != rank(b.Metrics.Line.Site) {
			return rank(a.Metrics.Line.Site) < rank(b.Metrics.Line.Site)
		}
		if a.Metrics.Line.Site != b.Metrics.Line.Site {
			return a.Metrics.Line.Site < b.Metrics.Line.Site
		}
		if a.Metrics.Line.VodID != b.Metrics.Line.VodID {
			return a.Metrics.Line.VodID < b.Metrics.Line.VodID
		}
		return a.Metrics.Line.LineName < b.Metrics.Line.LineName
	})
}

// lineKey is the stable identity of one candidate line. It is embedded in the
// rewritten segment URLs (`ln=`), which is how a segment failure reaches the
// next playback decision without carrying any upstream URL.
//
// The components are escaped because "|" is the separator: a CMS line name such as
// "主线|高清" used to add a fifth field, so validLineKey rejected the key and the
// failure feedback for that line was silently lost. "%" is
// escaped first so a literal "%7C" in a name cannot collide with an escaped pipe.
//
// lineKey is the line identity embedded in `ln=`. Its shape is unchanged
// (site|vod|line|episode): existing playlists and the ln= parameter keep working.
func lineKey(line candidateLine) string {
	return fmt.Sprintf("%s|%d|%s|%s",
		lineKeyPart(line.Site), line.VodID, lineKeyPart(line.LineName), lineKeyPart(line.EpisodeName))
}

// lineMemoryKey is the failure-memory key of one candidate line: the ln= identity
// plus the credential-free id of the CMS endpoint that produced the line (when
// known). Two endpoints of one site key can return the same vod/line/episode with
// different CDNs and Referers, so a segment failure at one endpoint must not
// demote the other's line. A line with no recorded endpoint (a synthetic
// candidate) keeps the previous unscoped key.
func lineMemoryKey(line candidateLine) string {
	return scopedLineKey(lineKey(line), cms.EndpointToken(line.Endpoint))
}

// scopedLineKey builds the failure-memory key from the ln= identity and an
// endpoint id. The segment proxy has the endpoint id (e=, membership-validated)
// but not the candidateLine, so both sides share this function.
func scopedLineKey(ln, endpointID string) string {
	if ln == "" || endpointID == "" {
		return ln
	}
	return ln + "|" + endpointID
}

// lineKeyPart escapes the separator and the escape character itself.
func lineKeyPart(value string) string {
	value = strings.ReplaceAll(value, "%", "%25")
	return strings.ReplaceAll(value, "|", "%7C")
}

// lineKeyPartDecode reverses lineKeyPart.
func lineKeyPartDecode(value string) string {
	value = strings.ReplaceAll(value, "%7C", "|")
	return strings.ReplaceAll(value, "%25", "%")
}
