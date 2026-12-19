package play

// The cache hit is a choice, not a replay. The selection cache used to remember the single winning
// line and serve it for playback.cache_ttl; a playlist answering 200 says nothing about the segments
// behind it, so when a line refused segment requests every click inside the TTL went back to the
// same dead line — the failure memory was recorded but the cache-hit path never consulted it. Two
// changes make the hit path judge a candidate the same way a fresh request does: one entry remembers
// a bounded list of usable lines (winner plus runners-up, at most maxRetainedLines), and the list is
// walked with the same availability rule the ranking uses (availabilityOf: recent real failure <
// untried < measured), so a just-failed line is skipped and the runner-up is served — without
// re-searching every site. What a hit still never does is serve a remembered URL blindly: the
// playlist is re-fetched and parsed first, because CMS addresses expire.

import (
	"context"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// rememberSelection turns the accepted lines of one fresh request into cache
// material: the winner first, then up to maxRetainedLines-1 runners-up. Lines
// without a verified playlist are dropped — they are not alternatives, they are
// diagnostics.
func rememberSelection(accepted []rankedLine) cacheEntry {
	lines := make([]cachedLine, 0, maxRetainedLines)
	for _, item := range accepted {
		if len(lines) >= maxRetainedLines {
			break
		}
		if !item.Metrics.PlaylistOK || item.Metrics.PlaylistURL == "" {
			continue
		}
		lines = append(lines, cachedLine{
			Line:           item.Metrics.Line,
			Sampled:        item.Metrics.Sampled,
			Verified:       item.Metrics.Verified,
			ThroughputKBps: item.Metrics.ThroughputKBps,
			TTFB:           item.Metrics.TTFB,
		})
	}
	return cacheEntry{Lines: lines}
}

// cachedMetrics rebuilds the measurement view of one remembered line, so the
// cache hit is scored and explained by the same code as a fresh candidate.
func cachedMetrics(line cachedLine) lineMetrics {
	return lineMetrics{
		Line:           line.Line,
		PlaylistOK:     true,
		PlaylistURL:    line.Line.URL,
		Sampled:        line.Sampled,
		Verified:       line.Verified,
		ThroughputKBps: line.ThroughputKBps,
		TTFB:           line.TTFB,
	}
}

type failedCacheProbe struct {
	metrics lineMetrics
	failure *siteFailure
}

// cachedPick is the outcome of judging one cache entry.
type cachedPick struct {
	Line         cachedLine
	Playlist     *Playlist
	Next         int
	FailedProbes []failedCacheProbe
	Failures     []*siteFailure
	// Notes are the human-readable reasons the earlier lines were skipped; they
	// reach the structured selection log, so the choice is auditable afterwards.
	Notes []string
}

// pickCachedLine walks a cache entry and returns the first remembered line that
// is still available, together with the playlist to serve and the reasons the
// earlier ones were skipped.
//
// The three checks are the ones a fresh selection would apply to the same
// candidate, in the same order:
//
//  1. the site is still enabled (a cache must never keep a closed site alive);
//  2. the failure memory does not call the line known-bad — a real, recent
//     segment failure beats the speed measured when the entry was written;
//  3. the playlist still fetches and parses (CMS addresses expire), and a
//     line obtained through sibling failover still verifies its first segment.
//
// A nil Playlist means the caller proceeds with full selection.
func (s *Server) pickCachedLine(ctx context.Context, entry cacheEntry, rules config.PlaybackRules, target startupTarget) cachedPick {
	pick := cachedPick{Notes: make([]string, 0, len(entry.Lines))}
	for i, item := range entry.Lines {
		if ctx.Err() != nil {
			break
		}
		cfg, enabled := s.lineConfig(item.Line)
		if !enabled {
			pick.Notes = append(pick.Notes, fmt.Sprintf("%s site or endpoint unavailable, skipping cached line", item.Line.Site))
			continue
		}
		metrics := cachedMetrics(item)
		state := s.lineState(item.Line)
		if availabilityOf(metrics, state) == availabilityFailed {
			// The playlist may still be fine; the segments are not. This is the
			// case the cache used to replay: skip the line and try the next one.
			pick.Notes = append(pick.Notes, fmt.Sprintf("%s/vod=%d/%s had %d recent playback failures (%s), trying fallback",
				item.Line.Site, item.Line.VodID, item.Line.LineName, state.Failures, state.LastClass))
			continue
		}
		site, _ := s.siteConfig(item.Line.Site)
		if item.Line.MirrorOf.API != "" || item.Line.VodID > 0 && len(s.cmsClient(site).SharedIDSiblings(item.Line.Endpoint)) > 0 {
			sample, _ := s.probeStartup(ctx, cfg, target, item.Line)
			probe := requireMirrorSample(sample)
			var failure *siteFailure
			if probe.FailureStage == failStageProbe && refreshPlaylistStatus(probe.FailureStatus) {
				s.forgetPlaylist(item.Line)
			}
			if probe.FailureClass != "" {
				failure = &siteFailure{
					Site: item.Line.Site, Endpoint: cms.EndpointToken(item.Line.Endpoint),
					VodID: item.Line.VodID, Line: item.Line.LineName, LineAmbiguous: item.Line.LineAmbiguous,
					Stage: probe.FailureStage, Class: probe.FailureClass, Detail: probe.FailureDetail,
					Kind: probe.FailureKind, Status: probe.FailureStatus,
				}
				pick.Failures = append(pick.Failures, failure)
			}
			if _, eligible := s.lineConfig(item.Line); !eligible {
				endpoint := item.Line.Endpoint
				if source := item.Line.MirrorOf; source.API != "" && !s.cmsClient(site).CanReplayID(source) {
					endpoint = source
				}
				pick.Failures = append(pick.Failures, &siteFailure{
					Site: item.Line.Site, Endpoint: cms.EndpointToken(endpoint), VodID: item.Line.VodID,
					Stage: failStageMatch, Class: failClassIDSpaceUnconfirmed, Detail: "shared vod_id endpoint became ineligible during startup probe",
				})
				pick.Notes = append(pick.Notes, fmt.Sprintf("%s/vod=%d/%s endpoint became ineligible during probe",
					item.Line.Site, item.Line.VodID, item.Line.LineName))
				continue
			}
			if probe.PlaylistOK && !probe.StartupRejected && !startupMediaFailed(probe) && ctx.Err() == nil {
				pick.Line, pick.Playlist = item, probe.Playlist
				pick.Next = i + 1
				return pick
			}
			pick.Notes = append(pick.Notes, fmt.Sprintf("%s/vod=%d/%s startup probe failed (%s)",
				item.Line.Site, item.Line.VodID, item.Line.LineName, probe.FailureClass))
			// A fresh search can find this URL directly. Reuse the measurement,
			// with eligibility determined by how the fresh candidate was found.
			pick.FailedProbes = append(pick.FailedProbes, failedCacheProbe{metrics: sample, failure: failure})
			continue
		}
		if playlist := s.verifyCachedLine(ctx, cfg, item.Line, rules); playlist != nil {
			if _, eligible := s.lineConfig(item.Line); eligible {
				pick.Line, pick.Playlist = item, playlist
				pick.Next = i + 1
				return pick
			}
		}
		pick.Notes = append(pick.Notes, fmt.Sprintf("%s/vod=%d/%s manifest unavailable, skipping cached line",
			item.Line.Site, item.Line.VodID, item.Line.LineName))
	}
	return pick
}
