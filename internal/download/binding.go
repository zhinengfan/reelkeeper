package download

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type Instance struct {
	Driver                       BTDownloader
	SavePath, Category, Identity string
}

type jobRoute struct {
	Torrent  *StoredPayload `json:"torrent,omitempty"`
	Kinds    []string       `json:"kinds"`
	Instance string         `json:"instance,omitempty"`
	Identity string         `json:"identity,omitempty"`
	SavePath string         `json:"save_path,omitempty"`
	Category string         `json:"category,omitempty"`
}

func (r *Runner) snapshot(decision rules.RouteDecision) string {
	route := jobRoute{Kinds: decision.DownloadKinds, Torrent: r.input}
	if decision.Allows(rules.SourceKindBT) {
		route.Instance = r.cfg.AdapterInstanceID
		route.Identity = r.cfg.Identity
		route.SavePath = filepath.Clean(r.cfg.SavePath)
		route.Category = r.cfg.Category
	}
	data, _ := json.Marshal(route)
	return string(data)
}

func (r *Runner) withInstance(id string) (*Runner, bool) {
	if id == r.cfg.AdapterInstanceID {
		return r, true
	}
	instance, ok := r.cfg.Instances[id]
	if !ok {
		return nil, false
	}
	bound := *r
	bound.cfg.Adapter = instance.Driver
	bound.cfg.AdapterInstanceID = id
	bound.cfg.AdapterKind = instance.Driver.Kind()
	bound.cfg.SavePath = instance.SavePath
	bound.cfg.Category = instance.Category
	bound.cfg.Identity = instance.Identity
	return &bound, true
}

func (r *Runner) forJob(ctx context.Context, job registry.DownloadJob) (*Runner, error) {
	if job.Route == "" {
		if job.AttemptNo > 0 {
			a, err := r.latestAttempt(ctx, job.ID)
			if err != nil {
				return nil, err
			}
			if bound, ok := r.withInstance(a.DownloaderInstanceID); ok && bound.matchesAttemptTarget(a) {
				return bound, nil
			}
		} else if len(r.cfg.Instances) == 0 || r.cfg.LegacyDefault {
			return r, nil
		}
		return nil, errTarget
	}
	var route jobRoute
	if err := json.Unmarshal([]byte(job.Route), &route); err != nil || !slices.Contains(route.Kinds, rules.SourceKindBT) {
		return nil, errTarget
	}
	bound, ok := r.withInstance(route.Instance)
	if !ok || bound.cfg.Identity != route.Identity || route.SavePath != filepath.Clean(bound.cfg.SavePath) || route.Category != bound.cfg.Category {
		return nil, errTarget
	}
	if route.Torrent != nil {
		if job.Authorization != registry.JobAuthorizationManual {
			return nil, errTarget
		}
		local := *bound
		local.input = route.Torrent
		local.cfg.Indexer = torrentInput{payloads: r.cfg.Payloads, stored: route.Torrent}
		return &local, nil
	}
	return bound, nil
}

var errTarget = errors.New("configured downloader no longer matches the recorded instance, path or category")

func (r *Runner) recoverSelections(ctx context.Context) []string {
	if len(r.cfg.Instances) == 0 {
		return r.retrySelections(ctx)
	}
	ids := make([]string, 0, len(r.cfg.Instances))
	for id := range r.cfg.Instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var failures []string
	for _, id := range ids {
		bound, _ := r.withInstance(id)
		failures = append(failures, bound.retrySelections(ctx)...)
	}
	return failures
}

func (r *Runner) reconcileClosed(ctx context.Context, report *RecoveryReport) {
	ids, err := r.cfg.Store.UnresolvedSubmissions(ctx, true)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
		return
	}
	now, cfg := r.now(), r.policyConfig()
	budget := cfg.MaxTasksPerRound
	for _, id := range ids {
		if budget == 0 || ctx.Err() != nil {
			break
		}
		a, err := r.cfg.Store.GetAttempt(ctx, id)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		if a.Rechecks >= cfg.MaxAttempts || a.LastSeenAt != nil && time.Unix(*a.LastSeenAt, 0).Add(r.backoff(a.Rechecks)).After(now) {
			continue
		}
		job, err := r.cfg.Store.GetJob(ctx, a.JobID)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		bound, err := r.forJob(ctx, job)
		if err != nil || !bound.matchesAttemptTarget(a) {
			report.Errors = append(report.Errors, errTarget.Error())
			continue
		}
		budget--
		state, owned, err := bound.inspectQueuedOwnership(ctx, a)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
		}
		if err := r.cfg.Store.RecordClosedProbe(ctx, a, now.Unix(), owned && state.Complete); err != nil {
			report.Errors = append(report.Errors, err.Error())
		} else if owned && state.Complete {
			report.Reconciled++
		}
	}
}
