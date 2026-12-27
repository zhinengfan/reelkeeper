package setup

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type Plan struct {
	SwitchedFrom   string
	Updates        map[string][]byte
	Sources        *config.Sources
	Vault          config.Credentials
	ChangedRules   []int
	ProtectedRules []int
	retire         map[string]string
	loginChanged   bool
}

func (o DownloadOverrides) Prepare(base *rules.Snapshot, draft Draft) (*Plan, error) {
	return o.prepare(base, draft, nil)
}

// SplitLegacyBT is used only while upgrading a paused database copy.
func SplitLegacyBT(base *rules.Snapshot, catalog config.Services) (*Plan, error) {
	return (DownloadOverrides{}).prepare(base, Draft{}, &catalog)
}

func (o DownloadOverrides) prepare(base *rules.Snapshot, draft Draft, migrated *config.Services) (*Plan, error) {
	if draft.Match != nil {
		return nil, ErrInvalid
	}
	sources, err := parse(base.Files[rules.SourcesFile])
	if err != nil {
		return nil, err
	}
	p := &Plan{Updates: make(map[string][]byte), Vault: config.Credentials{DataDir: base.Dir}, retire: make(map[string]string)}
	// Allow repairing incomplete entries. The merged document must pass full validation below.
	old := new(config.Sources)
	if err := yaml.Unmarshal([]byte(config.ExpandEnv(string(base.Files[rules.SourcesFile]))), old); err != nil {
		return nil, ErrInvalid
	}
	if len(old.BT) > 0 && (len(draft.Indexers)+len(draft.Downloaders) > 0 || draft.DefaultDownloaderID != "") {
		return nil, ErrLegacy
	}
	if migrated != nil {
		if len(old.BT) == 0 || len(old.Indexers)+len(old.Downloaders) != 0 || len(migrated.Downloaders) != len(old.BT) || len(migrated.Indexers) != len(old.BT) || migrated.Validate() != nil {
			return nil, ErrLegacy
		}
		sources.remove(sources.root, "bt")
		sources.set(sources.root, "indexers", migrated.Indexers)
		sources.set(sources.root, "downloaders", migrated.Downloaders)
		sources.set(sources.root, "default_downloader_id", migrated.DefaultDownloaderID)
		old.Indexers, old.Downloaders, old.DefaultDownloaderID = migrated.Indexers, migrated.Downloaders, migrated.DefaultDownloaderID
	}
	if err = p.edit(sources, old, draft, o); err != nil {
		return nil, err
	}
	if sources.err != nil {
		return nil, sources.err
	}
	raw := base.Files[rules.SourcesFile]
	if sources.dirty || len(raw) == 0 {
		raw, err = sources.bytes()
		if err != nil {
			return nil, err
		}
		p.Updates[rules.SourcesFile] = raw
	}
	p.Sources, err = config.ParseSources(raw)
	if err != nil {
		return nil, ErrInvalid
	}
	for i, d := range p.Sources.Downloaders {
		p.Sources.Downloaders[i] = o.Resolve(d)
	}
	if err = p.Sources.Services.Validate(); err != nil {
		return nil, err
	}
	if _, ok := base.Files[rules.HooksFile]; !ok {
		p.Updates[rules.HooksFile] = []byte("hooks: {}\n")
	}
	if _, ok := base.Files[rules.CorrectionsFile]; !ok {
		p.Updates[rules.CorrectionsFile] = []byte("corrections: []\n")
	}
	if _, ok := base.Files[rules.RulesFile]; !ok {
		p.Updates[rules.RulesFile] = []byte("routing: []\n")
	}
	if draft.Saving != nil {
		if err = p.saveRules(base.Files[rules.RulesFile], *draft.Saving); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *Plan) edit(s *document, old *config.Sources, d Draft, o DownloadOverrides) error {
	if !safeText(d.MediaRoot, d.ServeURL, d.DefaultDownloaderID) {
		return ErrInvalid
	}
	if d.MediaRoot != "" {
		if !validRoot(d.MediaRoot) {
			return ErrInvalid
		}
		s.set(s.section("fntv"), "media_root", d.MediaRoot)
	}
	if d.ServeURL != "" {
		u, err := config.Endpoint(d.ServeURL)
		if err != nil {
			return ErrInvalid
		}
		s.set(s.section("playback"), "serve_url", u)
	}
	for _, c := range d.CMS {
		if !config.ValidServiceID(c.ID) || !safeText(c.Name, c.URL, c.Referer) {
			return ErrInvalid
		}
		if _, err := config.Endpoint(c.URL); err != nil {
			return ErrInvalid
		}
		if c.Referer != "" {
			if _, err := config.Endpoint(c.Referer); err != nil {
				return ErrInvalid
			}
		}
		if strings.TrimSpace(c.Name) == "" {
			c.Name = c.ID
		}
		row := s.instance("cms", "key", c.ID)
		s.set(row, "api", c.URL)
		s.set(row, "name", c.Name)
		s.set(row, "referer", c.Referer)
		s.set(row, "alive", !c.Disabled)
	}
	if k := d.Metadata; k != nil {
		if err := p.bind(s, s.root, "tmdb_credential", "tmdb", old.TMDBCredential, k.Revoke, fieldInput{"api_key", k.APIKey, "TMDB_API_KEY"}); err != nil {
			return err
		}
	}
	if lib := d.Library; lib != nil {
		if err := p.library(s, old.FNTv, *lib); err != nil {
			return err
		}
	}
	if err := p.instances(s, old, d, o); err != nil {
		return err
	}
	if d.SearchPermissions != nil {
		if err := d.SearchPermissions.Validate(); err != nil {
			return ErrInvalid
		}
		s.set(s.root, "search_permissions", *d.SearchPermissions)
	}
	if d.BuiltinSearch != nil {
		s.set(s.root, "builtin_search", *d.BuiltinSearch)
	}
	if a := d.Schedule; a != nil {
		row := s.section("automation")
		if !safeText(a.TimeZone) {
			return ErrInvalid
		}
		s.set(row, "enabled", a.Enabled)
		if a.TimeZone != "" {
			s.set(row, "time_zone", a.TimeZone)
		}
		for _, e := range []struct {
			key string
			sec int64
		}{{"sync_interval", a.SyncSeconds}, {"plan_interval", a.PlanSeconds}, {"download_interval", a.DownloadSeconds}} {
			if e.sec < 0 || e.sec > 86400 {
				return ErrInvalid
			}
			if e.sec > 0 {
				s.set(row, e.key, (time.Duration(e.sec) * time.Second).String())
			}
		}
	}
	return nil
}

func validRoot(path string) bool {
	return safeText(path) && filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Dir(path) != path
}

func (p *Plan) library(s *document, prior config.FNTVConfig, lib Library) error {
	row := s.section("fntv")
	if !safeText(lib.Base) {
		return ErrInvalid
	}
	current, pinned := prior.Deployed()
	base, err := config.Endpoint(lib.Base)
	if err != nil && !(lib.Base == "" && (lib.Revoke || pinned)) {
		return ErrInvalid
	}
	editingLogin := lib.Revoke || lib.Token != "" || lib.Salt != "" || lib.APIKey != ""
	previous, _ := config.Endpoint(prior.Base)
	if pinned {
		target, err := config.Endpoint(current.Base)
		if err != nil || lib.Base != "" && base != target {
			return ErrManaged
		}
		if prior.Base != "" && previous != target && editingLogin {
			return ErrManaged
		}
		base = target
	}
	if lib.Revoke {
		base = current.Base
		lib.Sync = false
	}
	ref := prior.Credential
	changedBase := !pinned && !lib.Revoke && previous != base
	p.loginChanged = editingLogin || changedBase
	// A full replacement or revocation never needs to read an individual
	// field. Verify the old binding before publishing either change.
	if ref != "" && p.loginChanged {
		if _, err := p.Vault.Value(current.Scope(), ref, "", ""); err != nil {
			return ErrManaged
		}
	}
	if changedBase {
		if LibraryManaged() {
			return ErrManaged
		}
		if ref != "" {
			p.retire[ref] = prior.Scope()
		}
		ref = ""
		s.remove(row, "credential_ref")
	}
	if !pinned {
		s.set(row, "base", base)
	}
	s.set(row, "sync_user_state", lib.Sync)
	switch {
	case lib.Revoke:
		s.remove(row, "scan_on_ingest")
	case lib.ScanLibrary != nil:
		guid := strings.TrimSpace(*lib.ScanLibrary)
		if guid != "" {
			if !config.ValidServiceID(guid) {
				return ErrInvalid
			}
			s.set(row, "tv_library_guid", guid)
			s.set(row, "scan_on_ingest", true)
		} else {
			s.remove(row, "scan_on_ingest")
		}
	case changedBase:
		s.remove(row, "scan_on_ingest")
	}
	return p.bind(s, row, "credential_ref", (config.FNTVConfig{Base: base}).Scope(), ref, lib.Revoke,
		fieldInput{"token", lib.Token, fntv.TokenEnv}, fieldInput{"salt", lib.Salt, fntv.AuthXSaltEnv}, fieldInput{"api_key", lib.APIKey, fntv.AuthXAPIKeyEnv})
}

func LibraryManaged() bool {
	return slices.ContainsFunc([]string{fntv.TokenEnv, fntv.AuthXSaltEnv, fntv.AuthXAPIKeyEnv}, Managed)
}

func Managed(env string) bool { return env != "" && strings.TrimSpace(os.Getenv(env)) != "" }

type fieldInput struct{ key, value, env string }

func (p *Plan) bind(s *document, row *yaml.Node, key, scope, old string, revoke bool, inputs ...fieldInput) error {
	changed := false
	for _, f := range inputs {
		if Managed(f.env) && (revoke || f.value != "") {
			return ErrManaged
		}
		if f.value != "" {
			changed = true
		}
	}
	if !changed && !revoke {
		return nil
	}
	if old != "" {
		p.retire[old] = scope
	}
	if revoke {
		if changed {
			return ErrInvalid
		}
		s.remove(row, key)
		return nil
	}
	values := map[string]string{}
	for _, f := range inputs {
		if f.value != "" {
			values[f.key] = f.value
			continue
		}
		previous, err := p.Vault.Value(scope, old, f.key, "")
		if err != nil {
			return err
		}
		if previous != "" {
			values[f.key] = previous
		}
	}
	ref, err := p.Vault.Stage(scope, values)
	if err != nil {
		return err
	}
	s.set(row, key, ref)
	return nil
}

func (p *Plan) Retire() error {
	var err error
	for ref, scope := range p.retire {
		e := p.Vault.Forget(scope, ref)
		if !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}
	return err
}
