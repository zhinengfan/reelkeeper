package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"gopkg.in/yaml.v3"
)

type followEstimate struct {
	Episodes    int            `json:"episodes"`
	Unknown     int            `json:"unknown"`
	Bytes       int64          `json:"bytes"`
	Estimated   bool           `json:"estimated"`
	Destination string         `json:"destination"`
	Blocked     map[string]int `json:"blocked"`
}

func (a *setupApplication) estimateTakeover(ctx context.Context, st *store.Store, base *rules.Snapshot, p store.FavoritePreview, trustedSince int64) (*followEstimate, string, error) {
	raw := base.Files[rules.SourcesFile]
	doc, err := config.ParseSources(raw)
	if err != nil || !doc.SyncUserStateEnabled() || resolveSourcesPath(a.saves.global, a.saves.opts.sources) != filepath.Join(a.dir, rules.SourcesFile) {
		return nil, "", store.ErrFavoriteUnavailable
	}
	enrollment, err := setup.EffectiveEnrollment(base, doc.Automation.FavoriteRef)
	if err != nil || enrollment.Account != p.Account || !reflect.DeepEqual(enrollment.Policy, p.Policy) {
		return nil, "", store.ErrFavoriteIdentity
	}
	e := &followEstimate{Blocked: make(map[string]int)}
	root := strings.TrimSpace(a.saves.opts.autoMediaRoot)
	if root == "" {
		// Use the resolved path for planning, but never return an environment value.
		var literal config.Sources
		if yaml.Unmarshal(raw, &literal) == nil && literal.FNTv.MediaRoot == doc.FNTv.MediaRoot {
			root = strings.TrimSpace(doc.FNTv.MediaRoot)
		}
	}
	if filepath.IsAbs(root) {
		e.Destination = filepath.Clean(root)
	}
	unknown := make(map[int64]bool)
	for _, m := range p.Members {
		if m.Disposition == registry.FavoriteAuthorized || m.Reason == "" {
			continue
		}
		e.Blocked[m.Reason]++
		switch m.Reason {
		case "favorite_unmatched", "favorite_unregistered", "favorite_season_unknown":
			if id := cmp.Or(m.MatchedID, m.TMDBID); id > 0 {
				unknown[id] = true
			} else {
				e.Unknown++
			}
		}
	}
	report, blocked, err := a.planTakeover(ctx, st, doc, p)
	if err != nil {
		return nil, "", err
	}
	if blocked != "" {
		e.Blocked[blocked] += len(p.Plans) + len(p.UpdatedPlans)
	}
	for _, skip := range report.Skipped {
		e.Blocked[skip.Reason]++
		if skip.Reason == "episode_dates_missing" {
			unknown[skip.TMDBID] = true
		}
	}
	for _, wait := range report.Waiting {
		e.Blocked[wait.Reason]++
	}
	keys, err := e.missing(ctx, st, report.Created)
	if err != nil {
		return nil, "", err
	}
	e.Unknown += len(unknown)
	e.Episodes = len(keys)
	// Only the review digest spans identical polls. ConfirmFavoriteTakeover
	// checks the latest revision and the actual members again.
	p.Version.Revision = trustedSince
	b, err := json.Marshal(struct {
		Revision  string
		MediaRoot string
		Preview   store.FavoritePreview
		Estimate  *followEstimate
		Episodes  []registry.EpisodeKey
	}{base.Revision(), doc.FNTv.MediaRoot, p, e, keys})
	if err != nil {
		return nil, "", err
	}
	return e, fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

func (a *setupApplication) planTakeover(ctx context.Context, st *store.Store, doc *config.Sources, p store.FavoritePreview) (download.PlanReport, string, error) {
	if len(p.Plans) == 0 && len(p.UpdatedPlans) == 0 {
		return download.PlanReport{}, "", nil
	}
	opts := a.saves.opts
	policy, err := rules.Load(a.dir)
	if err != nil {
		return download.PlanReport{}, "rules_invalid", nil
	}
	stages := saveIntervals(doc, opts)
	stages.applyPolicy(policy.DownloadConfig())
	if stages.Plan.Interval == 0 || stages.Sync.Interval == 0 {
		return download.PlanReport{}, "automation_disabled", nil
	}
	runner, wiring, err := buildDownloadRunner(downloadWiringDeps{
		Policy: policy, Store: st, DataDir: a.dir, SourcesPath: filepath.Join(a.dir, rules.SourcesFile),
		MediaRoot: opts.autoMediaRoot, SavePath: opts.downloadSavePath, Category: opts.downloadCategory,
	})
	if errors.Is(err, errNoBTSource) {
		return download.PlanReport{}, "downloader_required", nil
	}
	if err != nil {
		return download.PlanReport{}, "download_config_invalid", nil
	}
	if wiring.PlanBlock != "" {
		return download.PlanReport{}, wiring.PlanBlock, nil
	}
	report, err := runner.PreviewFavoriteTakeover(ctx, time.Now(), p)
	if err != nil || len(report.Errors) != 0 {
		return download.PlanReport{}, "", store.ErrFavoriteUnavailable
	}
	return report, "", nil
}

func (e *followEstimate) missing(ctx context.Context, st *store.Store, jobs []registry.DownloadJob) ([]registry.EpisodeKey, error) {
	type sample struct {
		id                    int64
		season, width, height int
	}
	counts := make(map[sample]int64)
	keys := make([]registry.EpisodeKey, 0, len(jobs))
	for _, job := range jobs {
		keys = append(keys, registry.EpisodeKey{MediaType: job.MediaType, TMDBID: job.TMDBID, Season: *job.Season, Episode: *job.Episode})
		counts[sample{job.TMDBID, *job.Season, job.MinWidth, job.MinHeight}]++
	}
	var total int64
	for group, n := range counts {
		size, err := st.MeanEpisodeBytes(ctx, group.id, group.season, group.width, group.height)
		if err != nil {
			return nil, err
		}
		if size <= 0 || size > (math.MaxInt64-total)/n {
			return keys, nil
		}
		total += size * n
	}
	e.Bytes, e.Estimated = total, total > 0
	return keys, nil
}
