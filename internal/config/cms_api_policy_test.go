package config

import (
	"testing"
	"time"
)

func TestPlaybackSplitConcurrencyDefaultsAndValidation(t *testing.T) {
	rules := PlaybackRules{}.WithDefaults()
	if rules.CMSConcurrency != 4 || rules.MediaConcurrency != 4 {
		t.Fatalf("split concurrency = %d/%d, want 4/4", rules.CMSConcurrency, rules.MediaConcurrency)
	}
	if rules.Validate() != nil {
		t.Fatal("default playback policy is invalid")
	}
	for name, rules := range map[string]PlaybackRules{
		"negative cms":   {CMSConcurrency: -1},
		"negative media": {MediaConcurrency: -1},
	} {
		if err := rules.Validate(); err == nil {
			t.Errorf("%s: accepted negative concurrency", name)
		}
	}
}

func TestLoadSourcesStrictSiteAPIPolicy(t *testing.T) {
	path := writeConfig(t, "sources.yaml", `cms:
  - key: slowcms
    name: 严格站
    api: https://slowcms.test/api.php/provide/vod/
    alive: true
    api_policy:
      playback: {burst: 2, refill_interval: 1s, max_in_flight: 1}
      background: {burst: 1, refill_interval: 1s, max_in_flight: 1}
`)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatal(err)
	}
	policy := doc.CMS[0].APIPolicy
	if policy.Playback.Burst != 2 || policy.Background.Burst != 1 ||
		policy.Playback.RefillInterval != time.Second || policy.Playback.MaxInFlight != 1 {
		t.Fatalf("loaded strict policy = %+v", policy)
	}
}

func TestOnlyConfiguredPurposeHasSiteLimit(t *testing.T) {
	path := writeConfig(t, "sources.yaml", `cms:
  - key: limited
    name: Test station
    api: https://station.example/api
    api_policy:
      playback: {burst: 3, refill_interval: 2s, max_in_flight: 2}
`)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatal(err)
	}
	want := CMSAPIPolicy{Playback: CMSAPIRate{Burst: 3, RefillInterval: 2 * time.Second, MaxInFlight: 2}}
	if got := doc.CMS[0].APIPolicy; got != want {
		t.Errorf("policy = %+v, want %+v", got, want)
	}
}

func TestLoadSourcesCMSKeyMatchesDiscoveryAndPolicy(t *testing.T) {
	path := writeConfig(t, "sources.yaml", `cms:
  - key: " slowcms "
    name: Test station
    api: https://station.example.test/api
discover:
  - source: cms
    site: slowcms
`)
	sources, err := LoadSources(path)
	if err != nil {
		t.Fatal(err)
	}
	site := sources.CMS[0]
	if site.Key != sources.Discover[0].Site || site.APIPolicy != (CMSAPIPolicy{}) {
		t.Fatalf("site key %q, discovery key %q, playback burst %d", site.Key, sources.Discover[0].Site, site.APIPolicy.Playback.Burst)
	}
}

func TestLoadSourcesExplicitZeroAPIRate(t *testing.T) {
	const station = `cms:
  - key: station
    name: Test station
    api: https://station.example.test/api
    api_policy:
      playback: `
	for _, rate := range []string{"{burst: 0}", "{burst: 0, refill_interval: 0s, max_in_flight: 0}"} {
		if _, err := LoadSources(writeConfig(t, "sources.yaml", station+rate)); err == nil {
			t.Errorf("accepted an explicit playback rate %s", rate)
		}
	}

	sources, err := LoadSources(writeConfig(t, "sources.yaml", station+"{burst: 3, refill_interval: 2s, max_in_flight: 1}"))
	if err != nil {
		t.Fatal(err)
	}
	if got := sources.CMS[0].APIPolicy.Playback; got != (CMSAPIRate{Burst: 3, RefillInterval: 2 * time.Second, MaxInFlight: 1}) {
		t.Errorf("configured playback rate = %+v", got)
	}
}
