package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type followView struct {
	Reason      string               `json:"reason,omitempty"`
	Count       int                  `json:"count"`
	Ignored     int                  `json:"ignored"`
	Unmatched   int                  `json:"unmatched"`
	LastSuccess int64                `json:"last_success,omitempty"`
	Takeover    string               `json:"takeover,omitempty"`
	Plans       []store.FavoritePlan `json:"plans,omitempty"`
}

func readAccount(ctx context.Context, p *setup.Plan) (registry.FavoriteSnapshot, error) {
	base := fntv.BaseFromEnv()
	if base == "" {
		base = p.Sources.FNTv.Base
	}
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

func syncEnrollment(ctx context.Context, dir string, doc *config.Sources) error {
	ref := doc.Automation.FavoriteRef
	if ref == "" {
		return nil
	}
	path := filepath.Join(dir, "registry.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) && ref == setup.FollowDisabled {
		return nil
	}
	e, err := setup.Enrollment(config.Credentials{DataDir: dir}, ref)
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

func takeoverDigest(preview store.FavoritePreview) string {
	b, _ := json.Marshal(preview)
	return fmt.Sprintf("%x", sha256.Sum256(b))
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
		if err != nil {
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
		if v.Ignored > 0 {
			v.Takeover = takeoverDigest(p)
			v.Plans = append(p.Plans, p.UpdatedPlans...)
		}
		return nil
	})
	if err != nil {
		return nil
	}
	return v
}

func (a *setupApplication) takeover(ctx context.Context, base *rules.Snapshot, r setupReport, id string, rec *setup.Receipt) (any, error) {
	v := a.favoriteStatus(ctx)
	if v == nil || id != v.Takeover {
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
	if err != nil || takeoverDigest(p) != id {
		return nil, panel.ErrConflict
	}
	if err = rec.Start(); err != nil {
		return nil, err
	}
	result, err := st.ConfirmFavoriteTakeover(ctx, p, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		return readAccount(ctx, &setup.Plan{Vault: config.Credentials{DataDir: a.dir}, Sources: doc})
	})
	r.Favorites = &followView{Count: result.Count, Reason: result.Reason}
	if err != nil {
		r.Reason = "favorite_review_required"
	} else {
		r.Applied = true
	}
	return r, rec.Finish(r)
}
