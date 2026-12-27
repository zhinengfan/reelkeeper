package setup

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

const FollowDisabled = "off"
const followScope = "favorite-enrollment"

func Enrollment(vault config.Credentials, ref string) (registry.FavoriteEnrollment, error) {
	var e registry.FavoriteEnrollment
	if ref == "" || ref == FollowDisabled {
		return e, nil
	}
	raw, err := vault.Value(followScope, ref, "enrollment", "")
	if err != nil || json.Unmarshal([]byte(raw), &e) != nil || !e.Account.Valid() {
		return e, ErrInvalid
	}
	return e, nil
}

func EffectiveEnrollment(base *rules.Snapshot, ref string) (registry.FavoriteEnrollment, error) {
	e, err := Enrollment(config.Credentials{DataDir: base.Dir}, ref)
	if err != nil || !e.Account.Valid() || e.Policy.MinQuality == "" {
		return e, err
	}
	s, err := ReadSaving(base.Files[rules.RulesFile])
	if err == nil && s.Follow {
		e.Policy.TargetQuality = s.Preferred
	}
	return e, err
}

func (s Saving) followPolicy() registry.FavoritePolicy {
	seasons := slices.Clone(s.Seasons)
	slices.Sort(seasons)
	return registry.FavoritePolicy{
		Seasons: seasons, FutureSeasons: s.FutureSeasons, Kinds: s.Kinds,
		TargetQuality: s.Preferred, MinQuality: s.Minimum, AllowPack: s.Packs,
	}
}

type FollowChange string

const (
	FollowEnable        FollowChange = "enable"
	FollowStop          FollowChange = "disable"
	FollowReset         FollowChange = "reset"
	FollowCheckAccount  FollowChange = "check_account"
	FollowSwitchAccount FollowChange = "switch_account"
	FollowPreference    FollowChange = "preference"
)

func (c FollowChange) ChangesReference() bool {
	return c == FollowEnable || c == FollowStop || c == FollowReset || c == FollowSwitchAccount
}

type FollowPlan struct {
	Change     FollowChange
	CheckLogin bool
	Enrollment registry.FavoriteEnrollment
}

func (p *Plan) PlanFollow(base *rules.Snapshot, d Draft) (FollowPlan, error) {
	var f FollowPlan
	ref := p.Sources.Automation.FavoriteRef
	stop := d.Library != nil && (d.Library.Revoke || !d.Library.Sync)
	if stop && d.Saving != nil && d.Saving.Follow {
		return f, ErrInvalid
	}
	if stop || d.Saving != nil && !d.Saving.Follow {
		if ref != FollowDisabled {
			f.Change = FollowStop
		}
		return f, nil
	}
	if d.Saving == nil && (!p.loginChanged || ref == "" || ref == FollowDisabled) {
		return f, nil
	}
	prior, err := EffectiveEnrollment(base, ref)
	if err != nil {
		return f, err
	}
	f.Enrollment = prior
	if d.Saving != nil {
		f.Enrollment.Policy = d.Saving.followPolicy()
	}
	f.CheckLogin = p.loginChanged && prior.Account.Valid()
	switch {
	case !prior.Account.Valid():
		f.Change = FollowEnable
	case !prior.Policy.SameScope(f.Enrollment.Policy):
		f.Change = FollowReset
	case f.CheckLogin:
		f.Change = FollowCheckAccount
	case prior.Policy.TargetQuality != f.Enrollment.Policy.TargetQuality:
		f.Change = FollowPreference
	}
	return f, nil
}

// Review binds confirmation to the verified account, its existing favorites
// and the proposed policy. Never include a login or account ID in the response.
func (f *FollowPlan) Review(revision string, snap registry.FavoriteSnapshot) (string, error) {
	prior := f.Enrollment.Account
	f.Enrollment.Account = snap.Account
	if !prior.Valid() || prior == snap.Account {
		return "", nil
	}
	f.Change = FollowSwitchAccount
	members := slices.Clone(snap.Entries)
	slices.SortFunc(members, func(a, b registry.FavoriteEntry) int { return strings.Compare(a.EntryID, b.EntryID) })
	raw, err := json.Marshal(struct {
		Revision string
		Prior    registry.FavoriteAccount
		Next     registry.FavoriteEnrollment
		Members  []registry.FavoriteEntry
	}{revision, prior, f.Enrollment, members})
	if err != nil {
		return "", err
	}
	return digest(raw), nil
}

// BindFollow makes the verified subject and scope part of the same configuration
// commit as the rules. Startup can replay that commit after an interrupted apply.
func (p *Plan) BindFollow(base *rules.Snapshot, f FollowPlan) error {
	if !f.Change.ChangesReference() {
		return nil
	}
	ref := FollowDisabled
	old := p.Sources.Automation.FavoriteRef
	if f.Change != FollowStop {
		if !f.Enrollment.Account.Valid() {
			return ErrInvalid
		}
		raw, err := json.Marshal(f.Enrollment)
		if err != nil {
			return err
		}
		ref, err = p.Vault.Stage(followScope, map[string]string{"enrollment": string(raw)})
		if err != nil {
			return err
		}
	}
	if old != "" && old != FollowDisabled {
		p.retire[old] = followScope
	}
	raw, ok := p.Updates[rules.SourcesFile]
	if !ok {
		raw = base.Files[rules.SourcesFile]
	}
	doc, err := parse(raw)
	if err != nil {
		return err
	}
	doc.set(doc.section("automation"), "favorite_ref", ref)
	p.Updates[rules.SourcesFile], err = doc.bytes()
	if err != nil {
		return err
	}
	p.Sources.Automation.FavoriteRef = ref
	return nil
}
