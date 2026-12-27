package rules

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Fail-closed defaults. The owner baseline did not choose numeric
// resolution thresholds; the coordinator approved 1280x720 and 0% tolerance.
// All three remain YAML-configurable.
const (
	DefaultDownloadPollInterval             = time.Minute
	DefaultDownloadStallAfter               = 6 * time.Hour
	DefaultDownloadMaxAttempts              = 3
	DefaultDownloadMaxTasksPerRound         = 1
	DefaultDownloadRollbackRetentionDays    = 30
	DefaultDownloadMinWidth                 = 1280
	DefaultDownloadMinHeight                = 720
	DefaultDownloadMinDuration              = 10 * time.Minute
	DefaultDownloadTMDBDurationTolerance    = 0.20
	DefaultDownloadMaxEpisodeSizeGB         = 20.0
	DefaultDownloadMaxPackSizeGB            = 100.0
	DefaultDownloadCapacityMultiplier       = 1.2
	DefaultDownloadCapacityHeadroomGB       = 20.0
	DefaultDownloadCapacityMinimumReserveGB = 50.0
	DefaultDownloadRepairGracePeriod        = 24 * time.Hour

	// Resolution tolerance may relax a target-quality measurement, but it may
	// never relax the hard min_width/min_height floor. A quarter is deliberately
	// bounded; larger values would make the advertised target meaningless.
	MaxDownloadResolutionTolerance = 0.25
)

type PackPolicy string
type UpgradePolicy string

const (
	PackOff       PackPolicy    = "false"
	PackLegacy    PackPolicy    = "true" // Explicitly blocked in v1. Never interpret an upgrade as consent.
	PackManual    PackPolicy    = "manual"
	PackAuto      PackPolicy    = "auto"
	UpgradeManual UpgradePolicy = "manual"
	UpgradeAuto   UpgradePolicy = "auto"
)

func (p PackPolicy) Allows(manual bool) bool {
	return p == PackAuto || p == PackManual && manual
}

type downloadExplicit uint32

const (
	downloadPollIntervalSet downloadExplicit = 1 << iota
	downloadStallAfterSet
	downloadMaxAttemptsSet
	downloadMaxTasksPerRoundSet
	downloadStrmPolicySet
	downloadRollbackRetentionSet
	downloadProbeSet
	downloadDecodeSet
	downloadHashSet
	downloadEnforceQualitySet
	downloadMinWidthSet
	downloadMinHeightSet
	downloadResolutionToleranceSet
	downloadMinDurationSet
	downloadTMDBDurationToleranceSet
	downloadRepairAutoSet
	downloadRepairGraceSet
	downloadMaxEpisodeSizeSet
	downloadMaxPackSizeSet
	downloadCapacityMultiplierSet
	downloadCapacityHeadroomSet
	downloadCapacityReserveSet
)

// UnmarshalYAML strictly decodes the download block. In particular, duration and
// percentage scalars have one accepted spelling each: a Go duration string and
// either a fraction or an explicit percent string. Unknown keys and duplicate
// keys are errors rather than silently changing policy.
func (r *DownloadRules) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("download must be a mapping, got %s", nodeKindName(node.Kind))
	}
	seen := make(map[string]struct{}, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode, value := node.Content[i], node.Content[i+1]
		key := keyNode.Value
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("download.%s is duplicated", key)
		}
		seen[key] = struct{}{}
		if err := r.unmarshalDownloadField(key, value); err != nil {
			return err
		}
	}
	return nil
}

func (r *DownloadRules) unmarshalDownloadField(key string, node *yaml.Node) error {
	switch key {
	case "auto":
		return node.Decode(&r.Auto)
	case "kinds":
		return node.Decode(&r.Kinds)
	case "skip_failed_sources":
		return node.Decode(&r.SkipFailedSources)
	case "auto_grants":
		if node.Kind != yaml.SequenceNode || len(node.Content) == 0 {
			return errors.New("download.auto_grants requires intent or follow_favorite")
		}
		return node.Decode(&r.AutoGrants)
	case "poll_interval":
		value, err := decodeDownloadDuration(node, "download.poll_interval")
		r.PollInterval = value
		r.explicit |= downloadPollIntervalSet
		return err
	case "stall_after":
		value, err := decodeDownloadDuration(node, "download.stall_after")
		r.StallAfter = value
		r.explicit |= downloadStallAfterSet
		return err
	case "max_attempts":
		r.explicit |= downloadMaxAttemptsSet
		return node.Decode(&r.MaxAttempts)
	case "max_tasks_per_round":
		r.explicit |= downloadMaxTasksPerRoundSet
		return node.Decode(&r.MaxTasksPerRound)
	case "external_torrent_reuse":
		return node.Decode(&r.ExternalTorrentReuse)
	case "strm_policy":
		r.explicit |= downloadStrmPolicySet
		return node.Decode(&r.StrmPolicy)
	case "rollback_retention_days":
		r.explicit |= downloadRollbackRetentionSet
		return node.Decode(&r.RollbackRetentionDays)
	case "allow_pack":
		return node.Decode(&r.AllowPack)
	case "quality_upgrade":
		return node.Decode(&r.QualityUpgrade)
	case "verify":
		return decodeDownloadMapping(node, "download.verify", map[string]func(*yaml.Node) error{
			"probe":  func(n *yaml.Node) error { r.explicit |= downloadProbeSet; return n.Decode(&r.Verify.Probe) },
			"decode": func(n *yaml.Node) error { r.explicit |= downloadDecodeSet; return n.Decode(&r.Verify.Decode) },
			"hash":   func(n *yaml.Node) error { r.explicit |= downloadHashSet; return n.Decode(&r.Verify.Hash) },
			"enforce_quality_floor": func(n *yaml.Node) error {
				r.explicit |= downloadEnforceQualitySet
				return n.Decode(&r.Verify.EnforceQualityFloor)
			},
			"min_width":  func(n *yaml.Node) error { r.explicit |= downloadMinWidthSet; return n.Decode(&r.Verify.MinWidth) },
			"min_height": func(n *yaml.Node) error { r.explicit |= downloadMinHeightSet; return n.Decode(&r.Verify.MinHeight) },
			"resolution_tolerance": func(n *yaml.Node) error {
				value, err := decodeDownloadPercent(n, "download.verify.resolution_tolerance")
				r.Verify.ResolutionTolerance = value
				r.explicit |= downloadResolutionToleranceSet
				return err
			},
			"min_duration": func(n *yaml.Node) error {
				value, err := decodeDownloadDuration(n, "download.verify.min_duration")
				r.Verify.MinDuration = value
				r.explicit |= downloadMinDurationSet
				return err
			},
			"tmdb_duration_tolerance": func(n *yaml.Node) error {
				value, err := decodeDownloadPercent(n, "download.verify.tmdb_duration_tolerance")
				r.Verify.TMDBDurationTolerance = value
				r.explicit |= downloadTMDBDurationToleranceSet
				return err
			},
		})
	case "repair":
		return decodeDownloadMapping(node, "download.repair", map[string]func(*yaml.Node) error{
			"auto_redownload": func(n *yaml.Node) error {
				r.explicit |= downloadRepairAutoSet
				return n.Decode(&r.Repair.AutoRedownload)
			},
			"grace_period": func(n *yaml.Node) error {
				value, err := decodeDownloadDuration(n, "download.repair.grace_period")
				r.Repair.GracePeriod = value
				r.explicit |= downloadRepairGraceSet
				return err
			},
		})
	case "limits":
		return decodeDownloadMapping(node, "download.limits", map[string]func(*yaml.Node) error{
			"max_episode_size_gb": func(n *yaml.Node) error {
				r.explicit |= downloadMaxEpisodeSizeSet
				return n.Decode(&r.Limits.MaxEpisodeSizeGB)
			},
			"max_pack_size_gb": func(n *yaml.Node) error {
				r.explicit |= downloadMaxPackSizeSet
				return n.Decode(&r.Limits.MaxPackSizeGB)
			},
		})
	case "capacity":
		return decodeDownloadMapping(node, "download.capacity", map[string]func(*yaml.Node) error{
			"multiplier": func(n *yaml.Node) error {
				r.explicit |= downloadCapacityMultiplierSet
				return n.Decode(&r.Capacity.Multiplier)
			},
			"headroom_gb": func(n *yaml.Node) error {
				r.explicit |= downloadCapacityHeadroomSet
				return n.Decode(&r.Capacity.HeadroomGB)
			},
			"minimum_reserve_gb": func(n *yaml.Node) error {
				r.explicit |= downloadCapacityReserveSet
				return n.Decode(&r.Capacity.MinimumReserveGB)
			},
		})
	default:
		return fmt.Errorf("download has unknown field %q", key)
	}
}

func decodeDownloadMapping(node *yaml.Node, path string, fields map[string]func(*yaml.Node) error) error {
	if node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%s must be a mapping", path)
	}
	seen := make(map[string]struct{}, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("%s.%s is duplicated", path, key)
		}
		seen[key] = struct{}{}
		decode, ok := fields[key]
		if !ok {
			return fmt.Errorf("%s has unknown field %q", path, key)
		}
		if err := decode(node.Content[i+1]); err != nil {
			return fmt.Errorf("%s.%s: %w", path, key, err)
		}
	}
	return nil
}

func decodeDownloadDuration(node *yaml.Node, path string) (time.Duration, error) {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return 0, fmt.Errorf("%s must be a duration string such as 60s or 6h", path)
	}
	value, err := time.ParseDuration(strings.TrimSpace(node.Value))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return value, nil
}

func decodeDownloadPercent(node *yaml.Node, path string) (float64, error) {
	if node.Kind != yaml.ScalarNode {
		return 0, fmt.Errorf("%s must be a fraction or percent string", path)
	}
	raw := strings.TrimSpace(node.Value)
	if strings.HasSuffix(raw, "%") {
		value, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(raw, "%")), 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 100 {
			return 0, fmt.Errorf("%s must be a percent between 0%% and 100%%", path)
		}
		return value / 100, nil
	}
	if node.Tag != "!!float" && node.Tag != "!!int" {
		return 0, fmt.Errorf("%s must be a fraction or explicit percent string", path)
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
		return 0, fmt.Errorf("%s fraction must be within 0..1 (or write an explicit percent)", path)
	}
	return value, nil
}

func (r DownloadRules) AllowsAutoGrant(grant string) bool {
	return r.Auto && (len(r.AutoGrants) == 0 || slices.Contains(r.AutoGrants, grant))
}

// Effective returns a copy with absent values replaced by the fail-closed defaults.
// Auto and Kinds intentionally have no enabling default.
func (r DownloadRules) Effective() DownloadRules {
	out := r
	out.Kinds = append([]string(nil), r.Kinds...)
	out.AutoGrants = append([]string(nil), r.AutoGrants...)
	if out.AllowPack == "" {
		out.AllowPack = PackOff
	}
	if out.QualityUpgrade == "" {
		out.QualityUpgrade = UpgradeManual
	}
	if out.PollInterval == 0 {
		out.PollInterval = DefaultDownloadPollInterval
	}
	if out.StallAfter == 0 {
		out.StallAfter = DefaultDownloadStallAfter
	}
	if out.MaxAttempts == 0 {
		out.MaxAttempts = DefaultDownloadMaxAttempts
	}
	if out.MaxTasksPerRound == 0 {
		out.MaxTasksPerRound = DefaultDownloadMaxTasksPerRound
	}
	if strings.TrimSpace(out.StrmPolicy) == "" {
		out.StrmPolicy = "keep"
	}
	if out.RollbackRetentionDays == 0 && out.explicit&downloadRollbackRetentionSet == 0 {
		out.RollbackRetentionDays = DefaultDownloadRollbackRetentionDays
	}
	if strings.TrimSpace(out.Verify.Probe) == "" {
		out.Verify.Probe = "ffprobe"
	}
	if strings.TrimSpace(out.Verify.Decode) == "" {
		out.Verify.Decode = "first-frame"
	}
	if strings.TrimSpace(out.Verify.Hash) == "" {
		out.Verify.Hash = "sha256"
	}
	// EnforceQualityFloor's zero value is false, while the effective default is
	// true. A programmatic zero value therefore gets the safe default; YAML can
	// explicitly write false and is tracked by downloadEnforceQualitySet.
	if !out.Verify.EnforceQualityFloor && out.explicit&downloadEnforceQualitySet == 0 {
		out.Verify.EnforceQualityFloor = true
	}
	if out.Verify.MinWidth == 0 {
		out.Verify.MinWidth = DefaultDownloadMinWidth
	}
	if out.Verify.MinHeight == 0 {
		out.Verify.MinHeight = DefaultDownloadMinHeight
	}
	if out.Verify.MinDuration == 0 {
		out.Verify.MinDuration = DefaultDownloadMinDuration
	}
	if out.Verify.TMDBDurationTolerance == 0 && out.explicit&downloadTMDBDurationToleranceSet == 0 {
		out.Verify.TMDBDurationTolerance = DefaultDownloadTMDBDurationTolerance
	}
	if out.Repair.AutoRedownload == false && out.explicit&downloadRepairAutoSet == 0 {
		out.Repair.AutoRedownload = true
	}
	if out.Repair.GracePeriod == 0 {
		out.Repair.GracePeriod = DefaultDownloadRepairGracePeriod
	}
	if out.Limits.MaxEpisodeSizeGB == 0 {
		out.Limits.MaxEpisodeSizeGB = DefaultDownloadMaxEpisodeSizeGB
	}
	if out.Limits.MaxPackSizeGB == 0 {
		out.Limits.MaxPackSizeGB = DefaultDownloadMaxPackSizeGB
	}
	if out.Capacity.Multiplier == 0 {
		out.Capacity.Multiplier = DefaultDownloadCapacityMultiplier
	}
	if out.Capacity.HeadroomGB == 0 {
		out.Capacity.HeadroomGB = DefaultDownloadCapacityHeadroomGB
	}
	if out.Capacity.MinimumReserveGB == 0 {
		out.Capacity.MinimumReserveGB = DefaultDownloadCapacityMinimumReserveGB
	}
	return out
}

// RequiredFreeBytes is the single capacity formula used by planning and by the
// immediate pre-submit recheck.
func (r DownloadRules) RequiredFreeBytes(estimated int64) int64 {
	if estimated < 0 {
		estimated = 0
	}
	cfg := r.Effective()
	gib := float64(1 << 30)
	estimatedRequired := int64(math.Ceil(float64(estimated)*cfg.Capacity.Multiplier + cfg.Capacity.HeadroomGB*gib))
	reserve := int64(math.Ceil(cfg.Capacity.MinimumReserveGB * gib))
	if estimatedRequired > reserve {
		return estimatedRequired
	}
	return reserve
}

func (r DownloadRules) MaxEpisodeBytes() int64 {
	return int64(r.Effective().Limits.MaxEpisodeSizeGB * float64(1<<30))
}

func (r DownloadRules) MaxPackBytes() int64 {
	return int64(r.Effective().Limits.MaxPackSizeGB * float64(1<<30))
}
