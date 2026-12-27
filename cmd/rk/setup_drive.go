package main

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
)

type driveAuthView struct {
	State            string `json:"state"`
	Account          string `json:"account,omitempty"`
	AuthorizationURL string `json:"authorization_url,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

type driveBinding struct {
	revision string
	session  <-chan struct{}
	target   config.Drive
	client   *drive.Official
	view     driveAuthView
}

type driveBindings struct {
	mu      sync.Mutex
	pending map[string]*driveBinding
}

func (a *setupApplication) driveAuth(ctx context.Context, base *rules.Snapshot, report setupReport, in setup.DriveAuthorization, op string, rec *setup.Receipt) (any, error) {
	session := panel.SessionContext(ctx)
	if session.Done() == nil || session.Err() != nil {
		return nil, panel.ErrDenied
	}
	target := config.Drive{ID: in.ID, Provider: in.Provider, Destination: in.Destination, Official: true}
	usesCode := in.Operation == "code"
	if !config.ValidServiceID(in.ID) || !target.ValidFolder() || (in.Code != "") != usesCode || usesCode && in.Provider != "quark" {
		return nil, panel.ErrInvalid
	}
	sources, err := config.ParseSources(base.Files[rules.SourcesFile])
	if err != nil {
		return nil, panel.ErrInvalid
	}
	for _, existing := range sources.Drives {
		if existing.ID != target.ID {
			continue
		}
		if existing.Provider != target.Provider || existing.Official && existing.RemoteFolder() != target.RemoteFolder() {
			return nil, panel.ErrConflict
		}
		target.Account = existing.Account
	}
	vault := config.Credentials{DataDir: a.dir}
	if op == "test" && in.Operation == "probe" {
		client, err := officialDrive(vault, target, false)
		view := driveAuthView{State: "blocked", Reason: download.DriveReason(err, "drive_unavailable")}
		if err == nil {
			view = probeAccount(ctx, client)
		}
		report.DriveAuth = &view
		return report, nil
	}
	b := &a.bindings
	b.mu.Lock()
	defer b.mu.Unlock()
	existing := b.pending[in.ID]
	same := existing != nil && existing.revision == base.Revision() && existing.session == session.Done() && existing.target == target
	if op == "test" && in.Operation == "status" {
		if !same {
			return nil, panel.ErrDenied
		}
		view := existing.view
		report.DriveAuth = &view
		return report, nil
	}
	if op != "apply" || rec == nil || in.Operation != "login" && in.Operation != "confirm" && in.Operation != "code" {
		return nil, panel.ErrInvalid
	}
	if existing != nil && existing.view.State == "pending" {
		return nil, panel.ErrConflict
	}
	if in.Operation == "confirm" && (!same || existing.view.State != "confirmation_required") {
		return nil, panel.ErrDenied
	}
	if err = rec.Start(); err != nil {
		return nil, err
	}
	var client *drive.Official
	if in.Operation == "confirm" {
		client = existing.client
	} else {
		client, err = officialDrive(vault, target, true)
	}
	if err != nil {
		report.DriveAuth = &driveAuthView{State: "blocked", Reason: download.DriveReason(err, "drive_unavailable")}
		return report, rec.Finish(report)
	}
	entry := &driveBinding{revision: base.Revision(), session: session.Done(), client: client, target: target, view: driveAuthView{State: "pending"}}
	if b.pending == nil {
		b.pending = make(map[string]*driveBinding)
	}
	b.pending[in.ID] = entry
	// Only the initial state enters the idempotency journal. A provider URL
	// is available through status to the same live browser session only.
	report.DriveAuth = &driveAuthView{State: "pending"}
	if err = rec.Finish(report); err != nil {
		delete(b.pending, in.ID)
		return nil, err
	}
	go b.authorize(session, entry, in)
	return report, nil
}

func (b *driveBindings) authorize(session context.Context, entry *driveBinding, in setup.DriveAuthorization) {
	ctx, cancel := context.WithTimeout(session, 5*time.Minute)
	defer cancel()
	var auth drive.OfficialAuth
	var err error
	if in.Operation == "code" {
		auth, err = entry.client.AuthorizeCode(ctx, in.Code)
	} else {
		auth, err = entry.client.Authorize(ctx, in.Operation == "confirm")
	}
	in.Code = ""
	view := driveAuthView{State: "blocked", Reason: download.DriveReason(err, "drive_authorization")}
	switch {
	case err == nil:
		view = probeAccount(ctx, entry.client)
	case auth.Status == "confirmation_required" && errors.Is(err, drive.ErrOfficialConsent):
		view = driveAuthView{State: "confirmation_required"}
	case auth.Status == "authorization_required" && errors.Is(err, drive.ErrOfficialAuth):
		if link := providerURL(in.Provider, auth.AuthorizationURL()); link != "" {
			view = driveAuthView{State: "authorization_required", AuthorizationURL: link}
		}
	}
	b.mu.Lock()
	if b.pending[in.ID] == entry && session.Err() == nil {
		entry.view = view
	}
	b.mu.Unlock()
	expires, release := context.WithTimeout(session, 5*time.Minute)
	context.AfterFunc(expires, func() {
		defer release()
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.pending[entry.target.ID] == entry {
			delete(b.pending, entry.target.ID)
		}
	})
}

func probeAccount(ctx context.Context, client *drive.Official) driveAuthView {
	c, err := client.Probe(ctx)
	if err == nil && c.Authenticated && c.AccountRef != "" {
		return driveAuthView{State: "authenticated", Account: c.AccountRef}
	}
	return driveAuthView{State: "blocked", Reason: download.DriveReason(err, "drive_authorization")}
}

func providerURL(provider, raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" && u.Port() != "443" || len(raw) > 8192 {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	parent := map[string]string{"baidu": "baidu.com", "quark": "quark.cn"}[provider]
	if parent != "" && (host == parent || strings.HasSuffix(host, "."+parent)) {
		return raw
	}
	return ""
}
