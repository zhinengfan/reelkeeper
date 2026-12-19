package config

import (
	"testing"
	"time"
)

// TestPlaybackDefaultsPinTheDocumentedNumbers keeps the built-in policy and the
// shipped example from drifting.
func TestPlaybackDefaultsPinTheDocumentedNumbers(t *testing.T) {
	rules := PlaybackRules{}.WithDefaults()
	if rules.Budget != 8*time.Second {
		t.Errorf("budget = %s, want 8s", rules.Budget)
	}
	if rules.SearchTimeout != 5*time.Second || rules.RequestTimeout != 4*time.Second {
		t.Errorf("timeouts = %s/%s, want 5s/4s", rules.SearchTimeout, rules.RequestTimeout)
	}
	if rules.CMSConcurrency != 4 || rules.MediaConcurrency != 4 || rules.MaxCandidates != 12 {
		t.Errorf("cms/media/max_candidates = %d/%d/%d, want 4/4/12", rules.CMSConcurrency, rules.MediaConcurrency, rules.MaxCandidates)
	}
	if rules.SampleBytes != 256<<10 {
		t.Errorf("sample_bytes = %d, want 262144", rules.SampleBytes)
	}
	if rules.EffectiveCacheTTL() != time.Minute || rules.EffectiveFailureTTL() != time.Minute {
		t.Errorf("ttl = %s/%s, want 60s/60s", rules.EffectiveCacheTTL(), rules.EffectiveFailureTTL())
	}
	if rules.SegmentAttempts != 2 {
		t.Errorf("segment_attempts = %d, want 2", rules.SegmentAttempts)
	}
	if !rules.PositionalOrDefault() {
		t.Error("positional fallback must default to true")
	}
	if rules.TargetThroughputKBps != 2000 || rules.TargetTTFB != 500*time.Millisecond {
		t.Errorf("targets = %d KB/s / %s, want 2000 / 500ms", rules.TargetThroughputKBps, rules.TargetTTFB)
	}
	if rules.Weights != (PlaybackWeights{Throughput: 1, TTFB: 1, Health: 1}) {
		t.Errorf("weights = %+v, want 1/1/1", rules.Weights)
	}
	if len(rules.QualityKeywords) == 0 || rules.QualityWeight <= 0 {
		t.Errorf("quality = %v/%v, want the documented defaults", rules.QualityKeywords, rules.QualityWeight)
	}
}

// TestLoadSourcesPlaybackBlock proves the block is decoded from sources.yaml and
// that an explicit false/0 is honoured (unlike an absent key).
func TestLoadSourcesPlaybackBlock(t *testing.T) {
	path := writeConfig(t, "sources.yaml", `
cms:
  - key: site
    name: 站
    api: https://site.test/api.php/provide/vod/
playback:
  serve_url: http://nas:7570
  budget: 3s
  cms_concurrency: 2
  media_concurrency: 3
  cache_ttl: 0s
  positional_fallback: false
  prefer_sites: [site]
  weights:
    throughput: 2
    ttfb: 0.5
    health: 1.5
`)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	rules := doc.PlaybackSettings()
	if rules.Budget != 3*time.Second || rules.CMSConcurrency != 2 || rules.MediaConcurrency != 3 {
		t.Errorf("budget/cms/media = %s/%d/%d, want 3s/2/3", rules.Budget, rules.CMSConcurrency, rules.MediaConcurrency)
	}
	if got := rules.EffectiveCacheTTL(); got != 0 {
		t.Errorf("cache_ttl = %s, want an explicit 0 (cache disabled)", got)
	}
	if rules.PositionalOrDefault() {
		t.Error("positional_fallback: false must be honoured")
	}
	if len(rules.PreferSites) != 1 || rules.PreferSites[0] != "site" {
		t.Errorf("prefer_sites = %v, want [site]", rules.PreferSites)
	}
	// Unset fields keep the defaults.
	if rules.MaxCandidates != DefaultPlaybackMaxCandidates {
		t.Errorf("max_candidates = %d, want the default", rules.MaxCandidates)
	}
	if rules.Weights.Throughput != 2 || rules.Weights.Health != 1.5 {
		t.Errorf("weights = %+v, want the document's values", rules.Weights)
	}
}

// TestLoadSourcesRejectsBadPlayback keeps a typo or an unbounded value loud.
func TestLoadSourcesRejectsBadPlayback(t *testing.T) {
	cases := map[string]string{
		"unknown key": `
cms:
  - key: site
    name: 站
    api: https://site.test/api.php/provide/vod/
playback:
  concurreny: 4
`,
		"removed concurrency alias": `
cms: []
playback:
  concurrency: 4
`,
		"negative budget": `
cms: []
playback:
  budget: -1s
`,
		"negative sample": `
cms: []
playback:
  sample_bytes: -1
`,
		"sample below the media floor": `
cms: []
playback:
  sample_bytes: 512
`,
		"negative weight": `
cms: []
playback:
  weights:
    ttfb: -1
`,
	}
	for name, body := range cases {
		path := writeConfig(t, "sources.yaml", body)
		if _, err := LoadSources(path); err == nil {
			t.Errorf("%s: LoadSources accepted the document:\n%s", name, body)
		}
	}
}

func TestLoadSourcesRejectsInvalidPlaybackScores(t *testing.T) {
	for _, field := range []string{
		"target_throughput_kbps: -1",
		"quality_weight: .inf",
		"weights: {throughput: .nan}",
	} {
		path := writeConfig(t, "sources.yaml", "playback:\n  "+field+"\n")
		if _, err := LoadSources(path); err == nil {
			t.Errorf("accepted %s", field)
		}
	}
}
