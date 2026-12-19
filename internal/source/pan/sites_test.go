package pan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSources(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sources.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return path
}

func TestLoadSitesReadsPanSection(t *testing.T) {
	t.Setenv("PANSOU_TEST_BASE", "http://192.0.2.11:8888")
	path := writeSources(t, `cms:
  - key: cms1
    name: CMS One
    api: https://cms.example.com/api.php/provide/vod/
pan:
  - key: quark
    provider: quark
    base: ${PANSOU_TEST_BASE}
    mount_root: /mnt/example-drive
  - key: aliyun
    provider: aliyun
  - key: defaultbase
    provider: quark
`)

	sites, err := LoadSites(path)
	if err != nil {
		t.Fatalf("LoadSites: %v", err)
	}
	if len(sites) != 3 {
		t.Fatalf("sites = %+v, want 3", sites)
	}
	if sites[0].Key != "quark" || sites[0].Provider != "quark" ||
		sites[0].Base != "http://192.0.2.11:8888" ||
		sites[0].MountRoot != "/mnt/example-drive" {
		t.Errorf("sites[0] = %+v", sites[0])
	}
	if got := sites[0].Base; got != "http://192.0.2.11:8888" {
		t.Errorf("EffectiveBase() = %q", got)
	}
	if got := sites[1].Base; got != "" {
		t.Errorf("missing base = %q, want no implicit URL", got)
	}
	if got := sites[2].CloudTypes(); len(got) != 1 || got[0] != "quark" {
		t.Errorf("CloudTypes() = %v, want [quark]", got)
	}
}

func TestLoadSitesWithoutPanSection(t *testing.T) {
	path := writeSources(t, "cms: []\n")
	sites, err := LoadSites(path)
	if err != nil {
		t.Fatalf("LoadSites: %v", err)
	}
	if len(sites) != 0 {
		t.Fatalf("sites = %+v, want none", sites)
	}
}

func TestLoadSitesRejectsMissingAndDuplicateKeys(t *testing.T) {
	missing := writeSources(t, "pan:\n  - provider: quark\n")
	if _, err := LoadSites(missing); err == nil || !strings.Contains(err.Error(), "key is required") {
		t.Fatalf("missing key error = %v", err)
	}

	duplicate := writeSources(t, "pan:\n  - key: quark\n  - key: quark\n")
	if _, err := LoadSites(duplicate); err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("duplicate key error = %v", err)
	}
}

func TestFindAndSiteKeys(t *testing.T) {
	sites := []Site{{Key: "quark"}, {Key: "aliyun"}}
	site, ok := Find(sites, " aliyun ")
	if !ok || site.Key != "aliyun" {
		t.Fatalf("Find = %+v, %v", site, ok)
	}
	if _, ok := Find(sites, "nope"); ok {
		t.Fatal("Find(nope) reported a match")
	}
	if keys := SiteKeys(sites); len(keys) != 2 || keys[0] != "quark" || keys[1] != "aliyun" {
		t.Fatalf("SiteKeys = %v", keys)
	}
}
