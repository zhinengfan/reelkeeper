package pan

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// Site is one pan[] entry of sources.yaml.
//
// The adapter also reads the search URL, which mount-only operations can omit.
type Site struct {
	Key      string `yaml:"key"`      // Stable ID used by routing and events.
	Provider string `yaml:"provider"` // quark / aliyun / 115.
	// MountRoot is the local rclone mount root for this provider, e.g.
	// /mnt/example-drive. It is both the directory pan.Downloader copies
	// from and the path `rk source check` compares against /proc/mounts.
	MountRoot string `yaml:"mount_root"`
	Base      string `yaml:"base"` // PanSou root, required for search.
}

// sitesDocument is the slice of sources.yaml this package reads. Unknown
// top-level keys (cms/bt/fntv) are ignored by yaml.v3.
type sitesDocument struct {
	Pan []Site `yaml:"pan"`
}

// LoadSites reads the pan[] section of a sources.yaml file.
//
// ${VAR} references are expanded exactly like config.LoadSources does, so a
// self-hosted PanSou URL can come from the environment. A missing pan section
// is not an error: it returns an empty slice. Entries without a key, and
// duplicate keys, are rejected because routing and --site rely on the key.
func LoadSites(path string) ([]Site, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("pan: read sources %q: %w", path, err)
	}

	var doc sitesDocument
	if err := yaml.Unmarshal([]byte(config.ExpandEnv(string(raw))), &doc); err != nil {
		return nil, fmt.Errorf("pan: parse sources %q: %w", path, err)
	}

	seen := make(map[string]int, len(doc.Pan))
	for i := range doc.Pan {
		site := &doc.Pan[i]
		site.Key = strings.TrimSpace(site.Key)
		site.Provider = strings.TrimSpace(site.Provider)
		site.MountRoot = strings.TrimSpace(site.MountRoot)
		site.Base = strings.TrimSpace(site.Base)
		if site.Key == "" {
			return nil, fmt.Errorf("pan: sources %q: pan[%d]: key is required", path, i)
		}
		if previous, dup := seen[site.Key]; dup {
			return nil, fmt.Errorf("pan: sources %q: pan[%d]: duplicate key %q (already used by pan[%d])",
				path, i, site.Key, previous)
		}
		seen[site.Key] = i
	}
	return doc.Pan, nil
}

// CloudTypes returns the PanSou cloud_types filter for this entry. The adapter
// currently only knows the quark end of the pipeline; an entry without a
// provider therefore searches quark instead of silently searching everything.
func (s Site) CloudTypes() []string {
	if provider := strings.TrimSpace(s.Provider); provider != "" {
		return []string{provider}
	}
	return []string{defaultCloudType}
}

// Find returns the site whose Key matches. The bool is false when no entry
// matches; callers decide how to describe the available keys.
func Find(sites []Site, key string) (Site, bool) {
	key = strings.TrimSpace(key)
	for _, site := range sites {
		if site.Key == key {
			return site, true
		}
	}
	return Site{}, false
}

// SiteKeys lists the configured keys in order, for error messages.
func SiteKeys(sites []Site) []string {
	keys := make([]string, 0, len(sites))
	for _, site := range sites {
		keys = append(keys, site.Key)
	}
	return keys
}
