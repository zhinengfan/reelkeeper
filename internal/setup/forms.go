package setup

import "github.com/zhinengfan/reelkeeper/internal/config"

type DriveAuthorization struct {
	ID          string `json:"id"`
	Provider    string `json:"provider"`
	Destination string `json:"destination,omitempty"`
	Operation   string `json:"operation"`
	Code        string `json:"code,omitempty"`
}

func (DriveAuthorization) String() string   { return "[private authorization]" }
func (DriveAuthorization) GoString() string { return "[private authorization]" }

type FavoriteMatch struct {
	ID      string `json:"id"`
	TMDBID  int64  `json:"tmdb_id"`
	Confirm string `json:"confirm,omitempty"`
}

type Draft struct {
	DriveAuth           *DriveAuthorization       `json:"drive_auth,omitempty"`
	SearchPermissions   *config.SearchPermissions `json:"search_permissions,omitempty"`
	MediaRoot           string                    `json:"media_root,omitempty"`
	ServeURL            string                    `json:"serve_url,omitempty"`
	CMS                 []CMS                     `json:"cms,omitempty"`
	Metadata            *Key                      `json:"metadata,omitempty"`
	Library             *Library                  `json:"library,omitempty"`
	Indexers            []Indexer                 `json:"indexers,omitempty"`
	Downloaders         []Downloader              `json:"downloaders,omitempty"`
	DefaultDownloaderID string                    `json:"default_downloader_id,omitempty"`
	Drives              []Drive                   `json:"drives,omitempty"`
	BuiltinSearch       *bool                     `json:"builtin_search,omitempty"`
	Schedule            *Schedule                 `json:"schedule,omitempty"`
	Saving              *Saving                   `json:"saving,omitempty"`
	Test                *TestScope                `json:"test,omitempty"`
	ConfirmRoutes       bool                      `json:"confirm_routes,omitempty"`
	ConfirmAccount      string                    `json:"confirm_account,omitempty"`
	Takeover            string                    `json:"takeover,omitempty"`
	CheckNow            bool                      `json:"check_now,omitempty"`
	Match               *FavoriteMatch            `json:"match,omitempty"`
}

type TestScope struct {
	Playback   bool `json:"playback"`
	Save       bool `json:"save"`
	Library    bool `json:"library"`
	Metadata   bool `json:"metadata"`
	WritePaths bool `json:"write_paths"`
}

type CMS struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Referer  string `json:"referer,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
}

type Key struct {
	APIKey string `json:"api_key,omitempty"`
	Revoke bool   `json:"revoke,omitempty"`
}

type Library struct {
	ScanLibrary *string `json:"scan_library,omitempty"`
	Base        string  `json:"base"`
	Sync        bool    `json:"sync"`
	Token       string  `json:"token,omitempty"`
	Salt        string  `json:"salt,omitempty"`
	Key
}

type Indexer struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Driver     string `json:"driver"`
	Disabled   bool   `json:"disabled,omitempty"`
	IndexerIDs []int  `json:"indexer_ids,omitempty"`
	Key
}

type Downloader struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url,omitempty"`
	Driver   string `json:"driver"`
	SavePath string `json:"save_path"`
	Category string `json:"category"`
	Drain    bool   `json:"drain,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Revoke   bool   `json:"revoke,omitempty"`
}

type Drive struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Provider    string `json:"provider"`
	Root        string `json:"root"`
	Official    bool   `json:"official,omitempty"`
	Account     string `json:"account,omitempty"`
	Destination string `json:"destination,omitempty"`
	Disabled    bool   `json:"disabled,omitempty"`
}

type Schedule struct {
	Enabled         bool   `json:"enabled"`
	TimeZone        string `json:"time_zone,omitempty"`
	SyncSeconds     int64  `json:"sync_seconds,omitempty"`
	PlanSeconds     int64  `json:"plan_seconds,omitempty"`
	DownloadSeconds int64  `json:"download_seconds,omitempty"`
}

type Saving struct {
	SkipFailedSources bool     `json:"skip_failed_sources"`
	Kinds             []string `json:"kinds"`
	Preferred         string   `json:"preferred"`
	Minimum           string   `json:"minimum"`
	Packs             bool     `json:"packs"`
	Manual            bool     `json:"manual"`
	Intent            bool     `json:"intent"`
	Follow            bool     `json:"follow"`
	Seasons           []int    `json:"seasons,omitempty"`
	FutureSeasons     bool     `json:"future_seasons,omitempty"`
}
