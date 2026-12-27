package setup

import (
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func (s Saving) validate() error {
	if !s.Manual && !s.Intent && !s.Follow {
		return nil
	}
	if len(s.Kinds) == 0 || len(s.Kinds) > 2 {
		return ErrInvalid
	}
	for i, k := range s.Kinds {
		if (k != "bt" && k != "pan") || slices.Contains(s.Kinds[:i], k) {
			return ErrInvalid
		}
	}
	if ok, known := rules.MeetsQualityFloor(s.Preferred, s.Minimum); !known || !ok || s.Minimum == "" || s.Preferred == "" {
		return ErrInvalid
	}
	if s.Follow {
		if len(s.Seasons) == 0 || len(s.Seasons) > 100 {
			return ErrInvalid
		}
		for i, n := range s.Seasons {
			if n < 1 || n > 9999 || slices.Contains(s.Seasons[:i], n) {
				return ErrInvalid
			}
		}
	}
	return nil
}

func (p *Plan) saveRules(raw []byte, v Saving) error {
	if err := v.validate(); err != nil {
		return err
	}
	doc, err := parse(raw)
	if err != nil {
		return err
	}
	download := doc.section("download")
	doc.set(download, "auto", v.Intent || v.Follow)
	if !v.Manual && !v.Intent && !v.Follow {
		v.Kinds = nil
	}
	doc.set(download, "kinds", v.Kinds)
	doc.set(download, "skip_failed_sources", v.SkipFailedSources)
	if v.Packs {
		if v.Intent || v.Follow {
			doc.set(download, "allow_pack", "auto")
		} else {
			doc.set(download, "allow_pack", "manual")
		}
	} else {
		doc.set(download, "allow_pack", false)
	}
	var automatic []string
	if v.Intent {
		automatic = append(automatic, "intent")
	}
	if v.Follow {
		automatic = append(automatic, "follow_favorite")
	}
	if len(automatic) == 0 {
		doc.remove(download, "auto_grants")
	} else {
		doc.set(download, "auto_grants", automatic)
	}

	routing := doc.child(doc.root, "routing", yaml.SequenceNode)
	managed := map[string]*yaml.Node{}
	var keep []*yaml.Node
	insert := 0
	for i, row := range routing.Content {
		purpose, grant := value(row, "purpose"), value(row, "grant")
		if value(row, "managed_by") == "setup" && purpose == "save" {
			if managed[grant] != nil || field(row, "when") != nil {
				return ErrInvalid
			}
			switch grant {
			case "manual", "intent", "follow_favorite":
				managed[grant] = row
				continue
			default:
				return ErrInvalid
			}
		}
		keep = append(keep, row)
		if purpose == "play" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(value(row, "action")), rules.ActionStream) || purpose == "save" && value(row, "action") == "" {
			p.ProtectedRules = append(p.ProtectedRules, i+1)
			insert = len(keep)
		} else {
			p.ChangedRules = append(p.ChangedRules, i+1)
		}
	}
	var entries []*yaml.Node
	for _, g := range []struct {
		grant  string
		enable bool
	}{{"manual", v.Manual}, {"intent", v.Intent}, {"follow_favorite", v.Follow}} {
		row := managed[g.grant]
		if row == nil {
			row = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			doc.set(row, "managed_by", "setup")
			doc.set(row, "purpose", "save")
			doc.set(row, "grant", g.grant)
		}
		if g.enable {
			doc.set(row, "action", rules.ActionDownload)
			doc.set(row, "prefer", v.Kinds)
			doc.set(row, "preferred_quality", v.Preferred)
			doc.set(row, "min_quality", v.Minimum)
		} else {
			doc.set(row, "action", rules.ActionStream)
			for _, k := range []string{"prefer", "preferred_quality", "min_quality"} {
				doc.remove(row, k)
			}
		}
		entries = append(entries, row)
	}
	routing.Content = slices.Insert(keep, insert, entries...)
	body, err := doc.bytes()
	if err != nil {
		return err
	}
	p.Updates[rules.RulesFile] = body
	return nil
}

func ReadSaving(raw []byte) (Saving, error) {
	var set rules.RuleSet
	if err := yaml.Unmarshal(raw, &set); err != nil {
		return Saving{}, ErrInvalid
	}
	s := Saving{SkipFailedSources: set.Download.SkipFailedSources, Kinds: set.Download.Kinds, Packs: set.Download.AllowPack.Allows(true)}
	if set.Download.Auto {
		s.Intent = len(set.Download.AutoGrants) == 0 || slices.Contains(set.Download.AutoGrants, "intent")
	}
	doc, err := parse(raw)
	if err != nil {
		return Saving{}, err
	}
	list := field(doc.root, "routing")
	if list == nil {
		return s, nil
	}
	for _, row := range list.Content {
		if value(row, "managed_by") != "setup" || value(row, "action") != rules.ActionDownload {
			continue
		}
		switch value(row, "grant") {
		case "manual":
			s.Manual = true
		case "follow_favorite":
			s.Follow = set.Download.Auto && (len(set.Download.AutoGrants) == 0 || slices.Contains(set.Download.AutoGrants, "follow_favorite"))
		}
		s.Preferred, s.Minimum = value(row, "preferred_quality"), value(row, "min_quality")
	}
	return s, nil
}

// SetPreference changes only the preference of enabled, wizard-managed grants.
func (p *Plan) SetPreference(base *rules.Snapshot, preferred string) ([]string, error) {
	doc, err := parse(base.Files[rules.RulesFile])
	if err != nil {
		return nil, err
	}
	list := field(doc.root, "routing")
	if list == nil {
		return nil, ErrInvalid
	}
	var previous []string
	for _, row := range list.Content {
		if value(row, "managed_by") != "setup" || value(row, "purpose") != "save" || value(row, "action") != rules.ActionDownload {
			continue
		}
		minimum := value(row, "min_quality")
		old := strings.TrimSpace(value(row, "preferred_quality"))
		if err := rules.ValidateQuality(preferred, minimum); err != nil {
			return nil, ErrInvalid
		}
		if _, ok := rules.QualityRank(old); !ok {
			return nil, ErrInvalid
		}
		if !slices.Contains(previous, old) {
			previous = append(previous, old)
		}
		doc.set(row, "preferred_quality", preferred)
	}
	if len(previous) == 0 {
		return nil, ErrInvalid
	}
	p.Updates[rules.RulesFile], err = doc.bytes()
	return previous, err
}
