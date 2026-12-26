package rules

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// QualityPolicy separates advertised labels used for selection from the
// dimensions a probe must establish. Legacy targets can have a tolerance.
type QualityPolicy struct {
	Preferred, Minimum  string
	Upgrade             UpgradePolicy
	MinWidth, MinHeight int
	Legacy              bool
}

func (r RoutingRule) validateQuality() error {
	if r.PreferredQuality == "" {
		return nil
	}
	if r.TargetQuality != "" {
		return errors.New("choose preferred_quality with min_quality or legacy target_quality")
	}
	return ValidateQuality(r.PreferredQuality, r.MinQuality)
}

// ValidateQuality validates an explicit preference and hard minimum together.
func ValidateQuality(preferred, minimum string) error {
	p, ok := QualityRank(preferred)
	if !ok {
		return errors.New("preferred_quality must be a recognized resolution")
	}
	m, ok := QualityRank(minimum)
	if !ok {
		return errors.New("min_quality must be a recognized resolution")
	}
	if p < m {
		return errors.New("preferred_quality is below min_quality")
	}
	return nil
}

// Quality resolves a save intent or manual override against a matched rule.
// Only preferred_quality or an explicit intent minimum opts into fallback.
func (d RouteDecision) Quality(cfg DownloadRules, preferred, minimum string) QualityPolicy {
	q := QualityPolicy{
		Preferred: cmp.Or(strings.TrimSpace(preferred), strings.TrimSpace(d.PreferredQuality), strings.TrimSpace(d.TargetQuality), strings.TrimSpace(d.MinQuality)),
		Minimum:   strings.TrimSpace(minimum), Upgrade: cfg.QualityUpgrade,
		Legacy: d.PreferredQuality == "" && minimum == "",
	}
	if q.Legacy {
		q.Minimum = q.Preferred
	}
	q.Tighten(cfg.Verify, d.MinQuality)
	return q
}

// Require applies an explicit hard minimum, including an upgrade goal.
func (q *QualityPolicy) Require(minimum string) {
	old, _ := QualityRank(q.Minimum)
	if rank, ok := QualityRank(minimum); ok && rank >= old {
		q.Minimum = strings.TrimSpace(minimum)
		q.Legacy = false
	}
	w, h := QualityDimensions(minimum)
	q.MinWidth = max(q.MinWidth, w)
	q.MinHeight = max(q.MinHeight, h)
}

// Tighten preserves the job's preference and all previously required pixels.
func (q *QualityPolicy) Tighten(verify DownloadVerifyRules, minimum string) {
	old, _ := QualityRank(q.Minimum)
	if rank, ok := QualityRank(minimum); ok && rank > old {
		q.Minimum = strings.TrimSpace(minimum)
		q.Legacy = false
	}
	if verify.EnforceQualityFloor {
		q.MinWidth = max(q.MinWidth, verify.MinWidth)
		q.MinHeight = max(q.MinHeight, verify.MinHeight)
	}
	w, h := QualityDimensions(q.Minimum)
	if q.Legacy {
		if !verify.EnforceQualityFloor {
			return
		}
		w = int(float64(w) * (1 - verify.ResolutionTolerance))
		h = int(float64(h) * (1 - verify.ResolutionTolerance))
	}
	q.MinWidth = max(q.MinWidth, w)
	q.MinHeight = max(q.MinHeight, h)
}

func (q QualityPolicy) Revision() string {
	return sha256Hex([]byte(fmt.Sprintf("%q %q %s %d %d %t", q.Preferred, q.Minimum, q.Upgrade, q.MinWidth, q.MinHeight, q.Legacy)))
}

// Rejection accepts an unknown label for probing, never for publication.
func (q QualityPolicy) Rejection(label string) string {
	floor, _ := QualityRank(q.Minimum)
	if rank := advertisedRank(label); rank == 0 || rank >= floor {
		return ""
	}
	if q.Legacy {
		return "below_target_quality"
	}
	return "below_min_quality"
}

// The BT parser also recognizes 576p. It can be compared with the supported
// bands without introducing a new naming or verification tier.
func advertisedRank(label string) int {
	if strings.EqualFold(strings.TrimSpace(label), "576p") {
		return (qualityRank480p + qualityRank720p) / 2
	}
	rank, _ := QualityRank(label)
	return rank
}

// Priority orders exact matches first, then the nearest higher resolution,
// then lower resolutions. Unknown labels always rank last.
func (q QualityPolicy) Priority(label string) int {
	rank := advertisedRank(label)
	if preferred, ok := QualityRank(q.Preferred); ok && rank >= preferred {
		return preferred + (qualityRank2160p - rank)
	}
	return rank
}

func QualityDimensions(quality string) (int, int) {
	rank, _ := QualityRank(quality)
	switch rank {
	case qualityRank2160p:
		return 3840, 2160
	case qualityRank1080p:
		return 1920, 1080
	case qualityRank720p:
		return 1280, 720
	case qualityRank480p:
		return 854, 480
	default:
		return 0, 0
	}
}

// QualityChange is a measured-size example for the same route before and
// after a rules change. No library access is needed for a preview.
type QualityChange struct {
	RuleIndex int  `json:"rule_index"`
	Width     int  `json:"width"`
	Height    int  `json:"height"`
	Before    bool `json:"before"`
	After     bool `json:"after"`
}

func previewQuality(current, candidate []byte) []QualityChange {
	var before, after RuleSet
	if yaml.Unmarshal(current, &before) != nil || yaml.Unmarshal(candidate, &after) != nil {
		return nil
	}
	var changes []QualityChange
	for i, next := range after.Routing {
		if i >= len(before.Routing) || next.Action != ActionDownload || next.validateQuality() != nil {
			continue
		}
		prev := before.Routing[i]
		if prev.Action != ActionDownload || !reflect.DeepEqual(prev.When, next.When) {
			continue
		}
		policy := func(r RoutingRule, cfg DownloadRules) QualityPolicy {
			d := RouteDecision{TargetQuality: r.TargetQuality, PreferredQuality: r.PreferredQuality, MinQuality: r.MinQuality}
			return d.Quality(cfg.Effective(), "", "")
		}
		old, now := policy(prev, before.Download), policy(next, after.Download)
		samples := [][2]int{{854, 480}, {1280, 720}, {1920, 1080}, {3840, 2160}, {old.MinWidth, old.MinHeight}, {now.MinWidth, now.MinHeight}}
		for n, size := range samples {
			w, h := size[0], size[1]
			was := w >= old.MinWidth && h >= old.MinHeight
			is := w >= now.MinWidth && h >= now.MinHeight
			if w > 0 && h > 0 && was != is && !slices.Contains(samples[:n], size) {
				changes = append(changes, QualityChange{RuleIndex: i, Width: w, Height: h, Before: was, After: is})
			}
		}
	}
	return changes
}
