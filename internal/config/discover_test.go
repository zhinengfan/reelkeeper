package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// discoverTestCMS is the site table the discover: cases reference.
const discoverTestCMS = `cms:
  - key: demoalpha
    name: 示例甲
    api: https://alpha.example/api.php/provide/vod/
`

// TestLoadSourcesReadsDiscoverSection: the discover: section
// keeps document order and its source/region/class/site/limit fields, with
// surrounding whitespace removed so a hand-edited YAML is usable.
//
// The separate LoadDiscover entry point is gone (it was dead
// code: every caller already held a *Sources), so this contract is pinned
// through the single loader.
func TestLoadSourcesReadsDiscoverSection(t *testing.T) {
	path := writeConfig(t, "sources.yaml", discoverTestCMS+`discover:
  - source: " TMDB "
    region: " KR "
    limit: 7
  - source: cms
    site: demoalpha
    class: 韩剧
`)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	entries := doc.Discover
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	first := entries[0]
	if first.Source != "tmdb" || first.Region != "KR" || first.Limit != 7 {
		t.Errorf("discover[0] = %+v, want source=tmdb region=KR limit=7", first)
	}
	second := entries[1]
	if second.Source != "cms" || second.Site != "demoalpha" || second.Class != "韩剧" {
		t.Errorf("discover[1] = %+v, want source=cms site=demoalpha class=韩剧", second)
	}
	if second.Limit != 0 {
		t.Errorf("discover[1].limit = %d, want 0 (= default 20)", second.Limit)
	}
}

// TestLoadSourcesAbsentDiscoverSectionIsEmpty pins the backward-compatibility
// signal through LoadSources: no section yields an empty
// slice, so callers keep the built-in `all` order.
func TestLoadSourcesAbsentDiscoverSectionIsEmpty(t *testing.T) {
	path := writeConfig(t, "sources.yaml", "fntv:\n  media_root: /tmp/reelkeeper-test\n")
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	if len(doc.Discover) != 0 {
		t.Errorf("Discover = %+v, want none", doc.Discover)
	}
	if HasDiscoverSection(path) {
		t.Error("HasDiscoverSection = true, want false without a discover: section")
	}
}

// TestLoadSourcesRejectsUnknownDiscoverFields: a misspelled `regions` / `limt`
// must fail the load and name the typo, not
// silently revert to trending (the original "韩剧拉不到" symptom).
func TestLoadSourcesRejectsUnknownDiscoverFields(t *testing.T) {
	path := writeConfig(t, "sources.yaml", discoverTestCMS+`discover:
  - source: tmdb
    regions: KR
    limt: 5
`)
	_, err := LoadSources(path)
	if err == nil {
		t.Fatal("LoadSources succeeded, want an unknown-field error")
	}
	message := err.Error()
	for _, want := range []string{"unknown field", "regions", "limt", "allowed discover fields", "region", "limit"} {
		if !strings.Contains(message, want) {
			t.Errorf("error = %v, want it to contain %q", err, want)
		}
	}
}

// TestLoadSourcesKeepsNonDiscoverSectionsLenient documents why only discover:
// is strict: pan[].base is parsed by internal/source/pan (not by PanSource), and
// the shipped example uses it, so a whole-document KnownFields(true) would reject
// an existing deployment.
func TestLoadSourcesKeepsNonDiscoverSectionsLenient(t *testing.T) {
	path := writeConfig(t, "sources.yaml", discoverTestCMS+`pan:
  - key: quark
    provider: quark
    base: https://so.example.test
    mount_root: /vol02/x
`)
	if _, err := LoadSources(path); err != nil {
		t.Fatalf("LoadSources: %v (only the discover: section is strict)", err)
	}
}

// TestHasDiscoverSection covers the signal used to tell "never
// configured" (keep the built-in `all` order) apart from "configured but the
// document does not load" (fail the discovery step loudly).
func TestHasDiscoverSection(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "absent", yaml: "fntv:\n  media_root: /tmp/x\n", want: false},
		{name: "empty list", yaml: "discover: []\n", want: false},
		{name: "null", yaml: "discover:\n", want: false},
		{name: "rows", yaml: "discover:\n  - source: tmdb\n", want: true},
		{name: "broken rows", yaml: "discover:\n  - source: anilist\n", want: true},
		{name: "wrong shape", yaml: "discover: tmdb\n", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, "sources.yaml", tc.yaml)
			if got := HasDiscoverSection(path); got != tc.want {
				t.Errorf("HasDiscoverSection = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestLoadSourcesDiscoverValidation makes every structural mistake loud at load
// time instead of turning into "discovered=0" inside the serve timer.
func TestLoadSourcesDiscoverValidation(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantMsg string
	}{
		{
			name: "missing source",
			yaml: discoverTestCMS + `discover:
  - region: KR
`,
			wantMsg: "source is required",
		},
		{
			name: "unknown source",
			yaml: discoverTestCMS + `discover:
  - source: anilist
`,
			wantMsg: "unknown source",
		},
		{
			name: "cms without site",
			yaml: discoverTestCMS + `discover:
  - source: cms
    class: 韩剧
`,
			wantMsg: "site is required",
		},
		{
			name: "cms with unknown site",
			yaml: discoverTestCMS + `discover:
  - source: cms
    site: nope
    class: 韩剧
`,
			wantMsg: "not a cms[].key",
		},
		{
			name: "site on non-cms source",
			yaml: discoverTestCMS + `discover:
  - source: tmdb
    site: demoalpha
    region: KR
`,
			wantMsg: "only valid for source: cms",
		},
		{
			name: "negative limit",
			yaml: discoverTestCMS + `discover:
  - source: tmdb
    region: KR
    limit: -1
`,
			wantMsg: "limit -1 must be >= 0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, "sources.yaml", tc.yaml)
			_, err := LoadSources(path)
			if err == nil {
				t.Fatalf("LoadSources succeeded, want an error containing %q", tc.wantMsg)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error = %v, want it to contain %q", err, tc.wantMsg)
			}
		})
	}
}

// TestLoadSourcesExampleDiscoverSection at the loader
// level: the shipped example parses, and the sample really carries a region and
// a cms reference (not an empty placeholder).
func TestLoadSourcesExampleDiscoverSection(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "sources.example.yaml")
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources(%s): %v", path, err)
	}
	if len(doc.Discover) == 0 {
		t.Fatal("example sources.yaml has no discover: entries")
	}
	var sawRegion, sawCMS bool
	for _, entry := range doc.Discover {
		if entry.Limit < 0 {
			t.Errorf("example discover entry %+v has a negative limit", entry)
		}
		if entry.Source == "tmdb" && entry.Region != "" {
			sawRegion = true
		}
		if entry.Source == "cms" && entry.Site != "" {
			sawCMS = true
		}
	}
	if !sawRegion {
		t.Error("example discover: has no tmdb entry with a region")
	}
	if !sawCMS {
		t.Error("example discover: has no cms entry referencing a cms[].key")
	}
}
