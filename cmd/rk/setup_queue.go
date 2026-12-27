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

func (a *setupApplication) previousDownloader(ctx context.Context, id string) (*panel.PreviousDownloader, error) {
	if id == "" {
		return nil, nil
	}
	old := &panel.PreviousDownloader{InstanceID: id}
	err := a.withReader(func(st *store.Store) error {
		jobs, err := st.ListJobs(ctx, store.JobFilter{ReservingOnly: true})
		if err != nil {
			return err
		}
		for _, job := range jobs {
			if download.BoundBTInstanceID(job) != id {
				continue
			}
			old.Count++
			if len(old.JobIDs) < panel.MaxPreviewItems {
				old.JobIDs = append(old.JobIDs, job.ID)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, panel.ErrUnavailable
	}
	return old, nil
}

func episodeKey(d panel.AgentDraft) registry.EpisodeKey {
	return registry.EpisodeKey{MediaType: "tv", TMDBID: d.TMDBID, Season: d.Season, Episode: d.Episode}
}

func explainEpisode(ctx context.Context, st *store.Store, out *panel.AgentReport, d panel.AgentDraft) error {
	report, err := decision.Read(ctx, st, decision.Filter{TMDBID: d.TMDBID, Season: d.Season, Episode: d.Episode, Limit: 1})
	if err != nil {
		return err
	}
	if len(report.Jobs) == 0 {
		grant, err := st.DecideEpisodeSave(ctx, episodeKey(d))
		if err != nil {
			return err
		}
		why := planExplanation(report, grant).Sanitized()
		out.Why, out.Reason = &why, why.Reason
		if out.Reason == "" {
			out.Reason = why.NextStep
		}
		return nil
	}
	job := report.Jobs[0]
	why, err := jobExplanation(ctx, st, job, report.JobNextStep(job))
	if err != nil {
		return err
	}
	why = why.Sanitized()
	out.JobID, out.Version, out.State = job.ID, job.Version, job.State
	out.Why, out.Reason = &why, why.NextStep
	if why.Reason == registry.PausedByAgent {
		out.Reason = registry.PausedByAgent
	}
	return nil
}

func planExplanation(report decision.Report, grant registry.SaveDecision) panel.AgentWhy {
	why := panel.AgentWhy{Reason: grant.Reason, NextStep: report.Current.NextStep}
	if len(report.Rounds) > 0 {
		e := report.Rounds[0]
		samePlan := grant.Reason == "" && e.IntentID != nil && e.IntentRevision != nil &&
			*e.IntentID == grant.Intent.ID && *e.IntentRevision == grant.Intent.Revision
		manual := grant.Reason == "intent_missing" && e.Authorization == "manual"
		if (samePlan || manual) && e.JobID == 0 && (e.Outcome == "not_searched" || e.Outcome == "waiting") {
			why.Reason = e.Reason
		}
	}
	switch why.Reason {
	case "downloader_required":
		why.NextStep = "check_downloader"
	case "route_permission", "channel_not_allowed", "intent_stale", "intent_changed", "favorite_unmatched", "favorite_season_not_allowed":
		why.NextStep = "review_plan"
	case "local_present", "target_met":
		why.NextStep = "no_action"
	}
	return why
}

func jobExplanation(ctx context.Context, st *store.Store, job store.DownloadJobStatus, next string) (panel.AgentWhy, error) {
	why := panel.AgentWhy{NextStep: next}
	switch registry.JobState(job.State) {
	case registry.JobWaiting:
		why.Reason = job.WaitReason
		switch {
		case job.WaitReason == registry.PausedByAgent:
			why.NextStep = "resume_job"
		case job.WaitReason == "manual_pause":
			why.NextStep = "check_downloader"
		case job.NextAttemptAt != nil && *job.NextAttemptAt > 0:
			why.NextCheckAt = *job.NextAttemptAt
		case next == "scheduled_retry":
			why.NextStep = "review_failure"
		}
	case registry.JobFailed:
		why.Reason = job.ErrorClass
	}
	if job.AttemptID == 0 {
		bound, err := st.GetJob(ctx, job.ID)
		if err != nil {
			return why, err
		}
		if id := download.BoundBTInstanceID(bound); id != "" {
			why.Channel, why.InstanceID = rules.SourceKindBT, id
		}
		return why, nil
	}
	a, err := st.GetAttempt(ctx, job.AttemptID)
	if err != nil {
		return why, err
	}
	why.AttemptID, why.Channel, why.InstanceID = a.ID, a.Channel(), a.DownloaderInstanceID
	why.SubmissionState = a.SubmissionState
	failure := derefString(a.FailureClass)
	// Send markers and unsuccessful probes also update last_seen_at.
	external := a.DownloaderKind == rules.SourceKindBT ||
		a.DownloaderKind == rules.SourceKindPan && derefString(a.ExternalState) == "transfer_confirmed"
	if external && a.LastSeenAt != nil && a.SubmissionState == registry.SubmissionConfirmed && failure != "action_open" {
		why.LastSeenAt = *a.LastSeenAt
	}
	unresolved := a.SubmissionState == registry.SubmissionSubmitted || a.SubmissionState == registry.SubmissionUnknown ||
		failure == "action_open" || failure == "selection_pending"
	if unresolved && why.Reason != registry.PausedByAgent && next != "check_registration" {
		if why.Reason == "" {
			why.Reason = failure
		}
		switch why.Channel {
		case rules.SourceKindBT:
			why.NextStep = "check_downloader"
		case rules.SourceKindPan:
			why.NextStep = "check_drive"
		}
	}
	return why, nil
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

func agentSubmitScope(ctx context.Context, st *store.Store, key registry.EpisodeKey) (planned bool, manual []int, err error) {
	intents, err := st.ListSaveIntents(ctx, key.TMDBID, false)
	if err != nil {
		return false, nil, err
	}
	episodes := []registry.Episode{{Episode: key.Episode}}
	if key.Episode == 0 {
		episodes, err = st.ListEpisodes(ctx, key.TMDBID, key.Season, 0)
		if err != nil {
			return false, nil, err
		}
	}
	for _, ep := range episodes {
		if ep.Episode < 1 {
			continue
		}
		if _, ok := registry.ResolveSaveIntent(intents, key.MediaType, key.TMDBID, key.Season, ep.Episode); ok {
			planned = true
		} else {
			manual = append(manual, ep.Episode)
		}
	}
	return planned, manual, nil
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
	req := download.ManualRequest{TMDBID: d.TMDBID, Season: d.Season, DryRun: rec == nil, LocalPreview: d.InboxID == "", RestrictedAgent: true}
	var planned bool
	if d.InboxID == "" {
		planned, req.Episodes, err = agentSubmitScope(ctx, st, key)
		if err != nil {
			return err
		}
	} else {
		if !saving.Manual || rec != nil && !d.AcceptUnknownSeeders {
			return panel.ErrDenied
		}
		req.Torrent, err = inboxTorrent(a.dir, d.InboxID)
		if err != nil {
			return err
		}
		req.AcceptUnknownSeeders = d.AcceptUnknownSeeders
		req.All = d.Episode == 0
		if !req.All {
			req.Episodes = []int{d.Episode}
		}
	}
	if !planned && !saving.Manual {
		return panel.ErrDenied
	}
	if rec != nil {
		if err = rec.Start(); err != nil {
			return err
		}
	}
	now := time.Now()
	if planned {
		report, err := runner.PlanSelection(ctx, now, key, rec == nil)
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
	}
	if saving.Manual && (req.All || len(req.Episodes) > 0) && out.Reason != "plan_failed" {
		batch, err := runner.PlanEpisodes(ctx, now, req)
		addManualPlans(out, batch, err)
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

func addManualPlans(out *panel.AgentReport, batch download.ManualBatch, err error) {
	if errors.Is(err, download.ErrTorrentSelection) {
		out.Reason = "torrent_selection_invalid"
		return
	}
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
		if err != nil && p.Job.ID == 0 {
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
}
