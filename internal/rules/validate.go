package rules

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// Severity distinguishes a broken file from a suspicious one.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Issue is one finding of `rk rules validate`.
type Issue struct {
	File     string   `json:"file"`
	Index    *int     `json:"index,omitempty"`
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
}

// String renders one human-readable line.
func (i Issue) String() string {
	where := i.File
	if i.Index != nil {
		where = fmt.Sprintf("%s[%d]", i.File, *i.Index)
	}
	level := "error"
	if i.Severity == SeverityWarning {
		level = "warn"
	}
	return fmt.Sprintf("%s: %s: %s", level, where, i.Message)
}

// HasErrors reports whether any issue blocks operation.
func HasErrors(issues []Issue) bool {
	for _, issue := range issues {
		if issue.Severity == SeverityError {
			return true
		}
	}
	return false
}

// ErrorCount counts blocking issues.
func ErrorCount(issues []Issue) int {
	count := 0
	for _, issue := range issues {
		if issue.Severity == SeverityError {
			count++
		}
	}
	return count
}

// ValidateDir checks rules.yaml and corrections.yaml in dir, returning every
// problem rather than stopping at the first one. The CLI checks the source,
// subscription and selection files separately.
func ValidateDir(dir string) []Issue {
	var issues []Issue
	issues = append(issues, validateRulesFile(filepath.Join(dir, RulesFile))...)
	issues = append(issues, validateCorrectionsFile(filepath.Join(dir, CorrectionsFile))...)
	return issues
}

// validateRulesFile parses and semantically checks rules.yaml.
func validateRulesFile(path string) []Issue {
	file := filepath.Base(path)
	raw, err := config.ReadDocument(path)
	if err != nil {
		return []Issue{fileIssue(file, err)}
	}

	var set RuleSet
	if err := yaml.Unmarshal(raw, &set); err != nil {
		return []Issue{fileLevelIssue(file, SeverityError, "parse YAML: "+err.Error())}
	}

	var issues []Issue
	if score := set.Match.AutoAcceptScore; score != nil && (*score < 0 || *score > 1) {
		issues = append(issues, fileLevelIssue(file, SeverityError,
			fmt.Sprintf("match.auto_accept_score %v must be within 0..1", *score)))
	}
	weights := []struct {
		name  string
		value float64
	}{
		{"name_exact", set.Match.Weights.NameExact},
		{"year_exact", set.Match.Weights.YearExact},
		{"origin_exact", set.Match.Weights.OriginExact},
		{"keyword_hit", set.Match.Weights.KeywordHit},
	}
	for _, weight := range weights {
		if weight.value < 0 {
			issues = append(issues, fileLevelIssue(file, SeverityError,
				fmt.Sprintf("match.weights.%s %v must not be negative", weight.name, weight.value)))
		}
	}

	for i, rule := range set.Routing {
		if err := errors.Join(rule.validatePurpose(), rule.validateQuality()); err != nil {
			issues = append(issues, indexIssue(file, i, SeverityError, err.Error()))
		}
		if unknown := rule.When.UnknownFields(); len(unknown) > 0 {
			issues = append(issues, indexIssue(file, i, SeverityWarning,
				fmt.Sprintf("unknown when field %s. Skipping rule", quoteList(unknown))))
		}
		for _, kind := range rule.Prefer {
			switch strings.ToLower(strings.TrimSpace(kind)) {
			case "cms", "pan", "bt":
			default:
				issues = append(issues, indexIssue(file, i, SeverityWarning,
					fmt.Sprintf("unknown source type %q in prefer (expected cms, pan or bt)", kind)))
			}
		}
		switch strings.ToLower(strings.TrimSpace(rule.Action)) {
		case "", ActionStream, ActionDownload:
		default:
			issues = append(issues, indexIssue(file, i, SeverityWarning,
				fmt.Sprintf("unknown action %q (expected stream or download)", rule.Action)))
		}
		// A quality label this build cannot parse is not a gate at runtime (see
		// MeetsQualityFloor): a typo therefore degrades to "no floor", which is
		// silent unless validate says so.
		for _, key := range []struct{ name, value string }{
			{"min_quality", rule.MinQuality},
			{"target_quality", rule.TargetQuality},
		} {
			if strings.TrimSpace(key.value) == "" {
				continue
			}
			if _, ok := QualityRank(key.value); !ok {
				issues = append(issues, indexIssue(file, i, SeverityWarning,
					fmt.Sprintf("%s %q is not a recognized resolution (2160p, 1080p, 720p or 480p). Ignoring threshold", key.name, key.value)))
			}
		}
		if strings.EqualFold(strings.TrimSpace(rule.Action), ActionDownload) && len(rule.Prefer) > 0 {
			hasLanding := false
			for _, kind := range rule.Prefer {
				if IsDownloadKind(kind) {
					hasLanding = true
					break
				}
			}
			if !hasLanding {
				issues = append(issues, indexIssue(file, i, SeverityWarning,
					"action is download but prefer lacks pan or bt. This rule will only stream"))
			}
		}
	}

	// The download permission needs both halves; validate reports the block itself
	// as an error because the runtime loader refuses it too.
	if err := ValidateDownloadRules(set.Download); err != nil {
		issues = append(issues, fileLevelIssue(file, SeverityError, err.Error()))
	}
	if len(set.Download.Kinds) > 0 && !set.Download.Auto {
		issues = append(issues, fileLevelIssue(file, SeverityWarning,
			"download.kinds set without download.auto: true. Auto rounds will only stream"))
	}

	if prune := set.Lifecycle.Prune; prune != nil {
		if prune.DiskGuard < 0 || prune.DiskGuard > 1 {
			issues = append(issues, fileLevelIssue(file, SeverityError,
				fmt.Sprintf("lifecycle.prune.disk_guard %v must be within 0..1", prune.DiskGuard)))
		}
		for i, rule := range prune.Rules {
			if unknown := rule.When.UnknownFields(); len(unknown) > 0 {
				issues = append(issues, indexIssue(file, i, SeverityWarning,
					fmt.Sprintf("prune rule %q: unknown when field %s. Skipping rule",
						rule.Name, quoteList(unknown))))
			}
			switch strings.ToLower(strings.TrimSpace(rule.Action)) {
			case ActionKeep, ActionPrune:
			default:
				issues = append(issues, indexIssue(file, i, SeverityError,
					fmt.Sprintf("prune rule %q: invalid action %q (expected keep or prune)", rule.Name, rule.Action)))
			}
			if strings.TrimSpace(rule.Name) == "" {
				issues = append(issues, indexIssue(file, i, SeverityWarning,
					"unnamed prune rule"))
			}
		}
	}
	if _, err := config.LoadRules(path); err != nil {
		issues = append(issues, fileLevelIssue(file, SeverityError, err.Error()))
	}
	return issues
}

// ValidateDownloadRules checks the `download:` block. It runs both from
// `rk rules validate` (as an issue) and from the loader, so a document that
// cannot mean what it says never reaches a running round.
func ValidateDownloadRules(rules DownloadRules) error {
	for _, grant := range rules.AutoGrants {
		if grant != "intent" && grant != "follow_favorite" {
			return errors.New("download.auto_grants accepts intent or follow_favorite")
		}
	}
	if rules.Auto && len(rules.Kinds) == 0 {
		return errors.New("download.auto is true but download.kinds is empty. Specify pan or bt, or set auto: false")
	}
	var unknown []string
	for _, kind := range rules.Kinds {
		if !IsDownloadKind(kind) {
			unknown = append(unknown, kind)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("download.kinds accepts only pan or bt, got %s", quoteList(unknown))
	}
	if err := validateDownloadExplicit(rules); err != nil {
		return err
	}
	cfg := rules.Effective()
	switch cfg.AllowPack {
	case PackOff, PackLegacy, PackManual, PackAuto:
	default:
		return fmt.Errorf("download.allow_pack %q must be false, manual or auto", cfg.AllowPack)
	}
	if cfg.QualityUpgrade != UpgradeManual && cfg.QualityUpgrade != UpgradeAuto {
		return fmt.Errorf("download.quality_upgrade %q must be manual or auto", cfg.QualityUpgrade)
	}
	if cfg.PollInterval <= 0 || cfg.StallAfter <= 0 || cfg.Repair.GracePeriod <= 0 || cfg.Verify.MinDuration <= 0 {
		return errors.New("download durations must be greater than zero")
	}
	if cfg.MaxAttempts < 1 || cfg.MaxAttempts > 100 {
		return errors.New("download.max_attempts must be within 1..100")
	}
	if cfg.MaxTasksPerRound < 1 || cfg.MaxTasksPerRound > 2 {
		return errors.New("download.max_tasks_per_round must be 1 or 2")
	}
	if cfg.RollbackRetentionDays < 0 {
		return errors.New("download.rollback_retention_days must not be negative")
	}
	switch strings.ToLower(strings.TrimSpace(cfg.StrmPolicy)) {
	case "keep", "archive", "delete":
	default:
		return fmt.Errorf("download.strm_policy %q must be keep, archive or delete", cfg.StrmPolicy)
	}
	if strings.ToLower(strings.TrimSpace(cfg.Verify.Probe)) != "ffprobe" ||
		strings.ToLower(strings.TrimSpace(cfg.Verify.Decode)) != "first-frame" ||
		strings.ToLower(strings.TrimSpace(cfg.Verify.Hash)) != "sha256" {
		return errors.New("download.verify supports only probe=ffprobe, decode=first-frame and hash=sha256")
	}
	if cfg.Verify.MinWidth < 1 || cfg.Verify.MinHeight < 1 {
		return errors.New("download.verify.min_width and min_height must be greater than zero")
	}
	if cfg.Verify.ResolutionTolerance < 0 || cfg.Verify.ResolutionTolerance > MaxDownloadResolutionTolerance {
		return fmt.Errorf("download.verify.resolution_tolerance must be within 0..%g", MaxDownloadResolutionTolerance)
	}
	if cfg.Verify.TMDBDurationTolerance < 0 || cfg.Verify.TMDBDurationTolerance >= 1 {
		return errors.New("download.verify.tmdb_duration_tolerance must be within [0,1)")
	}
	if cfg.Limits.MaxEpisodeSizeGB <= 0 || cfg.Limits.MaxPackSizeGB <= 0 {
		return errors.New("download.limits sizes must be greater than zero")
	}
	if cfg.Capacity.Multiplier < 1 || cfg.Capacity.HeadroomGB <= 0 || cfg.Capacity.MinimumReserveGB <= 0 {
		return errors.New("download.capacity multiplier must be >=1 and headroom/reserve must be greater than zero")
	}
	return nil
}

func validateDownloadExplicit(r DownloadRules) error {
	checks := []struct {
		set   downloadExplicit
		name  string
		valid bool
	}{
		{downloadPollIntervalSet, "poll_interval", r.PollInterval > 0},
		{downloadStallAfterSet, "stall_after", r.StallAfter > 0},
		{downloadMaxAttemptsSet, "max_attempts", r.MaxAttempts > 0},
		{downloadMaxTasksPerRoundSet, "max_tasks_per_round", r.MaxTasksPerRound > 0},
		{downloadRollbackRetentionSet, "rollback_retention_days", r.RollbackRetentionDays >= 0},
		{downloadMinWidthSet, "verify.min_width", r.Verify.MinWidth > 0},
		{downloadMinHeightSet, "verify.min_height", r.Verify.MinHeight > 0},
		{downloadMinDurationSet, "verify.min_duration", r.Verify.MinDuration > 0},
		{downloadRepairGraceSet, "repair.grace_period", r.Repair.GracePeriod > 0},
		{downloadMaxEpisodeSizeSet, "limits.max_episode_size_gb", r.Limits.MaxEpisodeSizeGB > 0},
		{downloadMaxPackSizeSet, "limits.max_pack_size_gb", r.Limits.MaxPackSizeGB > 0},
		{downloadCapacityMultiplierSet, "capacity.multiplier", r.Capacity.Multiplier > 0},
		{downloadCapacityHeadroomSet, "capacity.headroom_gb", r.Capacity.HeadroomGB > 0},
		{downloadCapacityReserveSet, "capacity.minimum_reserve_gb", r.Capacity.MinimumReserveGB > 0},
	}
	for _, check := range checks {
		if check.set&r.explicit != 0 && !check.valid {
			return fmt.Errorf("download.%s must not be zero or negative", check.name)
		}
	}
	return nil
}

// validateCorrectionsFile checks the three failure modes (bad regex,
// duplicate pattern, tmdb_id 0) plus the metadata fields.
func validateCorrectionsFile(path string) []Issue {
	file := filepath.Base(path)
	raw, err := config.ReadDocument(path)
	if err != nil {
		return []Issue{fileIssue(file, err)}
	}
	var doc CorrectionsDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return []Issue{fileLevelIssue(file, SeverityError, "parse YAML: "+err.Error())}
	}

	var issues []Issue
	seen := make(map[string]int, len(doc.Corrections))
	for i, correction := range doc.Corrections {
		if strings.TrimSpace(correction.Pattern) == "" {
			issues = append(issues, indexIssue(file, i, SeverityError, "pattern is empty"))
			continue
		}
		if _, err := regexp.Compile(correction.Pattern); err != nil {
			issues = append(issues, indexIssue(file, i, SeverityError,
				fmt.Sprintf("pattern %q does not compile: %v", correction.Pattern, err)))
		}
		if previous, duplicate := seen[correction.Pattern]; duplicate {
			issues = append(issues, indexIssue(file, i, SeverityError,
				fmt.Sprintf("duplicate pattern %q (first at index %d)", correction.Pattern, previous)))
		} else {
			seen[correction.Pattern] = i
		}
		if correction.TMDBID <= 0 {
			issues = append(issues, indexIssue(file, i, SeverityError,
				fmt.Sprintf("tmdb_id must be > 0, got %d", correction.TMDBID)))
		}
		switch correction.MediaType {
		case "", MediaTypeTV, MediaTypeMovie:
		default:
			issues = append(issues, indexIssue(file, i, SeverityError,
				fmt.Sprintf("media_type %q must be tv or movie", correction.MediaType)))
		}
		if correction.Year < 0 || (correction.Year > 0 && (correction.Year < 1900 || correction.Year > 2100)) {
			issues = append(issues, indexIssue(file, i, SeverityWarning,
				fmt.Sprintf("year %d looks implausible", correction.Year)))
		}
		switch correction.AddedBy {
		case "", AddedByAI, AddedByHuman:
		default:
			issues = append(issues, indexIssue(file, i, SeverityWarning,
				fmt.Sprintf("added_by %q is neither ai nor human", correction.AddedBy)))
		}
		if correction.AddedAt == "" {
			issues = append(issues, indexIssue(file, i, SeverityWarning,
				"missing added_at"))
		} else if _, err := time.Parse("2006-01-02", correction.AddedAt); err != nil {
			issues = append(issues, indexIssue(file, i, SeverityWarning,
				fmt.Sprintf("added_at %q is not YYYY-MM-DD", correction.AddedAt)))
		}
	}
	return issues
}

// indexIssue builds an issue that points at a list element.
func indexIssue(file string, index int, severity Severity, message string) Issue {
	return Issue{File: file, Index: &index, Severity: severity, Message: message}
}

// fileLevelIssue builds an issue about the document as a whole.
func fileLevelIssue(file string, severity Severity, message string) Issue {
	return Issue{File: file, Severity: severity, Message: message}
}

// fileIssue turns a read failure into an issue. A missing file is an error for
// `rk rules validate`: it promises to check every required document.
func fileIssue(file string, err error) Issue {
	if errors.Is(err, fs.ErrNotExist) {
		return fileLevelIssue(file, SeverityError, "file not found")
	}
	return fileLevelIssue(file, SeverityError, err.Error())
}
