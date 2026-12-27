package config

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

type SearchPermissions struct {
	Approved []string `yaml:"approved" json:"approved"`
	Disabled []string `yaml:"disabled" json:"disabled"`
}

func (p SearchPermissions) Validate() error {
	if len(p.Approved)+len(p.Disabled) == 0 {
		return nil
	}
	_, rows := panwire.Catalog()
	known := map[string]bool{}
	for _, r := range rows {
		known[r.ID] = r.Selectable()
	}
	for _, list := range [][]string{p.Approved, p.Disabled} {
		seen := map[string]bool{}
		for _, id := range list {
			if !known[id] || seen[id] {
				return fmt.Errorf("search_permissions: unknown, restricted or duplicate source")
			}
			seen[id] = true
		}
	}
	return nil
}

type Services struct {
	SearchPermissions   SearchPermissions `yaml:"search_permissions,omitempty" json:"search_permissions"`
	Indexers            []Indexer         `yaml:"indexers,omitempty" json:"indexers,omitempty"`
	Downloaders         []Downloader      `yaml:"downloaders,omitempty" json:"downloaders,omitempty"`
	DefaultDownloaderID string            `yaml:"default_downloader_id,omitempty" json:"default_downloader_id,omitempty"`
	Drives              []Drive           `yaml:"drives,omitempty" json:"drives,omitempty"`
	BuiltinSearch       bool              `yaml:"builtin_search,omitempty" json:"builtin_search,omitempty"`
	Automation          Automation        `yaml:"automation,omitempty" json:"automation,omitempty"`
	TMDBCredential      string            `yaml:"tmdb_credential,omitempty" json:"-"`
}

type Automation struct {
	FavoriteRef      string        `yaml:"favorite_ref,omitempty" json:"-"`
	TimeZone         string        `yaml:"time_zone,omitempty" json:"time_zone,omitempty"`
	Enabled          bool          `yaml:"enabled" json:"enabled"`
	SyncInterval     time.Duration `yaml:"sync_interval,omitempty" json:"sync_interval,omitempty"`
	PlanInterval     time.Duration `yaml:"plan_interval,omitempty" json:"plan_interval,omitempty"`
	DownloadInterval time.Duration `yaml:"download_interval,omitempty" json:"download_interval,omitempty"`
}

type Indexer struct {
	ID         string `yaml:"id" json:"id"`
	Name       string `yaml:"name,omitempty" json:"name,omitempty"`
	Driver     string `yaml:"driver" json:"driver"`
	URL        string `yaml:"url" json:"url"`
	APIKeyEnv  string `yaml:"apikey_env,omitempty" json:"apikey_env,omitempty"`
	Credential string `yaml:"credential_ref,omitempty" json:"-"`
	IndexerIDs []int  `yaml:"indexer_ids,omitempty" json:"indexer_ids,omitempty"`
	Disabled   bool   `yaml:"disabled,omitempty" json:"disabled,omitempty"`
}

type Downloader struct {
	ID          string `yaml:"id" json:"id"`
	Name        string `yaml:"name,omitempty" json:"name,omitempty"`
	Driver      string `yaml:"driver" json:"driver"`
	URL         string `yaml:"url,omitempty" json:"url,omitempty"`
	SavePath    string `yaml:"save_path" json:"save_path"`
	Category    string `yaml:"category" json:"category"`
	UsernameEnv string `yaml:"username_env,omitempty" json:"username_env,omitempty"`
	PasswordEnv string `yaml:"password_env,omitempty" json:"password_env,omitempty"`
	Credential  string `yaml:"credential_ref,omitempty" json:"-"`
	Drain       bool   `yaml:"drain,omitempty" json:"drain,omitempty"`
}

type Drive struct {
	ID          string `yaml:"id" json:"id"`
	Name        string `yaml:"name,omitempty" json:"name,omitempty"`
	Provider    string `yaml:"provider" json:"provider"`
	Root        string `yaml:"root" json:"root"`
	Account     string `yaml:"account,omitempty" json:"account,omitempty"`
	Destination string `yaml:"destination,omitempty" json:"destination,omitempty"`
	Official    bool   `yaml:"official,omitempty" json:"official,omitempty"`
	Disabled    bool   `yaml:"disabled,omitempty" json:"disabled,omitempty"`
}

var serviceID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
var environmentName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func ValidServiceID(id string) bool { return serviceID.MatchString(id) }

func Endpoint(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", fmt.Errorf("expected an HTTP(S) address without embedded credentials, query or fragment")
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/"), nil
}

func (d Drive) RemoteFolder() string {
	if d.Provider == "baidu" && d.Official && d.Destination == "" {
		return "/apps/bdpan"
	}
	return d.Destination
}

func (d Drive) ValidFolder() bool { return drive.ValidDestination(d.Provider, d.RemoteFolder()) }

var driveAccount = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (d Drive) Identity() string {
	binding := fmt.Sprintf("%s\x00%s\x00%s\x00%t", d.Provider, d.Account, d.Root, d.Official)
	if d.Official {
		binding += "\x00" + d.RemoteFolder()
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(binding)))
}

func (d Downloader) Identity() string {
	address, _ := Endpoint(d.URL)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(d.Driver+"\x00"+address)))
}

func (d Downloader) Scope() string { return "downloader/" + d.ID + "/" + d.Identity() }

func (i Indexer) Scope() string {
	address, _ := Endpoint(i.URL)
	return fmt.Sprintf("indexer/%s/%x", i.ID, sha256.Sum256([]byte(i.Driver+"\x00"+address)))
}

// Deployed resolves the address without copying an environment override into YAML.
func (f FNTVConfig) Deployed() (FNTVConfig, bool) {
	base := fntv.BaseFromEnv()
	if base != "" {
		f.Base = base
	}
	return f, base != ""
}

// Scope always binds to the selected address, including an explicit CLI override.
func (f FNTVConfig) Scope() string {
	base, err := Endpoint(strings.TrimSpace(f.Base))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("fntv/%x", sha256.Sum256([]byte(base)))
}

func (d Downloader) Validate() error {
	if !ValidServiceID(d.ID) {
		return fmt.Errorf("invalid downloader id")
	}
	switch d.Driver {
	case "transmission", "qbittorrent", "fnos":
	default:
		return fmt.Errorf("downloader %s: unsupported driver", d.ID)
	}
	if d.URL != "" || d.Driver != "fnos" {
		if _, err := Endpoint(d.URL); err != nil {
			return fmt.Errorf("downloader %s: %w", d.ID, err)
		}
	}
	if !validRoot(d.SavePath) {
		return fmt.Errorf("downloader %s: save_path must be an absolute directory other than /", d.ID)
	}
	if strings.TrimSpace(d.Category) == "" || strings.ContainsAny(d.Category, "\x00\n\r,") {
		return fmt.Errorf("downloader %s: set an explicit category", d.ID)
	}
	for _, name := range []string{d.UsernameEnv, d.PasswordEnv} {
		if name != "" && !environmentName.MatchString(name) {
			return fmt.Errorf("downloader %s: invalid environment name", d.ID)
		}
	}
	return nil
}

func (i Indexer) Validate() error {
	if !ValidServiceID(i.ID) || i.Driver != "prowlarr" && i.Driver != "torznab" {
		return fmt.Errorf("invalid indexer id or driver")
	}
	if _, err := Endpoint(i.URL); err != nil {
		return fmt.Errorf("indexer %s: %w", i.ID, err)
	}
	if i.APIKeyEnv != "" && !environmentName.MatchString(i.APIKeyEnv) {
		return fmt.Errorf("indexer %s: invalid environment name", i.ID)
	}
	for _, id := range i.IndexerIDs {
		if id <= 0 || i.Driver != "prowlarr" {
			return fmt.Errorf("indexer %s: indexer_ids must be positive Prowlarr IDs", i.ID)
		}
	}
	return nil
}

func validRoot(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Dir(path) != path && !strings.ContainsAny(path, "\x00\n\r")
}

func (s Services) Validate() error {
	if err := s.SearchPermissions.Validate(); err != nil {
		return err
	}
	if s.Automation.TimeZone != "" {
		if _, err := time.LoadLocation(s.Automation.TimeZone); err != nil {
			return fmt.Errorf("automation.time_zone: unknown time zone")
		}
	}
	if len(s.Indexers) > 32 || len(s.Downloaders) > 32 || len(s.Drives) > 32 {
		return fmt.Errorf("configure at most 32 instances of each service")
	}
	seen := map[string]bool{}
	for _, i := range s.Indexers {
		if err := i.Validate(); err != nil {
			return err
		}
		if seen[i.ID] {
			return fmt.Errorf("duplicate indexer id %q", i.ID)
		}
		seen[i.ID] = true
	}
	seen = map[string]bool{}
	endpoints := map[string]bool{}
	haveDefault := false
	for _, d := range s.Downloaders {
		if err := d.Validate(); err != nil {
			return err
		}
		if seen[d.ID] {
			return fmt.Errorf("duplicate downloader id %q", d.ID)
		}
		if endpoints[d.Identity()] {
			return fmt.Errorf("downloader %s duplicates a device; verify the original instance", d.ID)
		}
		seen[d.ID], endpoints[d.Identity()] = true, true
		if d.ID == s.DefaultDownloaderID && !d.Drain {
			haveDefault = true
		}
	}
	if !haveDefault && (s.DefaultDownloaderID != "" || len(s.Downloaders) > 0) {
		return fmt.Errorf("default_downloader_id must select an instance accepting new jobs")
	}
	seen = map[string]bool{}
	for _, d := range s.Drives {
		if !ValidServiceID(d.ID) || seen[d.ID] {
			return fmt.Errorf("invalid or duplicate drive id")
		}
		seen[d.ID] = true
		if d.Provider != "quark" && d.Provider != "baidu" && d.Provider != "aliyun" {
			return fmt.Errorf("drive %s: unsupported provider", d.ID)
		}
		if d.Official && (!d.ValidFolder() || !driveAccount.MatchString(d.Account)) {
			return fmt.Errorf("drive %s: official transfer requires a supported provider and account", d.ID)
		}
		if d.Official && d.Root == "" {
			continue
		}
		if !validRoot(d.Root) {
			return fmt.Errorf("drive %s: an absolute delivery directory is required", d.ID)
		}
		for _, other := range s.Drives {
			if other.ID != d.ID && (other.Root == d.Root || strings.HasPrefix(other.Root, d.Root+string(filepath.Separator))) {
				return fmt.Errorf("drive roots must not overlap")
			}
		}
	}
	for _, duration := range []time.Duration{s.Automation.SyncInterval, s.Automation.PlanInterval, s.Automation.DownloadInterval} {
		if duration != 0 && (duration < time.Second || duration > 24*time.Hour) {
			return fmt.Errorf("automation intervals must be between 1s and 24h")
		}
	}
	return nil
}
