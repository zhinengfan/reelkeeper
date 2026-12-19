package rules

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDownloadRulesEffectiveDefaults(t *testing.T) {
	cfg := (DownloadRules{}).Effective()
	if cfg.Auto || len(cfg.Kinds) != 0 {
		t.Fatal("permission acquired an enabling default")
	}
	if cfg.PollInterval != time.Minute || cfg.StallAfter != 6*time.Hour || cfg.MaxAttempts != 3 || cfg.MaxTasksPerRound != 1 {
		t.Fatalf("timing/attempt defaults = %+v", cfg)
	}
	if cfg.ExternalTorrentReuse || cfg.AllowPack != PackOff || cfg.QualityUpgrade != UpgradeManual || cfg.StrmPolicy != "keep" || cfg.RollbackRetentionDays != 30 {
		t.Fatalf("policy defaults = %+v", cfg)
	}
	if !cfg.Verify.EnforceQualityFloor || cfg.Verify.MinWidth != 1280 || cfg.Verify.MinHeight != 720 || cfg.Verify.ResolutionTolerance != 0 || cfg.Verify.MinDuration != 10*time.Minute || cfg.Verify.TMDBDurationTolerance != .2 {
		t.Fatalf("verify defaults = %+v", cfg.Verify)
	}
	if !cfg.Repair.AutoRedownload || cfg.Repair.GracePeriod != 24*time.Hour {
		t.Fatalf("repair defaults = %+v", cfg.Repair)
	}
	if cfg.Limits.MaxEpisodeSizeGB != 20 || cfg.Limits.MaxPackSizeGB != 100 {
		t.Fatalf("limits = %+v", cfg.Limits)
	}
	if cfg.Capacity.Multiplier != 1.2 || cfg.Capacity.HeadroomGB != 20 || cfg.Capacity.MinimumReserveGB != 50 {
		t.Fatalf("capacity = %+v", cfg.Capacity)
	}
	if got := cfg.RequiredFreeBytes(0); got != 50<<30 {
		t.Fatalf("required free(0)=%d", got)
	}
	if got := cfg.RequiredFreeBytes(100 << 30); got != 140<<30 {
		t.Fatalf("required free(100GiB)=%d", got)
	}
	if again := cfg.Effective(); !again.Verify.EnforceQualityFloor || !again.Repair.AutoRedownload {
		t.Fatalf("Effective is not idempotent: %+v", again)
	}
}

func TestDownloadRulesYAMLAndValidation(t *testing.T) {
	raw := []byte(`download:
  auto: true
  kinds: [bt]
  poll_interval: 90s
  stall_after: 12h
  max_attempts: 4
  max_tasks_per_round: 2
  external_torrent_reuse: true
  strm_policy: archive
  rollback_retention_days: 7
  allow_pack: true
  verify:
    probe: ffprobe
    decode: first-frame
    hash: sha256
    enforce_quality_floor: false
    min_width: 1920
    min_height: 1080
    resolution_tolerance: 5%
    min_duration: 8m
    tmdb_duration_tolerance: 0.25
  repair: {auto_redownload: false, grace_period: 48h}
  limits: {max_episode_size_gb: 12, max_pack_size_gb: 80}
  capacity: {multiplier: 1.5, headroom_gb: 10, minimum_reserve_gb: 40}
`)
	var set RuleSet
	if err := yaml.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDownloadRules(set.Download); err != nil {
		t.Fatal(err)
	}
	cfg := set.Download.Effective()
	if cfg.PollInterval != 90*time.Second || cfg.MaxTasksPerRound != 2 || cfg.Verify.ResolutionTolerance != .05 || cfg.Verify.TMDBDurationTolerance != .25 {
		t.Fatalf("cfg=%+v", cfg)
	}
	if cfg.Verify.EnforceQualityFloor || cfg.Repair.AutoRedownload {
		t.Fatal("explicit false was replaced by a default")
	}
	if !cfg.ExternalTorrentReuse || cfg.AllowPack != PackLegacy || cfg.StrmPolicy != "archive" {
		t.Fatal("later-gate flags were silently changed")
	}
}

func TestDownloadPermissionModes(t *testing.T) {
	for _, tc := range []struct {
		input             string
		manual, automatic bool
	}{
		{"false", false, false}, {"true", false, false}, {"manual", true, false}, {"auto", true, true},
	} {
		var cfg DownloadRules
		if err := yaml.Unmarshal([]byte("quality_upgrade: auto\nallow_pack: "+tc.input), &cfg); err != nil {
			t.Fatal(err)
		}
		if err := ValidateDownloadRules(cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.QualityUpgrade != UpgradeAuto || cfg.AllowPack.Allows(true) != tc.manual || cfg.AllowPack.Allows(false) != tc.automatic || cfg.Auto || len(cfg.Kinds) > 0 {
			t.Fatalf("unexpected permissions for %s: %+v", tc.input, cfg)
		}
	}
}

func TestDownloadRulesRejectAmbiguousOrInvalidYAML(t *testing.T) {
	cases := []string{
		"max_tasks_per_round: 3",
		"max_attempts: 0",
		"poll_interval: 60",
		"poll_interval: -1s",
		"verify:\n    resolution_tolerance: 26%",
		"verify:\n    tmdb_duration_tolerance: 20",
		"verify:\n    min_width: 0",
		"capacity:\n    multiplier: 0.9",
		"strm_policy: maybe",
		"allow_pack: yes",
		"quality_upgrade: true",
		"quality_upgrade: best",
		"unknown_key: true",
		"auto: true\nauto: false",
	}
	for _, body := range cases {
		t.Run(body, func(t *testing.T) {
			var doc struct {
				Download DownloadRules `yaml:"download"`
			}
			err := yaml.Unmarshal([]byte("download:\n  "+strings.ReplaceAll(body, "\n", "\n  ")+"\n"), &doc)
			if err == nil {
				err = ValidateDownloadRules(doc.Download)
			}
			if err == nil {
				t.Fatalf("accepted invalid download block %q", body)
			}
		})
	}
}
