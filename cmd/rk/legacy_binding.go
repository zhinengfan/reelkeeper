package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func migrateLegacyBindings(m store.Maintenance) func(context.Context, string, string) error {
	return func(ctx context.Context, dir, migrationID string) error {
		base, err := rules.ReadSnapshot(dir)
		if err != nil {
			return err
		}
		old, err := config.ParseSources(base.Files[rules.SourcesFile])
		if err != nil {
			return errors.New("cannot read sources.yaml for BT migration")
		}
		plan, err := prepareLegacyBT(base, old)
		if err != nil {
			return fmt.Errorf("%w. %w", store.ErrMaintenance, err)
		}
		catalog := old.Services
		if plan != nil {
			catalog = plan.Sources.Services
		} else if len(catalog.Downloaders) > 0 && catalog.Validate() != nil {
			return fmt.Errorf("%w. Check sources.yaml for invalid or conflicting service identities", store.ErrMaintenance)
		}
		resolve := func(a *registry.DownloadAttempt) (string, error) {
			if a == nil {
				if len(old.BT) != 1 {
					return "", errors.New("no attempt and no unique original bt[] default. Verify the original deployment")
				}
				return download.LegacyBTRoute(catalog.Downloaders[0]), nil
			}
			for _, d := range catalog.Downloaders {
				if a.DownloaderKind == rules.SourceKindBT && d.Driver == "qbittorrent" && d.ID == a.DownloaderInstanceID &&
					a.SavePath != nil && filepath.Clean(*a.SavePath) == d.SavePath && a.Category != nil && *a.Category == d.Category {
					return download.LegacyBTRoute(d), nil
				}
			}
			return "", errors.New("the original BT instance, save path or category does not match the recorded attempt")
		}
		if err := m.FillLegacyBTRoutes(ctx, dir, migrationID, resolve); err != nil {
			return err
		}
		if plan == nil {
			return nil
		}
		_, err = rules.CommitDocuments(ctx, base, plan.Updates, migrationID, checkSetup)
		return err
	}
}

func prepareLegacyBT(base *rules.Snapshot, old *config.Sources) (*setup.Plan, error) {
	if old.BT == nil {
		return nil, nil
	}
	// Decoding directly into []BTSource drops null entries. Compare literal
	// settings before setup can publish an expanded environment value.
	var original struct {
		BT []*config.BTSource `yaml:"bt"`
	}
	if yaml.Unmarshal(base.Files[rules.SourcesFile], &original) != nil || len(original.BT) != len(old.BT) {
		return nil, errors.New("empty or ambiguous bt[] entries")
	}
	if len(old.BT) == 0 {
		return nil, nil
	}
	if len(old.Indexers)+len(old.Downloaders) != 0 || old.DefaultDownloaderID != "" {
		return nil, errors.New("bt[] conflicts with separate indexers, downloaders or a default downloader")
	}
	var catalog config.Services
	for n, site := range old.BT {
		if original.BT[n] == nil || *original.BT[n] != site {
			return nil, fmt.Errorf("bt[%d] requires literal settings and credential environment names only", n)
		}
		if strings.TrimSpace(site.Key) == "" {
			return nil, fmt.Errorf("bt[%d] has no key. Verify the original instance before migrating", n)
		}
		i, d := legacyBTPair(site)
		d.SavePath = filepath.Clean(strings.TrimSpace(d.SavePath))
		d.Category = strings.TrimSpace(d.Category)
		if d.Driver != "qbittorrent" || d.Validate() != nil || i.Validate() != nil {
			return nil, fmt.Errorf("bt[%d] requires a valid key, Prowlarr and qBittorrent endpoints, absolute save path and category", n)
		}
		if !setup.Managed(i.APIKeyEnv) || !setup.Managed(d.UsernameEnv) || !setup.Managed(d.PasswordEnv) {
			return nil, fmt.Errorf("bt[%d] lacks the original indexer or downloader credentials. Restore the deployment environment to verify the old default", n)
		}
		catalog.Indexers = append(catalog.Indexers, i)
		catalog.Downloaders = append(catalog.Downloaders, d)
	}
	// All pairs must be usable. The old executor chose the first usable pair.
	catalog.DefaultDownloaderID = catalog.Downloaders[0].ID
	if err := catalog.Validate(); err != nil {
		return nil, errors.New("bt[] has duplicate keys, repeated downloader devices or too many entries. Check every original instance")
	}
	plan, err := setup.Prepare(base, setup.Draft{MigrateBT: true}, &catalog)
	if err != nil {
		return nil, errors.New("cannot split bt[] safely. Check sources.yaml for conflicts")
	}
	return plan, nil
}
