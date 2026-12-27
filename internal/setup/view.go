package setup

import (
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type View struct {
	DownloadOverrides *DownloadOverrides `json:"download_overrides,omitempty"`
	Draft             Draft              `json:"draft"`
	LegacyBT          int                `json:"legacy_bt"`
	Managed           []string           `json:"managed,omitempty"`
	Configured        []string           `json:"configured,omitempty"`
	Verified          []string           `json:"verified,omitempty"`
}

func publicURL(value string) string {
	if value == "" || !safeText(value) {
		return ""
	}
	if _, err := config.Endpoint(value); err != nil {
		return ""
	}
	return value
}

// ReadView constructs a new form. Never echo a request or marshal a source document.
func (o DownloadOverrides) ReadView(base *rules.Snapshot) (View, error) {
	var v View
	var doc config.Sources
	if err := yaml.Unmarshal(base.Files[rules.SourcesFile], &doc); err != nil {
		return v, ErrInvalid
	}
	saving, err := ReadSaving(base.Files[rules.RulesFile])
	if err != nil {
		return v, err
	}
	s := doc.Automation
	d := Draft{
		MediaRoot: doc.FNTv.MediaRoot, ServeURL: publicURL(doc.Playback.ServeURL), DefaultDownloaderID: doc.DefaultDownloaderID,
		BuiltinSearch: &doc.BuiltinSearch, Saving: &saving,
		Schedule: &Schedule{Enabled: s.Enabled, TimeZone: s.TimeZone, SyncSeconds: int64(s.SyncInterval / time.Second), PlanSeconds: int64(s.PlanInterval / time.Second), DownloadSeconds: int64(s.DownloadInterval / time.Second)},
	}
	d.SearchPermissions = &doc.SearchPermissions
	v.LegacyBT = len(doc.BT)
	vault := config.Credentials{DataDir: base.Dir}
	if e, err := Enrollment(vault, doc.Automation.FavoriteRef); err == nil && e.Account.Valid() && doc.SyncUserStateEnabled() {
		d.Saving.Seasons = e.Policy.Seasons
		d.Saving.FutureSeasons = e.Policy.FutureSeasons
	} else {
		d.Saving.Follow = false
	}
	field := func(prefix, key, scope, ref, env string) {
		name := prefix + "." + key
		if Managed(env) {
			v.Managed = append(v.Managed, name)
		} else if value, err := vault.Value(scope, ref, key, ""); err == nil && value != "" {
			v.Configured = append(v.Configured, name)
		}
	}
	field("metadata", "api_key", "tmdb", doc.TMDBCredential, "TMDB_API_KEY")
	if pinned := fntv.BaseFromEnv(); pinned != "" {
		doc.FNTv.Base = pinned
		v.Managed = append(v.Managed, "library.base")
	}
	field("library", "token", doc.FNTv.Scope(), doc.FNTv.Credential, fntv.TokenEnv)
	field("library", "salt", doc.FNTv.Scope(), doc.FNTv.Credential, fntv.AuthXSaltEnv)
	field("library", "api_key", doc.FNTv.Scope(), doc.FNTv.Credential, fntv.AuthXAPIKeyEnv)
	if doc.FNTv.Base != "" || doc.FNTv.Credential != "" || LibraryManaged() {
		d.Library = &Library{Base: publicURL(doc.FNTv.Base), Sync: doc.SyncUserStateEnabled()}
		if doc.FNTv.ScanOnIngest {
			d.Library.ScanLibrary = &doc.FNTv.TVLibraryGUID
		}
	}
	for _, c := range doc.CMS {
		if publicURL(c.API) == "" || c.Referer != "" && publicURL(c.Referer) == "" {
			continue
		}
		d.CMS = append(d.CMS, CMS{ID: c.Key, Name: c.Name, URL: c.API, Referer: c.Referer, Disabled: !c.Alive})
	}
	for _, i := range doc.Indexers {
		d.Indexers = append(d.Indexers, Indexer{ID: i.ID, Name: i.Name, URL: publicURL(i.URL), Driver: i.Driver, IndexerIDs: i.IndexerIDs, Disabled: i.Disabled})
		field("indexers."+i.ID, "api_key", i.Scope(), i.Credential, i.APIKeyEnv)
	}
	if o != (DownloadOverrides{}) {
		target := o.Resolve(config.Downloader{})
		v.DownloadOverrides = &DownloadOverrides{SavePath: target.SavePath, Category: target.Category}
		if o.SavePath != "" {
			v.Managed = append(v.Managed, "downloaders.save_path")
		}
		if o.Category != "" {
			v.Managed = append(v.Managed, "downloaders.category")
		}
	}
	for _, device := range doc.Downloaders {
		device = o.Resolve(device)
		d.Downloaders = append(d.Downloaders, Downloader{ID: device.ID, Name: device.Name, URL: publicURL(device.URL), Driver: device.Driver, SavePath: device.SavePath, Category: device.Category, Drain: device.Drain})
		field("downloaders."+device.ID, "username", device.Scope(), device.Credential, device.UsernameEnv)
		field("downloaders."+device.ID, "password", device.Scope(), device.Credential, device.PasswordEnv)
		if Verified(device, vault) {
			v.Verified = append(v.Verified, device.ID)
		}
	}
	for _, drive := range doc.Drives {
		d.Drives = append(d.Drives, Drive{ID: drive.ID, Name: drive.Name, Provider: drive.Provider, Root: drive.Root, Destination: drive.Destination, Account: drive.Account, Official: drive.Official, Disabled: drive.Disabled})
	}
	v.Draft = d
	return v, nil
}
