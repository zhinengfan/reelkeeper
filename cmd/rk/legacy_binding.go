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

type legacyBindings struct {
	catalog   config.Services
	originals int
}

func readLegacyBindings(base *rules.Snapshot) (legacyBindings, error) {
	old, issues := legacySources(base)
	if len(issues) > 0 {
		return legacyBindings{}, errors.New(strings.Join(issues, ". "))
	}
	catalog, err := legacyCatalog(old)
	return legacyBindings{catalog: catalog, originals: len(old.BT)}, err
}

func resolveRestoredBT(base *rules.Snapshot) (store.LegacyBTResolver, error) {
	bindings, err := readLegacyBindings(base)
	return bindings.resolve, err
}

func migrateLegacyBindings(m store.Maintenance) func(context.Context, string, string) error {
	return func(ctx context.Context, dir, migrationID string) error {
		base, err := rules.ReadSnapshot(dir)
		if err != nil {
			return err
		}
		bindings, err := readLegacyBindings(base)
		if err != nil {
			return fmt.Errorf("%w. %w", store.ErrMaintenance, err)
		}
		var plan *setup.Plan
		if bindings.originals > 0 {
			plan, err = setup.SplitLegacyBT(base, bindings.catalog)
			if err != nil {
				return fmt.Errorf("%w. Cannot split bt[] safely. Check sources.yaml for conflicts", store.ErrMaintenance)
			}
			bindings.catalog = plan.Sources.Services
		}
		if err := m.FillLegacyBTRoutes(ctx, dir, migrationID, bindings.resolve); err != nil {
			return err
		}
		if plan == nil {
			return nil
		}
		_, err = rules.CommitDocuments(ctx, base, plan.Updates, migrationID, checkSetup)
		return err
	}
}

func (b legacyBindings) resolve(a *registry.DownloadAttempt) (string, error) {
	if a == nil {
		if b.originals != 1 {
			return "", errors.New("no attempt and no unique original bt[] default. Verify the original deployment")
		}
		return download.LegacyBTRoute(b.catalog.Downloaders[0]), nil
	}
	for _, d := range b.catalog.Downloaders {
		if a.DownloaderKind == rules.SourceKindBT && d.Driver == "qbittorrent" && d.ID == a.DownloaderInstanceID &&
			a.SavePath != nil && filepath.Clean(*a.SavePath) == d.SavePath && a.Category != nil && *a.Category == d.Category {
			return download.LegacyBTRoute(d), nil
		}
	}
	return "", errors.New("the original BT instance, save path or category does not match the recorded attempt")
}

func legacySources(base *rules.Snapshot) (*config.Sources, []string) {
	raw := base.Files[rules.SourcesFile]
	old, err := config.ParseSources(raw)
	if err != nil {
		return nil, []string{"cannot read sources.yaml for BT migration"}
	}
	if old.BT == nil {
		return old, nil
	}
	// Decoding directly into []BTSource drops null entries. Compare literal
	// settings before setup can publish an expanded environment value.
	var original struct {
		BT []*config.BTSource `yaml:"bt"`
	}
	if yaml.Unmarshal(raw, &original) != nil || len(original.BT) != len(old.BT) {
		return nil, []string{"empty or ambiguous bt[] entries"}
	}
	var issues []string
	seen := make(map[string]int)
	for n, site := range old.BT {
		if original.BT[n] == nil || *original.BT[n] != site {
			issues = append(issues, fmt.Sprintf("bt[%d] requires literal settings and credential environment names only", n))
		}
		key := strings.TrimSpace(site.Key)
		if first, ok := seen[key]; ok {
			issues = append(issues, fmt.Sprintf("bt[%d] has a duplicate key matching bt[%d]", n, first))
		} else if key == "" {
			issues = append(issues, fmt.Sprintf("bt[%d] has a missing key", n))
		} else {
			seen[key] = n
		}
	}
	if len(old.BT) > 0 && (len(old.Indexers)+len(old.Downloaders) != 0 || old.DefaultDownloaderID != "") {
		issues = append(issues, "bt[] conflicts with separate indexers, downloaders or a default downloader")
	}
	return old, issues
}

func legacyCatalog(old *config.Sources) (config.Services, error) {
	if len(old.BT) == 0 {
		if len(old.Downloaders) > 0 && old.Services.Validate() != nil {
			return config.Services{}, errors.New("check sources.yaml for invalid or conflicting service identities")
		}
		return old.Services, nil
	}
	var catalog config.Services
	for n, site := range old.BT {
		i, d, err := legacyBTPair(n, site)
		if err != nil {
			return config.Services{}, err
		}
		d.SavePath = filepath.Clean(strings.TrimSpace(d.SavePath))
		d.Category = strings.TrimSpace(d.Category)
		if d.Driver != "qbittorrent" || d.Validate() != nil || i.Validate() != nil {
			return config.Services{}, fmt.Errorf("bt[%d] requires a valid key, Prowlarr and qBittorrent endpoints, absolute save path and category", n)
		}
		if !setup.Managed(i.APIKeyEnv) || !setup.Managed(d.UsernameEnv) || !setup.Managed(d.PasswordEnv) {
			return config.Services{}, fmt.Errorf("bt[%d] lacks the original indexer or downloader credentials. Restore the deployment environment to verify the old default", n)
		}
		catalog.Indexers = append(catalog.Indexers, i)
		catalog.Downloaders = append(catalog.Downloaders, d)
	}
	// All pairs must be usable. The old executor chose the first usable pair.
	catalog.DefaultDownloaderID = catalog.Downloaders[0].ID
	if err := catalog.Validate(); err != nil {
		return config.Services{}, errors.New("bt[] has duplicate keys, repeated downloader devices or too many entries. Check every original instance")
	}
	return catalog, nil
}
