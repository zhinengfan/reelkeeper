package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pan selection still uses internal/select + selection.pan.yaml. The BT
// selection tests that used to live here moved to internal/select and
// internal/download: the manual BT command no longer has its own ranking path.

const panShortDramaBody = `{"code":0,"data":{"total":2,"merged_by_type":{"quark":[
  {"url":"https://drive.example/s/short","password":"","note":"黑暗荣耀 竖屏短剧 4K","source":"plugin:sample"},
  {"url":"https://drive.example/s/full","password":"","note":"黑暗荣耀 1080p 全16集","source":"plugin:sample"}
]}}}`

// TestFetchPanLinksFiltersShortDrama is the first half: a note that
// advertises 短剧/竖屏 is eliminated by selection.pan.yaml before it can be
// recorded, while the normal link still is. The other half:
// the eliminated link stays in the table so the dry-run explains itself.
func TestFetchPanLinksFiltersShortDrama(t *testing.T) {
	env := newPanEpisodeEnv(t, panShortDramaBody)

	result, err := fetchPanLinks(context.Background(), &globalOptions{config: env.dir}, env.opts())
	if err != nil {
		t.Fatalf("fetchPanLinks: %v", err)
	}
	if result.Recorded != 1 {
		t.Fatalf("recorded = %d, want only the non-短剧 link: %+v", result.Recorded, result.Links)
	}
	if len(result.Links) != 2 {
		t.Fatalf("links = %d, want the recorded link plus the eliminated one: %+v",
			len(result.Links), result.Links)
	}
	var recorded, eliminated *panFetchLink
	for i := range result.Links {
		if result.Links[i].Filtered {
			eliminated = &result.Links[i]
			continue
		}
		recorded = &result.Links[i]
	}
	if recorded == nil || recorded.URL != "https://drive.example/s/full" {
		t.Fatalf("recorded link = %+v, want the normal link", recorded)
	}
	if recorded.Score <= 0 || len(recorded.ScoreReasons) == 0 {
		t.Fatalf("link = %+v, want the scoring engine's score and reasons", *recorded)
	}
	if eliminated == nil || eliminated.URL != "https://drive.example/s/short" {
		t.Fatalf("eliminated = %+v, want the 短剧 link kept in the table", eliminated)
	}
	if eliminated.FilterReason == "" || !strings.Contains(eliminated.FilterReason, "short-form") {
		t.Fatalf("filter_reason = %q, want the 短剧 rule's reason", eliminated.FilterReason)
	}
	if eliminated.SourceID != 0 {
		t.Fatalf("eliminated link was recorded (source_id=%d)", eliminated.SourceID)
	}
	if !strings.Contains(strings.Join(result.Warnings, ";"), "rejected 1 PanSou links") {
		t.Fatalf("warnings = %v, want the filtered-link count", result.Warnings)
	}
}

// TestFetchPanLinksAllFilteredErrorTable covers the pan failure format: when
// every link is noise the command fails with the same candidate table CMS/BT
// use, naming the pan rule file.
func TestFetchPanLinksAllFilteredErrorTable(t *testing.T) {
	env := newPanEpisodeEnv(t, `{"code":0,"data":{"total":1,"merged_by_type":{"quark":[
  {"url":"https://drive.example/s/short","note":"黑暗荣耀 竖屏短剧","source":"plugin:sample"}
]}}}`)

	_, err := fetchPanLinks(context.Background(), &globalOptions{config: env.dir}, env.opts())
	if err == nil {
		t.Fatal("fetchPanLinks accepted a 短剧-only result")
	}
	for _, want := range []string{"candidates filtered out", "rejected:", "short-form", "score=", "selection.pan.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error missing %q:\n%v", want, err)
		}
	}
}

// TestFetchPanLinksHonoursSourceWhitelist is the second half: an
// operator-written selection.pan.yaml can whitelist PanSou plugins, and the
// command must honour it (proving the file, not a hardcoded rule, decides).
func TestFetchPanLinksHonoursSourceWhitelist(t *testing.T) {
	body := `{"code":0,"data":{"total":2,"merged_by_type":{"quark":[
  {"url":"https://drive.example/s/plugin","note":"黑暗荣耀 1080p","source":"plugin:sample"},
  {"url":"https://drive.example/s/tg","note":"黑暗荣耀 1080p","source":"tg:channel"}
]}}}`
	env := newPanEpisodeEnv(t, body)

	rules := `filters:
  attrs:
    - field: attrs.source
      in: ["plugin:sample"]
      reason: 插件不在白名单
`
	if err := os.WriteFile(filepath.Join(env.dir, "selection.pan.yaml"), []byte(rules), 0o644); err != nil {
		t.Fatalf("write selection.pan.yaml: %v", err)
	}

	result, err := fetchPanLinks(context.Background(), &globalOptions{config: env.dir}, env.opts())
	if err != nil {
		t.Fatalf("fetchPanLinks: %v", err)
	}
	if result.Recorded != 1 {
		t.Fatalf("recorded = %d, want only the whitelisted plugin: %+v", result.Recorded, result.Links)
	}
	var recorded *panFetchLink
	for i := range result.Links {
		if !result.Links[i].Filtered {
			recorded = &result.Links[i]
		}
	}
	if recorded == nil {
		t.Fatalf("links = %+v, want the whitelisted plugin recorded", result.Links)
	}
	if recorded.Source != "plugin:sample" {
		t.Fatalf("recorded source = %q, want plugin:sample", recorded.Source)
	}
}
