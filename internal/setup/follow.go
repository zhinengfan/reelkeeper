package setup

import (
	"encoding/json"
	"slices"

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
	FollowEnable       FollowChange = "enable"
	FollowStop         FollowChange = "disable"
	FollowReset        FollowChange = "reset"
	FollowCheckAccount FollowChange = "check_account"
	FollowPreference   FollowChange = "preference"
)

func (c FollowChange) ChangesReference() bool {
	return c == FollowEnable || c == FollowStop || c == FollowReset
}

func (p *Plan) FollowChange(base *rules.Snapshot, d Draft) (FollowChange, error) {
	ref := p.Sources.Automation.FavoriteRef
	stop := d.Library != nil && (d.Library.Revoke || !d.Library.Sync)
	if stop && d.Saving != nil && d.Saving.Follow {
		return "", ErrInvalid
	}
	if stop || d.Saving != nil && !d.Saving.Follow {
		if ref != FollowDisabled {
			return FollowStop, nil
		}
		return "", nil
	}
	if d.Saving == nil {
		return "", nil
	}
	prior, err := EffectiveEnrollment(base, ref)
	if err != nil || !prior.Account.Valid() {
		return FollowEnable, nil
	}
	if !prior.Policy.SameScope(d.Saving.followPolicy()) {
		return FollowReset, nil
	}
	if d.Library != nil {
		before, err := config.ParseSources(base.Files[rules.SourcesFile])
		if err != nil || before.FNTv.Base != p.Sources.FNTv.Base || before.FNTv.Credential != p.Sources.FNTv.Credential {
			return FollowCheckAccount, nil
		}
	}
	if prior.Policy.TargetQuality != d.Saving.Preferred {
		return FollowPreference, nil
	}
	return "", nil
}

// BindFollow makes the verified subject and scope part of the same configuration
// commit as the rules. Startup can replay that commit after an interrupted apply.
func (p *Plan) BindFollow(base *rules.Snapshot, account registry.FavoriteAccount, saving Saving) error {
	var ref = FollowDisabled
	old := p.Sources.Automation.FavoriteRef
	if saving.Follow {
		if !account.Valid() || saving.validate() != nil {
			return ErrInvalid
		}
		enrollment := registry.FavoriteEnrollment{Account: account, Policy: saving.followPolicy()}
		if prior, err := Enrollment(p.Vault, old); err == nil && prior.Account == account && prior.Policy.SameScope(enrollment.Policy) {
			return nil
		}
		raw, err := json.Marshal(enrollment)
		if err != nil {
			return err
		}
		ref, err = p.Vault.Stage(followScope, map[string]string{"enrollment": string(raw)})
		if err != nil {
			return err
		}
	}
	if old == ref {
		return nil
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
