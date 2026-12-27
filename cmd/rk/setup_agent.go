package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func (a *setupApplication) agentReport(base *rules.Snapshot) (panel.AgentReport, error) {
	view, err := a.saves.opts.downloadOverrides().ReadView(base)
	if err != nil {
		return panel.AgentReport{}, err
	}
	s := a.statusReport(base)
	return panel.AgentReport{
		Revision: s.Revision, RunningRevision: s.RunningRevision,
		DefaultDownloaderID: view.Draft.DefaultDownloaderID, Downloaders: view.Verified,
		RestartRequired: s.RestartRequired, Reason: s.Reason,
	}, nil
}

func (a *setupApplication) AgentStatus(ctx context.Context) (panel.AgentReport, error) {
	base, err := rules.ReadSnapshot(a.dir)
	if err != nil {
		return panel.AgentReport{}, err
	}
	report, err := a.agentReport(base)
	if err == nil {
		status := readBusinessHealth(ctx, a.dir, time.Now())
		report.BusinessHealth = &status
	}
	return report, err
}

func (a *setupApplication) AgentPreview(ctx context.Context, c panel.Change[panel.AgentDraft]) (panel.AgentReport, error) {
	return a.agent(ctx, c, false)
}

func (a *setupApplication) AgentApply(ctx context.Context, c panel.Change[panel.AgentDraft]) (panel.AgentReport, error) {
	return a.agent(ctx, c, true)
}

func (a *setupApplication) agent(ctx context.Context, c panel.Change[panel.AgentDraft], apply bool) (panel.AgentReport, error) {
	if apply {
		if err := store.CheckConfigWrite(ctx, a.dir); err != nil {
			return panel.AgentReport{}, err
		}
	}
	var r panel.AgentReport
	if !panel.ValidAgentChange(c, apply) {
		return r, panel.ErrInvalid
	}
	var rec *setup.Receipt
	if apply {
		a.write.Lock()
		defer a.write.Unlock()
		var prior *panel.AgentReport
		var err error
		rec, prior, err = lookupSetup[panel.AgentReport](a.dir, "agent", c.RequestID, c)
		if err != nil {
			return r, err
		}
		if prior != nil {
			return *prior, nil
		}
	}
	base, err := rules.ReadSnapshot(a.dir)
	if err != nil {
		return r, err
	}
	r, err = a.agentReport(base)
	if err != nil {
		return r, err
	}
	if c.BaseRevision != "" && r.Revision != c.BaseRevision {
		return r, panel.ErrConflict
	}
	d := *c.Draft
	if d.Action == panel.ActionStatus {
		return r, nil
	}
	if d.Action == panel.ActionUnmatched {
		f := a.favoriteStatus(ctx)
		if f == nil {
			r.Reason = "registry_unavailable"
			return r, nil
		}
		if f.Reason != "" {
			r.Reason = f.Reason
			return r, nil
		}
		r.State, r.Count = "unmatched", f.Unmatched
		for _, item := range f.Pending[:min(len(f.Pending), panel.MaxPreviewItems)] {
			r.Unmatched = append(r.Unmatched, panel.UnmatchedFavorite{
				Ref: item.ID[:8], TMDBID: item.TMDBID, MediaType: item.MediaType, Reason: item.Reason,
				Authorized: item.Authorized, CanMatch: item.CanMatch,
			})
		}
		return r, nil
	}
	if d.Action == panel.ActionWhy {
		err = a.withReader(func(st *store.Store) error { return explainEpisode(ctx, st, &r, d) })
		if err != nil {
			r.Reason = "registry_unavailable"
		}
		return r, nil
	}
	if r.Reason != "" {
		return r, panel.ErrDenied
	}
	switch d.Action {
	case panel.ActionCheck:
		r.State = "check_ready"
		if apply {
			r.State = "check_queued"
		}
		r.Reason, err = a.requestCheck(ctx, base, rec, r)
		if r.Reason != "" || err != nil {
			r.State = ""
		}
		return r, err
	case "", panel.ActionPreference:
		return a.agentSetting(ctx, base, r, d, rec)
	case panel.ActionSubmit, panel.ActionPause, panel.ActionRetry:
		return a.agentQueue(ctx, base, r, d, rec)
	default:
		return r, panel.ErrDenied
	}
}

func (a *setupApplication) agentSetting(ctx context.Context, base *rules.Snapshot, r panel.AgentReport, d panel.AgentDraft, rec *setup.Receipt) (panel.AgentReport, error) {
	if d.DefaultDownloaderID != "" && !slices.Contains(r.Downloaders, d.DefaultDownloaderID) {
		return r, panel.ErrDenied
	}
	p, _, err := a.prepare(base, setup.Draft{DefaultDownloaderID: d.DefaultDownloaderID})
	if err != nil {
		return r, panel.ErrDenied
	}
	if d.Action == panel.ActionPreference {
		previous, err := p.SetPreference(base, d.Preferred)
		if err != nil {
			return r, panel.ErrDenied
		}
		r.Preference = &panel.PreferenceChange{Previous: previous, Preferred: d.Preferred, NewJobsOnly: true}
	}
	if len(p.Updates) > 1 {
		return r, panel.ErrDenied
	}
	if id := d.DefaultDownloaderID; id != "" && id != r.DefaultDownloaderID {
		r.PreviousDownloader, err = a.previousDownloader(ctx, p.SwitchedFrom)
		if err != nil {
			return r, err
		}
		if rec != nil {
			i := slices.IndexFunc(p.Sources.Downloaders, func(device config.Downloader) bool { return device.ID == id })
			if i < 0 {
				return r, panel.ErrDenied
			}
			if _, ok := probeDevice(ctx, p.Sources.Downloaders[i], p.Vault); !ok {
				return r, panel.ErrDenied
			}
		}
		r.DefaultDownloaderID = id
	}
	if rec == nil {
		return r, nil
	}
	if err = rec.Start(); err != nil {
		return r, err
	}
	result, err := a.publish(ctx, base, p, "agent")
	if err != nil {
		return r, err
	}
	r.Revision, r.RestartRequired, r.Reason = result.Revision, result.RestartRequired, result.Reason
	return r, rec.Finish(r)
}

func (a *setupApplication) agentQueue(ctx context.Context, base *rules.Snapshot, r panel.AgentReport, d panel.AgentDraft, rec *setup.Receipt) (panel.AgentReport, error) {
	doc, err := config.ParseSources(base.Files[rules.SourcesFile])
	if err != nil {
		return r, panel.ErrUnavailable
	}
	if (d.Action == panel.ActionSubmit || d.Action == panel.ActionRetry) && saveIntervals(doc, a.saves.opts).Download.Interval <= 0 {
		r.Reason = "download_disabled"
		return r, nil
	}
	if rec != nil {
		lock, err := rules.LockDirContext(ctx, a.dir)
		if err != nil {
			return r, err
		}
		defer lock.Unlock()
		current, err := rules.ReadSnapshot(a.dir)
		if err != nil || current.Revision() != base.Revision() {
			return r, panel.ErrConflict
		}
		if active := a.saves.runningRevision(); active != "" && active != base.Revision() {
			return r, panel.ErrConflict
		}
	}
	run := func(st *store.Store) error {
		if d.Action != panel.ActionSubmit {
			return a.agentTransition(ctx, st, &r, d, rec)
		}
		return a.submit(ctx, base, st, &r, d, rec)
	}
	a.saves.activeMu.RLock()
	if st := a.saves.active; st != nil {
		defer a.saves.activeMu.RUnlock()
		err = run(st)
	} else {
		a.saves.activeMu.RUnlock()
		path := filepath.Join(a.dir, "registry.db")
		var local *store.Store
		if rec == nil {
			local, err = store.OpenReadOnly(path)
		} else {
			local, err = store.Open(path)
		}
		if err != nil {
			return r, panel.ErrUnavailable
		}
		defer local.Close()
		err = run(local)
	}
	if errors.Is(err, store.ErrRetryDenied) {
		err = panel.ErrDenied
	} else if errors.Is(err, store.ErrVersionConflict) || errors.Is(err, store.ErrExists) {
		err = panel.ErrConflict
	}
	return r, err
}
