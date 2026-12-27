package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type followView struct {
	reviewVersion registry.FavoriteVersion
	trustedSince  int64
	Reason        string               `json:"reason,omitempty"`
	Count         int                  `json:"count"`
	Ignored       int                  `json:"ignored"`
	Unmatched     int                  `json:"unmatched"`
	LastSuccess   int64                `json:"last_success,omitempty"`
	Takeover      string               `json:"takeover,omitempty"`
	Plans         []store.FavoritePlan `json:"plans,omitempty"`
	Estimate      *followEstimate      `json:"estimate,omitempty"`
}

func readAccount(ctx context.Context, p *setup.Plan) (registry.FavoriteSnapshot, error) {
	base := fntvBase("", p.Sources)
	if base == "" || !p.Sources.SyncUserStateEnabled() {
		return registry.FavoriteSnapshot{}, store.ErrFavoriteIdentity
	}
	cfg, err := fntvWithCredentials(p.Vault, p.Sources, base)
	if err != nil {
		return registry.FavoriteSnapshot{}, store.ErrFavoriteIdentity
	}
	client := lifecycle.NewFeiniuClient(lifecycle.FeiniuConfig{BaseURL: base, Token: cfg.Token, Signing: cfg.Signing, Timeout: roundLibrarySyncTimeout})
	ctx, cancel := context.WithTimeout(ctx, roundLibrarySyncTimeout)
	defer cancel()
	return client.FetchFavoriteSnapshot(ctx)
}

func (r *setupReport) prepareFollow(ctx context.Context, p *setup.Plan, base *rules.Snapshot, d setup.Draft, apply bool) error {
	f, err := p.PlanFollow(base, d)
	if err != nil {
		return err
	}
	newBaseline := f.Change == setup.FollowEnable || f.Change == setup.FollowReset
	if d.Test == nil && (f.CheckLogin || apply && newBaseline) {
		snap, err := readAccount(ctx, p)
		if err != nil {
			return err
		}
		if !f.CheckLogin && f.Enrollment.Account.Valid() && f.Enrollment.Account != snap.Account {
			return store.ErrFavoriteIdentity
		}
		r.AccountReview, err = f.Review(r.Revision, snap)
		if err != nil {
			return err
		}
		if f.Change == setup.FollowSwitchAccount {
			r.Favorites = &followView{Count: snap.Total}
		}
	}
	r.FollowChange = f.Change
	if !apply {
		return nil
	}
	if d.ConfirmAccount != r.AccountReview {
		r.Reason = "review_account"
		r.AccountReview = ""
		return nil
	}
	return p.BindFollow(base, f)
}

func syncEnrollment(ctx context.Context, dir string, doc *config.Sources) error {
	ref := doc.Automation.FavoriteRef
	if ref == "" {
		return nil
	}
	path := filepath.Join(dir, "registry.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) && ref == setup.FollowDisabled {
		return nil
	}
	base, err := rules.ReadSnapshot(dir)
	if err != nil {
		return err
	}
	e, err := setup.EffectiveEnrollment(base, ref)
	if err != nil {
		return err
	}
	st, err := store.Open(path)
	if err != nil {
		return err
	}
	defer st.Close()
	if e.Account.Valid() {
		_, err = st.EnableFavoriteFollow(ctx, e)
		return err
	}
	state, err := st.FavoriteStatus(ctx)
	if err != nil || state.Generation == 0 {
		return err
	}
	return st.DisableFavoriteFollow(ctx, state.Generation)
}

func (a *setupApplication) withReader(read func(*store.Store) error) error {
	a.saves.activeMu.RLock()
	if st := a.saves.active; st != nil {
		defer a.saves.activeMu.RUnlock()
		return read(st)
	}
	a.saves.activeMu.RUnlock()
	st, err := store.OpenReadOnly(filepath.Join(a.dir, "registry.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	return read(st)
}

func (a *setupApplication) favoriteStatus(ctx context.Context) *followView {
	v := &followView{}
	err := a.withReader(func(st *store.Store) error {
		state, err := st.FavoriteStatus(ctx)
		if err != nil {
			return err
		}
		v.Reason, v.LastSuccess = state.Reason, state.LastSuccess
		if state.Generation == 0 || state.Reason != "" && state.Reason != store.FavoriteSyncRequired {
			return nil
		}
		p, err := st.PreviewFavoriteTakeover(ctx)
		if err != nil || state.Version() != p.Version {
			v.Reason = store.FavoriteSyncRequired
			return nil
		}
		v.Count = len(p.Members)
		for _, m := range p.Members {
			if m.Disposition == registry.FavoriteIgnored {
				v.Ignored++
			}
			if m.MatchedID <= 0 {
				v.Unmatched++
			}
		}
		if v.Ignored == 0 || state.Reason != "" {
			return nil
		}
		base, err := rules.ReadSnapshot(a.dir)
		if err != nil {
			return err
		}
		v.reviewVersion, v.trustedSince = p.Version, state.TrustedSince
		v.Estimate, v.Takeover, err = a.estimateTakeover(ctx, st, base, p, v.trustedSince)
		if err != nil {
			v.Reason = setupIssue(err)
			return nil
		}
		current, err := st.FavoriteStatus(ctx)
		if err != nil || current.Version() != p.Version || current.Reason != "" {
			v.Takeover, v.Estimate, v.Reason = "", nil, store.FavoriteSyncRequired
			return nil
		}
		v.Plans = slices.Concat(p.Plans, p.UpdatedPlans)
		return nil
	})
	if err != nil {
		return nil
	}
	return v
}

func (a *setupApplication) takeover(ctx context.Context, base *rules.Snapshot, r setupReport, id string, rec *setup.Receipt) (any, error) {
	v := a.favoriteStatus(ctx)
	if v == nil || id == "" || id != v.Takeover {
		return nil, panel.ErrConflict
	}
	r.Favorites = v
	if rec == nil {
		return r, nil
	}
	doc, err := config.ParseSources(base.Files[rules.SourcesFile])
	if err != nil || doc.Automation.FavoriteRef == setup.FollowDisabled || doc.Automation.FavoriteRef == "" {
		return nil, panel.ErrDenied
	}
	resume, err := a.saves.pause(ctx)
	if err != nil {
		return nil, err
	}
	defer resume()
	lock, err := rules.LockDirContext(ctx, a.dir)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	current, err := rules.ReadSnapshot(a.dir)
	if err != nil || current.Revision() != r.Revision {
		return nil, panel.ErrConflict
	}
	st, err := store.Open(filepath.Join(a.dir, "registry.db"))
	if err != nil {
		return nil, err
	}
	defer st.Close()
	p, err := st.PreviewFavoriteTakeover(ctx)
	if err != nil || p.Version != v.reviewVersion {
		return nil, panel.ErrConflict
	}
	stillCurrent := func() bool {
		_, digest, err := a.estimateTakeover(ctx, st, current, p, v.trustedSince)
		return err == nil && digest == id
	}
	if !stillCurrent() {
		return nil, panel.ErrConflict
	}
	if err = rec.Start(); err != nil {
		return nil, err
	}
	result, err := st.ConfirmFavoriteTakeover(ctx, p, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		snapshot, err := readAccount(ctx, &setup.Plan{Vault: config.Credentials{DataDir: a.dir}, Sources: doc})
		// The account read runs outside the registry transaction. Local episode
		// dates, files and manual decisions may have changed during that call.
		if err == nil && !stillCurrent() {
			return registry.FavoriteSnapshot{}, store.ErrVersionConflict
		}
		return snapshot, err
	})
	r.Favorites = &followView{Count: result.Count, Reason: result.Reason}
	if err != nil {
		r.Reason = "favorite_review_required"
	} else {
		r.Applied = true
	}
	return r, rec.Finish(r)
}
