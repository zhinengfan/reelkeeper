package main

// Wiring check for CMS endpoint mirrors: sources.yaml rows must reach the
// adapter through one mapping (cmsConfigFromSite), so every CMS consumer sees
// the same ordered endpoint list with its own Referers. The playback site table
// is checked here because it is the consumer that also carries the endpoint's
// identity into the line fetch.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

func TestCMSConfigFromSiteCarriesOrderedEndpoints(t *testing.T) {
	site := config.CMSSource{
		Key:     "demomirror",
		Name:    "示例镜像",
		API:     "https://origin.example/api.php/provide/vod/",
		Referer: "https://origin.example/",
		Alive:   true,
		Endpoints: []config.CMSEndpoint{
			{API: "https://mirror.example/api.php/provide/vod/", Referer: "https://mirror.example/", SharedID: true},
			{API: "https://other.example.test/api.php/provide/vod/", Referer: "https://other.example.test/"},
		},
	}

	cfg := cmsConfigFromSite(site)
	if len(cfg.Endpoints) != 3 {
		t.Fatalf("endpoints = %d, want 3 (legacy api + two mirrors)", len(cfg.Endpoints))
	}
	if cfg.Endpoints[0].API != site.API || cfg.Endpoints[0].Referer != site.Referer || !cfg.Endpoints[0].SharedID {
		t.Errorf("endpoint[0] = %+v, want the legacy api as the shared baseline", cfg.Endpoints[0])
	}
	if cfg.Endpoints[1].API != "https://mirror.example/api.php/provide/vod/" || cfg.Endpoints[1].Referer != "https://mirror.example/" || !cfg.Endpoints[1].SharedID {
		t.Errorf("endpoint[1] = %+v, want the shared mirrorline mirror", cfg.Endpoints[1])
	}
	if cfg.Endpoints[2].SharedID {
		t.Errorf("endpoint[2] = %+v, want shared_id false by default", cfg.Endpoints[2])
	}
}

// TestServeSiteTableKeepsEndpoints pins the playback assembly path: the table
// /hls resolves against must be built from the same mapping, or a mirror would
// work for `rk auto` and silently not for playback.
func TestServeSiteTableKeepsEndpoints(t *testing.T) {
	dir := t.TempDir()
	sources := `cms:
  - key: demomirror
    name: 示例镜像
    api: https://origin.example/api.php/provide/vod/
    referer: https://origin.example/
    alive: true
    endpoints:
      - api: https://mirror.example/api.php/provide/vod/
        referer: https://mirror.example/
        shared_id: true
  - key: disabled
    name: 禁用站
    api: https://disabled.example.test/api.php/provide/vod/
    alive: false
`
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte(sources), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}

	global := &globalOptions{config: dir}
	opts := &serveOptions{}
	byKey, list, _, err := loadPlaybackSetup(global, opts)
	if err != nil {
		t.Fatalf("loadPlaybackSetup: %v", err)
	}
	if len(list) != 1 || len(byKey) != 1 {
		t.Fatalf("sites = %d/%d, want only the alive site", len(list), len(byKey))
	}
	cfg, ok := byKey["demomirror"]
	if !ok {
		t.Fatal("alive site missing from the table")
	}
	if len(cfg.Endpoints) != 2 {
		t.Fatalf("endpoints = %d, want 2 in the playback table", len(cfg.Endpoints))
	}
	if list[0].Endpoints[1].Referer != "https://mirror.example/" {
		t.Errorf("mirror endpoint = %+v, want its own Referer in the stable list", list[0].Endpoints[1])
	}
}
