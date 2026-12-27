package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type setupApplication struct {
	write    sync.Mutex
	bindings driveBindings
	saves    *saveController
	dir      string
	startup  *rules.Snapshot
}

type setupReport struct {
	PreviousDownloader *panel.PreviousDownloader `json:"previous_downloader,omitempty"`
	FollowChange       setup.FollowChange        `json:"follow_change,omitempty"`
	DriveAuth          *driveAuthView            `json:"drive_auth,omitempty"`
	Revision           string                    `json:"revision"`
	RunningRevision    string                    `json:"running_revision"`
	RestartRequired    bool                      `json:"restart_required"`
	Reason             string                    `json:"reason,omitempty"`
	Applied            bool                      `json:"applied,omitempty"`
	Changes            []string                  `json:"changes,omitempty"`
	ChangedRules       []int                     `json:"changed_rules,omitempty"`
	ProtectedRules     []int                     `json:"protected_rules,omitempty"`
	Checks             []setupCheck              `json:"checks,omitempty"`
	Stages             saveStatus                `json:"stages"`
	Favorites          *followView               `json:"favorites,omitempty"`
}

type setupStatus struct {
	BusinessHealth health.Report       `json:"business_health"`
	SearchSources  []pan.BuiltinSource `json:"search_sources"`
	setup.View
	setupReport
}

func newSetupApplication(c *saveController) (*setupApplication, error) {
	dir := resolveDataDir(c.global)
	base, err := rules.ReadSnapshot(dir)
	if err != nil {
		return nil, err
	}
	return &setupApplication{dir: dir, saves: c, startup: base}, nil
}

func (a *setupApplication) report(base *rules.Snapshot) setupReport {
	r := setupReport{Revision: base.Revision()}
	a.saves.mu.Lock()
	r.RunningRevision, r.Stages = a.saves.revision, a.saves.status
	a.saves.mu.Unlock()
	if r.RunningRevision == "" && !r.Stages.ReloadFailed {
		r.RunningRevision = a.startup.Revision()
	}
	if filepath.Clean(resolveSourcesPath(a.saves.global, a.saves.opts.sources)) != filepath.Join(a.dir, rules.SourcesFile) {
		r.Reason = "external_sources"
	}
	r.RestartRequired = subscriptionsChanged(a.startup.Files[rules.HooksFile], base.Files[rules.HooksFile])
	return r
}

func (a *setupApplication) statusReport(base *rules.Snapshot) setupReport {
	r := a.report(base)
	if store.CheckDispatch(a.dir) != nil {
		r.Reason = "maintenance"
	} else if r.Reason == "" && r.Stages.ReloadFailed {
		r.Reason = "configuration_reload_failed"
	}
	return r
}

func subscriptionsChanged(before, after []byte) bool {
	if bytes.Equal(before, after) {
		return false
	}
	var a, b config.Hooks
	if yaml.Unmarshal(before, &a) != nil || yaml.Unmarshal(after, &b) != nil {
		return true
	}
	for _, hooks := range []*config.HookSet{&a.Subscriptions, &b.Subscriptions} {
		if len(hooks.OnAvailable) == 0 {
			hooks.OnAvailable = nil
		}
		if len(hooks.OnWatching) == 0 {
			hooks.OnWatching = nil
		}
	}
	return !reflect.DeepEqual(a, b)
}

func (a *setupApplication) AdminStatus(ctx context.Context) (any, error) {
	base, err := rules.ReadSnapshot(a.dir)
	if err != nil {
		return nil, err
	}
	v, err := a.saves.opts.downloadOverrides().ReadView(base)
	if err != nil {
		return nil, err
	}
	root, url := a.overrides()
	if root.Source != "" {
		v.Managed = append(v.Managed, "media_root")
		v.Draft.MediaRoot = root.Value
	}
	if url.Source != "unset" {
		v.Managed = append(v.Managed, "serve_url")
		v.Draft.ServeURL = url.Value
	}
	status := setupStatus{SearchSources: pan.BuiltinSources(), View: v, setupReport: a.statusReport(base)}
	status.Favorites = a.favoriteStatus(ctx)
	status.BusinessHealth = readBusinessHealth(ctx, a.dir, time.Now())
	return status, nil
}

func (o *serveOptions) downloadOverrides() setup.DownloadOverrides {
	return setup.DownloadOverrides{SavePath: o.downloadSavePath, Category: o.downloadCategory}
}

func (a *setupApplication) overrides() (writeSetting, writeSetting) {
	opts := a.saves.opts
	var root writeSetting
	if path := strings.TrimSpace(opts.autoMediaRoot); path != "" {
		root.Source = "--media-root"
		if filepath.IsAbs(path) && filepath.Dir(path) != path && !strings.ContainsAny(path, "\x00\r\n") {
			root.Value = filepath.Clean(path)
			root.Valid = true
		}
	}
	return root, resolveServeURL(opts.autoServeURL, config.PlaybackRules{})
}

func checkSetup(dir string) error {
	if rules.HasErrors(validateRulesDir(dir)) {
		return panel.ErrInvalid
	}
	return nil
}

func (a *setupApplication) prepare(base *rules.Snapshot, d setup.Draft) (*setup.Plan, saveStatus, error) {
	root, url := a.overrides()
	if root.Source != "" {
		if d.MediaRoot != "" && d.MediaRoot != root.Value {
			return nil, saveStatus{}, setup.ErrManaged
		}
		d.MediaRoot = ""
	}
	if url.Source != "unset" {
		if d.ServeURL != "" && d.ServeURL != url.Value {
			return nil, saveStatus{}, setup.ErrManaged
		}
		d.ServeURL = ""
	}
	plan, err := a.saves.opts.downloadOverrides().Prepare(base, d)
	if err != nil {
		return nil, saveStatus{}, err
	}
	next, err := base.With(plan.Updates)
	if err != nil {
		return nil, saveStatus{}, err
	}
	stages := saveIntervals(plan.Sources, a.saves.opts)
	err = next.Validate(func(dir string) error {
		if err := checkSetup(dir); err != nil {
			return err
		}
		policy, err := rules.Load(dir)
		if err != nil {
			return err
		}
		stages.applyPolicy(policy.DownloadConfig())
		return nil
	})
	if err != nil {
		return nil, saveStatus{}, err
	}
	return plan, stages, nil
}

func setupIssue(err error) string {
	switch {
	case errors.Is(err, setup.ErrIdentity):
		return "new_service_id_required"
	case errors.Is(err, setup.ErrManaged):
		return "deployment_managed"
	case errors.Is(err, setup.ErrLegacy):
		return "migration_review_required"
	case errors.Is(err, store.ErrFavoriteIdentity):
		return "favorite_identity_unverified"
	case errors.Is(err, store.ErrFavoriteIncomplete):
		return "favorite_incomplete"
	case errors.Is(err, store.ErrFavoriteUnavailable):
		return "favorite_unavailable"
	default:
		return "invalid_setup"
	}
}

func (a *setupApplication) AdminPreview(ctx context.Context, c panel.Change[setup.Draft]) (any, error) {
	return a.admin(ctx, c, "preview")
}

func (a *setupApplication) AdminTest(ctx context.Context, c panel.Change[setup.Draft]) (any, error) {
	return a.admin(ctx, c, "test")
}

func (a *setupApplication) AdminApply(ctx context.Context, c panel.Change[setup.Draft]) (any, error) {
	return a.admin(ctx, c, "apply")
}

func lookupSetup[T any](dir, role, id string, body any) (*setup.Receipt, *T, error) {
	rec, prior, err := setup.Lookup[T](dir, role, id, body)
	if errors.Is(err, setup.ErrRequestConflict) || errors.Is(err, setup.ErrInterrupted) {
		return nil, nil, panel.ErrConflict
	}
	return rec, prior, err
}

func (a *setupApplication) admin(ctx context.Context, c panel.Change[setup.Draft], op string) (any, error) {
	if err := store.CheckConfigWrite(ctx, a.dir); err != nil {
		return nil, err
	}
	if !c.Valid() {
		return nil, panel.ErrInvalid
	}
	var rec *setup.Receipt
	if op == "apply" {
		a.write.Lock()
		defer a.write.Unlock()
		var previous *setupReport
		var err error
		rec, previous, err = lookupSetup[setupReport](a.dir, "admin", c.RequestID, c)
		if err != nil {
			return nil, err
		}
		if previous != nil {
			return *previous, nil
		}
	}
	base, err := rules.ReadSnapshot(a.dir)
	if err != nil {
		return nil, err
	}
	if c.BaseRevision != base.Revision() {
		return nil, panel.ErrConflict
	}
	report := a.report(base)
	if report.Reason != "" {
		return report, nil
	}
	d := *c.Draft
	if d.DriveAuth != nil {
		if !reflect.DeepEqual(d, setup.Draft{DriveAuth: d.DriveAuth}) {
			return nil, panel.ErrInvalid
		}
		return a.driveAuth(ctx, base, report, *d.DriveAuth, op, rec)
	}
	if (op == "test") != (d.Test != nil) {
		return nil, panel.ErrInvalid
	}
	if d.CheckNow {
		if !reflect.DeepEqual(d, setup.Draft{CheckNow: true}) {
			return nil, panel.ErrInvalid
		}
		report.Applied = rec != nil
		report.Reason, err = a.requestCheck(ctx, base, rec, report)
		if report.Reason != "" || err != nil {
			report.Applied = false
		}
		return report, err
	}
	if d.Takeover != "" {
		if !reflect.DeepEqual(d, setup.Draft{Takeover: d.Takeover}) {
			return nil, panel.ErrInvalid
		}
		return a.takeover(ctx, base, report, d.Takeover, rec)
	}
	p, stages, err := a.prepare(base, d)
	if err != nil {
		report.Reason = setupIssue(err)
		return report, nil
	}
	report.ChangedRules, report.ProtectedRules = p.ChangedRules, p.ProtectedRules
	report.Stages = stages
	report.FollowChange, err = p.FollowChange(base, d)
	if err != nil {
		report.Reason = setupIssue(err)
		return report, nil
	}
	needsReview := op != "test" && len(p.ChangedRules) > 0 && !d.ConfirmRoutes
	apply := op == "apply" && !needsReview
	if apply {
		if err = a.bindFollow(ctx, p, base, d, report.FollowChange); err != nil {
			report.Reason = setupIssue(err)
			return report, nil
		}
	}
	for _, name := range rules.DocumentNames {
		raw, ok := p.Updates[name]
		plannedRef := !apply && name == rules.SourcesFile && report.FollowChange.ChangesReference()
		if plannedRef || ok && !bytes.Equal(base.Files[name], raw) {
			report.Changes = append(report.Changes, name)
		}
	}
	if op == "test" {
		report.Checks = storageChecks(ctx, a.dir, a.saves.opts, p.Sources, *d.Test)
		report.Checks = append(report.Checks, connectionChecks(ctx, p, *d.Test)...)
		if d.Test.Library && d.Saving != nil && d.Saving.Follow {
			snap, err := readAccount(ctx, p)
			report.Checks = append(report.Checks, checkResult("favorites", "", setupIssue(err), err == nil))
			if err == nil {
				report.Favorites = &followView{Count: snap.Total}
			}
		}
		return report, nil
	}
	report.PreviousDownloader, err = a.previousDownloader(ctx, p.SwitchedFrom)
	if err != nil {
		return nil, err
	}
	if needsReview {
		report.Reason = "review_routes"
	}
	if !apply {
		return report, nil
	}
	for _, dev := range p.Sources.Drives {
		if dev.Official && !dev.Disabled && slices.ContainsFunc(d.Drives, func(item setup.Drive) bool { return item.ID == dev.ID }) {
			report.Checks = append(report.Checks, checkDrive(ctx, dev, p.Vault))
		}
	}
	verified := make(map[config.Downloader]bool)
	for _, dev := range p.Sources.Downloaders {
		if dev.Drain || !slices.ContainsFunc(d.Downloaders, func(row setup.Downloader) bool { return row.ID == dev.ID && !row.Revoke }) {
			continue
		}
		rows, ok := probeDevice(ctx, dev, p.Vault)
		report.Checks = append(report.Checks, rows...)
		verified[dev] = ok
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err = rec.Start(); err != nil {
		return nil, err
	}
	updated, err := a.publish(ctx, base, p, "admin")
	if err != nil {
		return nil, err
	}
	for dev, ok := range verified {
		if setup.RecordVerification(dev, p.Vault, ok) != nil {
			updated.Reason = "verification_record_failed"
		}
	}
	updated.Checks = report.Checks
	updated.Changes = report.Changes
	updated.FollowChange = report.FollowChange
	updated.PreviousDownloader = report.PreviousDownloader
	return updated, rec.Finish(updated)
}

func (a *setupApplication) publish(ctx context.Context, base *rules.Snapshot, p *setup.Plan, by string) (setupReport, error) {
	var report setupReport
	resume, err := a.saves.pause(ctx)
	if err != nil {
		return report, err
	}
	defer resume()
	if err = p.Vault.Persist(); err != nil {
		return report, err
	}
	rev, err := rules.CommitDocuments(ctx, base, p.Updates, by, checkSetup)
	if rev == "" {
		if actual, e := rules.ReadSnapshot(base.Dir); e == nil && actual.Revision() == base.Revision() {
			_ = p.Vault.Discard()
		}
		if errors.Is(err, rules.ErrStalePlan) {
			err = panel.ErrConflict
		}
		return report, err
	}
	next, _ := base.With(p.Updates)
	report = a.report(next)
	report.Applied = true
	if err != nil {
		report.Reason = "config_audit_failed"
	}
	if p.Retire() != nil {
		report.Reason = "credential_retirement_failed"
	}
	if err = syncEnrollment(ctx, a.dir, p.Sources); err != nil {
		report.Reason = "favorite_setup_pending"
	}
	return report, nil
}

func (a *setupApplication) bindFollow(ctx context.Context, p *setup.Plan, base *rules.Snapshot, d setup.Draft, change setup.FollowChange) error {
	switch change {
	case setup.FollowStop:
		return p.BindFollow(base, registry.FavoriteAccount{}, setup.Saving{})
	case setup.FollowEnable, setup.FollowReset, setup.FollowCheckAccount:
		snap, err := readAccount(ctx, p)
		if err != nil {
			return err
		}
		return p.BindFollow(base, snap.Account, *d.Saving)
	}
	return nil
}

func (a *setupApplication) requestCheck(ctx context.Context, base *rules.Snapshot, rec *setup.Receipt, response any) (string, error) {
	if rec != nil {
		lock, err := rules.LockDirContext(ctx, a.dir)
		if err != nil {
			return "", err
		}
		defer lock.Unlock()
		now, err := rules.ReadSnapshot(a.dir)
		if err != nil || now.Revision() != base.Revision() {
			return "", panel.ErrConflict
		}
	}
	status := a.statusReport(base)
	if status.Reason != "" {
		return status.Reason, nil
	}
	if status.RunningRevision != status.Revision {
		return "", panel.ErrConflict
	}
	s := status.Stages
	if s.Sync.Interval <= 0 && s.Plan.Interval <= 0 && s.Download.Interval <= 0 {
		return "schedule_disabled", nil
	}
	if rec == nil {
		return "", nil
	}
	if err := rec.Start(); err != nil {
		return "", err
	}
	a.saves.checkNow()
	return "", rec.Finish(response)
}
