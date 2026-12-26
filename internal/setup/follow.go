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

// BindFollow makes the verified subject and scope part of the same configuration
// commit as the rules. Startup can replay that commit after an interrupted apply.
func (p *Plan) BindFollow(base *rules.Snapshot, account registry.FavoriteAccount, saving Saving) error {
	var ref = FollowDisabled
	old := p.Sources.Automation.FavoriteRef
	if saving.Follow {
		if !account.Valid() || saving.validate() != nil {
			return ErrInvalid
		}
		seasons := slices.Clone(saving.Seasons)
		slices.Sort(seasons)
		enrollment := registry.FavoriteEnrollment{Account: account, Policy: registry.FavoritePolicy{
			Seasons: seasons, FutureSeasons: saving.FutureSeasons, Kinds: saving.Kinds,
			TargetQuality: saving.Preferred, MinQuality: saving.Minimum, AllowPack: saving.Packs,
		}}
		raw, err := json.Marshal(enrollment)
		if err != nil {
			return err
		}
		if prior, err := p.Vault.Value(followScope, old, "enrollment", ""); err == nil && prior == string(raw) {
			return nil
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
