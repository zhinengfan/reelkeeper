package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func episodeKey(d panel.AgentDraft) registry.EpisodeKey {
	return registry.EpisodeKey{MediaType: "tv", TMDBID: d.TMDBID, Season: d.Season, Episode: d.Episode}
}

func explainEpisode(ctx context.Context, st *store.Store, out *panel.AgentReport, d panel.AgentDraft) error {
	report, err := decision.Read(ctx, st, decision.Filter{TMDBID: d.TMDBID, Season: d.Season, Episode: d.Episode, Limit: 1})
	if err != nil {
		return err
	}
	out.Reason = report.Current.NextStep
	if len(report.Jobs) == 0 {
		grant, err := st.DecideEpisodeSave(ctx, episodeKey(d))
		if err == nil && grant.Reason != "" {
			out.Reason = grant.Reason
		}
		return err
	}
	job, err := st.GetJob(ctx, report.Jobs[0].ID)
	if err != nil {
		return err
	}
	out.JobID, out.Version, out.State = job.ID, job.Version, string(job.State)
	if job.Paused() {
		out.Reason = registry.PausedByAgent
	}
	return nil
}

func (a *setupApplication) agentTransition(ctx context.Context, st *store.Store, out *panel.AgentReport, d panel.AgentDraft, rec *setup.Receipt) error {
	j, err := st.GetJob(ctx, d.JobID)
	if err != nil {
		return panel.ErrInvalid
	}
	if j.Version != d.IfVersion {
		return panel.ErrConflict
	}
	if !j.ValidGrant() {
		return panel.ErrDenied
	}
	var opts registry.JobTransition
	var to registry.JobState
	switch {
	case d.Action == panel.ActionPause && (j.State == registry.JobRequested || j.State == registry.JobSearching):
		when := int64(0)
		to = registry.JobWaiting
		opts = registry.JobTransition{WaitReason: registry.PausedByAgent, ResumeState: j.State, NextAttemptAt: &when}
	case d.Action == panel.ActionRetry && j.Paused():
		to = registry.JobState(*j.ResumeState)
	case d.Action == panel.ActionRetry && j.State == registry.JobFailed:
		to = registry.JobRequested
	default:
		return panel.ErrDenied
	}
	if d.Action == panel.ActionRetry {
		runner, err := a.agentRunner(st)
		if err != nil {
			return panel.ErrDenied
		}
		if err = runner.CheckRetry(ctx, j); err != nil {
			if errors.Is(err, store.ErrVersionConflict) || errors.Is(err, store.ErrExists) {
				return panel.ErrConflict
			}
			return panel.ErrDenied
		}
	}
	out.JobID, out.Version, out.State = j.ID, j.Version, string(to)
	if rec == nil {
		return nil
	}
	if err = rec.Start(); err != nil {
		return err
	}
	j, err = st.TransitionJob(ctx, j.ID, j.Version, to, opts)
	if err != nil {
		return err
	}
	out.Version = j.Version
	return rec.Finish(out)
}

func inboxTorrent(dir, id string) ([]byte, error) {
	if len(id) != sha256.Size*2 {
		return nil, panel.ErrInvalid
	}
	root := filepath.Join(dir, "inbox")
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return nil, panel.ErrInvalid
	}
	guard, err := libraryfile.NewRootGuard(root)
	if err != nil {
		return nil, panel.ErrInvalid
	}
	f, err := guard.OpenRegular(filepath.Join(root, id+".torrent"))
	if err != nil {
		return nil, panel.ErrInvalid
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, download.MaxTorrentBytes+1))
	if err != nil || len(data) == 0 || len(data) > download.MaxTorrentBytes || fmt.Sprintf("%x", sha256.Sum256(data)) != id || guard.Check() != nil {
		return nil, panel.ErrInvalid
	}
	return data, nil
}

func (a *setupApplication) agentRunner(st *store.Store) (*download.Runner, error) {
	policy, err := rules.Load(a.dir)
	if err != nil {
		return nil, panel.ErrUnavailable
	}
	o := a.saves.opts
	runner, _, err := buildDownloadRunner(downloadWiringDeps{
		Policy: policy, Store: st, DataDir: a.dir, SourcesPath: filepath.Join(a.dir, rules.SourcesFile),
		MediaRoot: o.autoMediaRoot, SavePath: o.downloadSavePath, Category: o.downloadCategory,
	})
	return runner, err
}

func (a *setupApplication) submit(ctx context.Context, base *rules.Snapshot, st *store.Store, out *panel.AgentReport, d panel.AgentDraft, rec *setup.Receipt) error {
	saving, err := setup.ReadSaving(base.Files[rules.RulesFile])
	if err != nil {
		return panel.ErrDenied
	}
	runner, err := a.agentRunner(st)
	if errors.Is(err, panel.ErrUnavailable) {
		return err
	}
	if err != nil {
		out.Reason = "download_config_invalid"
		return nil
	}
	key := episodeKey(d)
	intents, err := st.ListSaveIntents(ctx, d.TMDBID, false)
	if err != nil {
		return err
	}
	if d.InboxID == "" && len(intents) > 0 {
		if rec != nil {
			if err = rec.Start(); err != nil {
				return err
			}
		}
		report, err := runner.PlanSelection(ctx, time.Now(), key, rec == nil)
		if err != nil {
			return err
		}
		out.Count = len(report.Created)
		switch {
		case len(report.Errors) != 0:
			out.Reason = "plan_failed"
		case len(report.Created) > 0:
			job := report.Created[0]
			out.JobID, out.Version, out.State = job.ID, job.Version, string(job.State)
		case len(report.Skipped) > 0:
			out.Reason = report.Skipped[0].Reason
		case len(report.Waiting) > 0:
			out.Reason = report.Waiting[0].Reason
		default:
			out.Reason = "intent_missing"
		}
		if rec != nil {
			return rec.Finish(out)
		}
		return nil
	}
	if !saving.Manual {
		return panel.ErrDenied
	}
	req := download.ManualRequest{TMDBID: d.TMDBID, Season: d.Season, All: d.Episode == 0, DryRun: rec == nil, LocalPreview: d.InboxID == ""}
	if !req.All {
		req.Episodes = []int{d.Episode}
	}
	if d.InboxID != "" {
		req.Torrent, err = inboxTorrent(a.dir, d.InboxID)
		if err != nil {
			return err
		}
		req.AcceptUnknownSeeders = d.AcceptUnknownSeeders
		if rec != nil && !req.AcceptUnknownSeeders {
			return panel.ErrDenied
		}
	}
	if rec != nil {
		if err = rec.Start(); err != nil {
			return err
		}
	}
	batch, err := runner.PlanEpisodes(ctx, time.Now(), req)
	if err != nil && !errors.Is(err, download.ErrAuthorization) && !errors.Is(err, download.ErrUnsupported) {
		out.Reason = "plan_failed"
	}
	for _, p := range batch.Plans {
		if p.SkipReason != "" {
			if out.Count == 0 && out.Reason == "" {
				out.Reason = p.SkipReason
			}
			continue
		}
		if out.Count == 0 {
			out.JobID, out.Version, out.State = p.Job.ID, p.Job.Version, string(p.Job.State)
			if out.Reason != "plan_failed" {
				out.Reason = ""
			}
		}
		out.Count++
	}
	if out.Count == 0 && out.Reason == "" {
		out.Reason = "no_eligible_episodes"
	}
	if rec == nil && req.Torrent != nil && !req.AcceptUnknownSeeders && out.Count > 0 {
		out.Reason = "unknown_seeders_require_confirmation"
	}
	if rec != nil {
		return rec.Finish(out)
	}
	return nil
}
