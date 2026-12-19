package play

import (
	"context"
	"errors"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/config"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

func startupMediaFailed(metrics lineMetrics) bool {
	return metrics.FailureClass != "" && metrics.FailureClass != failClassCanceled
}

func requireMirrorSample(probe lineMetrics) lineMetrics {
	if probe.Line.MirrorOf.API != "" && !probe.Verified {
		probe.StartupRejected = true
		if probe.FailureClass == "" {
			probe.FailureStage, probe.FailureClass = failStageSample, failClassMediaUnverified
			probe.FailureDetail = "mirror first segment has no confirmed media container"
		}
	}
	return probe
}

type mirrorPlan struct {
	source candidateLine
	config cms.Config
	peers  []cms.Endpoint
}

type mirrorExpansion struct {
	site     string
	lines    []candidateLine
	failures []siteFailure
}

// planMirrors decides once per site, after its initial probes finish.
func (s *Server) planMirrors(metrics []lineMetrics, indices []int) mirrorPlan {
	var source candidateLine
	for _, i := range indices {
		item := metrics[i]
		if item.PlaylistOK && !startupMediaFailed(item) {
			return mirrorPlan{}
		}
		if startupMediaFailed(item) && item.Line.VodID > 0 {
			source = item.Line
		}
	}
	if source.VodID == 0 {
		return mirrorPlan{}
	}
	cfg, ok := s.siteConfig(source.Site)
	if !ok {
		return mirrorPlan{}
	}
	peers := s.cmsClient(cfg).SharedIDSiblings(source.Endpoint)
	if len(peers) > 0 {
		for _, i := range indices {
			metrics[i].StartupRejected = true
		}
	}
	return mirrorPlan{source, cfg, peers}
}

func revokedMirrorSource(source candidateLine) siteFailure {
	return siteFailure{Site: source.Site, VodID: source.VodID, Endpoint: cms.EndpointToken(source.Endpoint),
		Stage: failStageMatch, Class: failClassIDSpaceUnconfirmed, Detail: "shared vod_id source endpoint became ineligible"}
}

func (s *Server) expandMirror(ctx context.Context, target startupTarget, plan mirrorPlan, endpoint cms.Endpoint, rules config.PlaybackRules) mirrorExpansion {
	source, cfg := plan.source, plan.config
	client := s.cmsClient(cfg)
	failure := siteFailure{Site: cfg.Key, VodID: source.VodID, Endpoint: cms.EndpointToken(endpoint)}
	reject := func(stage, class, detail string) mirrorExpansion {
		failure.Stage, failure.Class, failure.Detail = stage, class, detail
		return mirrorExpansion{site: cfg.Key, failures: []siteFailure{failure}}
	}
	if !client.CanReplayID(source.Endpoint) {
		return mirrorExpansion{site: cfg.Key, failures: []siteFailure{revokedMirrorSource(source)}}
	}
	if !client.CanReplayID(endpoint) {
		return reject(failStageMatch, failClassIDSpaceUnconfirmed, "shared vod_id endpoint became ineligible")
	}
	item, err := s.detailStartup(ctx, cfg, target, source, endpoint)
	if err != nil {
		_, failure.Kind = cmsFailureFacts(err)
		return reject(failStageSearch, classifySearchError(err, ctx), rklog.Redact(err.Error()))
	}
	if item == nil || item.Endpoint != endpoint || item.VodID != source.VodID {
		return reject(failStageMatch, failClassAllFiltered, "mirror details did not confirm the original vod_id")
	}
	if !client.CanReplayID(source.Endpoint) || !client.CanReplayID(endpoint) {
		return reject(failStageMatch, failClassIDSpaceUnconfirmed, "shared vod_id endpoint became ineligible")
	}
	decision, err := s.matchMirrorWork(cfg.Key, target, source, *item)
	if err != nil {
		return reject(failStageMatch, failClassAllFiltered, err.Error())
	}
	lines, failures := locateEpisode(cfg.Key, item, &target.work, target.episode, rules.PositionalOrDefault())
	if target.work.MediaType == "tv" && target.episode.Season > 1 && cms.ParseSeasonMarker(item.VodName) == 0 {
		lines = requireMirrorSeason(lines, target.episode.Season)
		if len(lines) == 0 {
			failures = append(failures, siteFailure{Site: cfg.Key, Stage: failStageLocate, Class: failClassSeasonConflict,
				Detail: "mirror details lack season evidence"})
		}
	}
	for i := range failures {
		failures[i].Endpoint, failures[i].VodID = failure.Endpoint, failure.VodID
	}
	result := mirrorExpansion{site: cfg.Key, failures: failures}
	for _, batch := range s.candidateBatches(lines, rules.MaxCandidates) {
		for _, line := range batch.lines {
			line.Score, line.Reasons = decision.Score, decision.ReasonText()
			line.MirrorOf = source.Endpoint
			result.lines = append(result.lines, line)
		}
	}
	return result
}

func (s *Server) matchMirrorWork(site string, target startupTarget, source candidateLine, item cms.Item) (*selector.Decision, error) {
	title := selector.Normalize(item.VodName)
	if title == "" || title != selector.Normalize(source.VodName) {
		return nil, errors.New("mirror detail title does not match the original work")
	}
	year := mirrorReleaseYear(item.VodName, parseCMSYear(item.VodYear))
	if year == 0 || mirrorReleaseYear(source.VodName, source.VodYear) != year {
		return nil, errors.New("mirror detail year conflicts or lacks consistent year evidence")
	}
	if target.work.MediaType == "tv" {
		if season := cms.ParseSeasonMarker(item.VodName); season > 0 && season != target.episode.Season {
			return nil, errors.New("mirror detail title points at a different season")
		}
	}
	pool, _, rejected := buildPool(site, &target.work, []cms.Item{item})
	if len(pool) == 0 {
		return nil, fmt.Errorf("mirror detail failed work validation: %v", rejected)
	}
	pool[0].Year = year
	for _, query := range searchQueries(&target.work, target.episode) {
		if query.Title == source.SearchTitle {
			if query.Area == "" {
				query.Area = source.VodArea
			}
			return selector.Pick(pool, query, s.selectionRules())
		}
	}
	return nil, errors.New("missing query evidence for the original work")
}

// mirrorReleaseYear requires the explicit years on one entry to agree.
func mirrorReleaseYear(title string, year int) int {
	for _, stated := range selector.TitleYears(title) {
		if year != 0 && year != stated {
			return 0
		}
		year = stated
	}
	return year
}

// locateEpisode already rejects contradictory season labels. A mirror without
// a season in its title needs explicit line or entry evidence for season 2+.
func requireMirrorSeason(lines []candidateLine, season int) []candidateLine {
	confirmed := lines[:0]
	for _, line := range lines {
		if cms.ParseSeasonMarker(line.LineName) == season || cms.ParseEpisodeName(line.EpisodeName).Season == season {
			confirmed = append(confirmed, line)
		}
	}
	return confirmed
}
