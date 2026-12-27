package setup

import (
	"github.com/zhinengfan/reelkeeper/internal/config"
)

func (p *Plan) instances(s *document, old *config.Sources, d Draft, o DownloadOverrides) error {
	seen := map[string]bool{}
	for _, i := range d.Indexers {
		if seen[i.ID] || !safeText(i.Name, i.URL, i.Driver) {
			return ErrInvalid
		}
		seen[i.ID] = true
		entry := config.Indexer{ID: i.ID, Driver: i.Driver, URL: i.URL, IndexerIDs: i.IndexerIDs}
		if err := entry.Validate(); err != nil {
			return err
		}
		for _, prev := range old.Indexers {
			if prev.ID == i.ID {
				if prev.Scope() != entry.Scope() {
					return ErrIdentity
				}
				entry.Credential, entry.APIKeyEnv = prev.Credential, prev.APIKeyEnv
			}
		}
		row := s.instance("indexers", "id", i.ID)
		s.set(row, "name", i.Name)
		s.set(row, "url", i.URL)
		s.set(row, "driver", i.Driver)
		s.set(row, "disabled", i.Disabled || i.Revoke)
		if i.IndexerIDs != nil {
			s.set(row, "indexer_ids", i.IndexerIDs)
		}
		if err := p.bind(s, row, "credential_ref", entry.Scope(), entry.Credential, i.Revoke, fieldInput{"api_key", i.APIKey, entry.APIKeyEnv}); err != nil {
			return err
		}
	}
	clear(seen)
	for _, item := range d.Downloaders {
		if seen[item.ID] || !safeText(item.Name, item.URL, item.Driver, item.Category, item.SavePath) {
			return ErrInvalid
		}
		seen[item.ID] = true
		var prior *config.Downloader
		for j := range old.Downloaders {
			if old.Downloaders[j].ID == item.ID {
				prior = &old.Downloaders[j]
				break
			}
		}
		item, err := o.storedTarget(item, prior)
		if err != nil {
			return err
		}
		e := config.Downloader{ID: item.ID, Driver: item.Driver, URL: item.URL, SavePath: item.SavePath, Category: item.Category}
		if err := e.Validate(); err != nil {
			return err
		}
		if prior != nil {
			if prior.Identity() != e.Identity() {
				return ErrIdentity
			}
			e.Credential, e.UsernameEnv, e.PasswordEnv = prior.Credential, prior.UsernameEnv, prior.PasswordEnv
		}
		row := s.instance("downloaders", "id", item.ID)
		s.set(row, "name", item.Name)
		s.set(row, "url", item.URL)
		s.set(row, "driver", item.Driver)
		s.set(row, "save_path", item.SavePath)
		s.set(row, "category", item.Category)
		s.set(row, "drain", item.Drain)
		if err := p.bind(s, row, "credential_ref", e.Scope(), e.Credential, item.Revoke, fieldInput{"username", item.Username, e.UsernameEnv}, fieldInput{"password", item.Password, e.PasswordEnv}); err != nil {
			return err
		}
	}
	if d.DefaultDownloaderID != "" {
		if d.DefaultDownloaderID != old.DefaultDownloaderID && config.ValidServiceID(old.DefaultDownloaderID) {
			p.SwitchedFrom = old.DefaultDownloaderID
		}
		s.set(s.root, "default_downloader_id", d.DefaultDownloaderID)
	}
	clear(seen)
	for _, drive := range d.Drives {
		if seen[drive.ID] || !safeText(drive.Name, drive.Provider, drive.Account, drive.Destination) || (!drive.Official || drive.Root != "") && !validRoot(drive.Root) {
			return ErrInvalid
		}
		seen[drive.ID] = true
		next := config.Drive{Provider: drive.Provider, Official: true, Destination: drive.Destination}
		for _, prev := range old.Drives {
			if prev.ID != drive.ID {
				continue
			}
			changedAccount := prev.Account != "" && prev.Account != drive.Account
			changedDestination := prev.Official && drive.Official && prev.RemoteFolder() != next.RemoteFolder()
			if prev.Provider != drive.Provider || prev.Root != drive.Root || changedAccount || changedDestination {
				return ErrIdentity
			}
		}
		row := s.instance("drives", "id", drive.ID)
		s.set(row, "name", drive.Name)
		s.set(row, "provider", drive.Provider)
		s.set(row, "root", drive.Root)
		s.set(row, "official", drive.Official)
		s.set(row, "account", drive.Account)
		s.set(row, "destination", drive.Destination)
		s.set(row, "disabled", drive.Disabled)
	}
	return nil
}
