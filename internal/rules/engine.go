package rules

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// compiledCorrection is a correction whose regexp already compiled.
type compiledCorrection struct {
	Correction
	re *regexp.Regexp
}

// engineState is an immutable snapshot. Reload swaps the whole pointer, so a
// reader never sees a half-updated rule set.
type engineState struct {
	rules       RuleSet
	corrections []compiledCorrection
	routing     []RoutingRule
	prune       *PruneRules
}

// StateLookup resolves the current lifecycle state of a title. ShouldPrune's
// signature only receives artifact + user state, so a `state: Dropped` prune
// condition needs this hook. When it is not set, state conditions simply do
// not match (conservative: never prune what we cannot verify).
type StateLookup func(tmdbID int64) (registry.State, bool)

// Engine holds the compiled rule documents. It is safe for concurrent use.
type Engine struct {
	dir string

	mu       sync.RWMutex
	state    *engineState
	warnings []string

	writeMu sync.Mutex
	lookup  StateLookup
}

// Load reads rules.yaml and corrections.yaml from dir and compiles them.
// rules.yaml is required; corrections.yaml may be absent (an empty rule set is
// valid and is reported as a warning) so a fresh data directory can still
// match, while `rk rules validate` still flags the missing file.
func Load(dir string) (*Engine, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("rules: empty directory")
	}
	engine := &Engine{dir: filepath.Clean(dir)}
	if err := engine.Reload(); err != nil {
		return nil, err
	}
	return engine, nil
}

// Dir is the directory the engine was loaded from.
func (e *Engine) Dir() string {
	return e.dir
}

// Reload re-reads both documents. On error the previous snapshot stays active,
// which keeps a mid-edit file from breaking a running serve process.
func (e *Engine) Reload() error {
	state, warnings, err := loadState(e.dir)
	if err != nil {
		return fmt.Errorf("rules: load %q: %w", e.dir, err)
	}
	e.mu.Lock()
	e.state = state
	e.warnings = warnings
	e.mu.Unlock()
	return nil
}

// Warnings returns the load-time warnings (unknown `when` keys, missing
// optional files). The slice is a copy.
func (e *Engine) Warnings() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return append([]string(nil), e.warnings...)
}

// SetStateLookup installs the callback used by state-based prune conditions.
func (e *Engine) SetStateLookup(lookup StateLookup) {
	e.mu.Lock()
	e.lookup = lookup
	e.mu.Unlock()
}

// Rules returns the parsed rules.yaml document.
func (e *Engine) Rules() RuleSet {
	e.mu.RLock()
	defer e.mu.RUnlock()
	set := e.state.rules
	if score := set.Match.AutoAcceptScore; score != nil {
		value := *score
		set.Match.AutoAcceptScore = &value
	}
	return set
}

// AutoAcceptScore returns the configured threshold with defaults applied.
func (e *Engine) AutoAcceptScore() float64 {
	return e.Rules().AutoAccept()
}

// Weights returns the configured match weights with defaults applied.
func (e *Engine) Weights() MatchWeights {
	return e.Rules().EffectiveWeights()
}

// Corrections returns every correction in file order. The slice and its
// elements are copies, so callers can render them without holding a lock.
func (e *Engine) Corrections() []Correction {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Correction, 0, len(e.state.corrections))
	for _, correction := range e.state.corrections {
		out = append(out, correction.Correction)
	}
	return out
}

// LookupCorrection applies step 1 of the match pipeline:
// corrections.yaml regex, first match wins. When the rule carries a year, the
// caller's year must agree unless the caller does not know it; an unknown year
// may still be resolved by the rule. No network access happens here.
func (e *Engine) LookupCorrection(rawTitle string, year int) (*Correction, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, candidate := range e.state.corrections {
		if candidate.Year != 0 && year != 0 && candidate.Year != year {
			continue
		}
		if candidate.re.MatchString(rawTitle) {
			found := candidate.Correction
			return &found, true
		}
	}
	return nil, false
}

type RouteMode uint8

const (
	RouteAuto RouteMode = iota
	RouteManual
	RouteSave
	RouteFavorite
)

func (r RoutingRule) appliesTo(mode RouteMode) bool {
	switch r.Purpose {
	case "play":
		return mode == RouteAuto
	case "save":
		switch r.Grant {
		case "manual":
			return mode == RouteManual
		case "intent":
			return mode == RouteSave
		case "follow_favorite":
			return mode == RouteFavorite
		default:
			return mode != RouteAuto
		}
	default:
		return true
	}
}

func (r RoutingRule) validatePurpose() error {
	switch r.Purpose {
	case "", "play":
		if r.Grant != "" {
			return errors.New("grant requires purpose save")
		}
		if r.Purpose == "play" && strings.EqualFold(r.Action, ActionDownload) {
			return errors.New("play rules cannot authorize downloads")
		}
	case "save":
		switch r.Grant {
		case "", "manual", "intent", "follow_favorite":
		default:
			return errors.New("grant must be manual, intent or follow_favorite")
		}
	default:
		return errors.New("purpose must be play or save")
	}
	return nil
}

type DownloadPolicy interface {
	DownloadConfig() DownloadRules
	RouteFor(*registry.Title, bool, RouteMode) RouteDecision
}

func (e *Engine) CurrentPolicy() (DownloadPolicy, error) { return Load(e.dir) }

func (e *Engine) RouteFor(title *registry.Title, favorited bool, mode RouteMode) RouteDecision {
	e.mu.RLock()
	routing := e.state.routing
	download := e.state.rules.Download
	e.mu.RUnlock()

	decision := RouteDecision{Action: ActionStream, RuleIndex: -1}
	for i, rule := range routing {
		if !rule.appliesTo(mode) || len(rule.When.unknown) > 0 {
			continue
		}
		if !routeMatches(rule.When, title, favorited) {
			continue
		}
		decision.Prefer = append([]string(nil), rule.Prefer...)
		decision.MinQuality = rule.MinQuality
		decision.Action = strings.TrimSpace(rule.Action)
		if decision.Action == "" {
			decision.Action = ActionStream
		}
		decision.TargetQuality = rule.TargetQuality
		decision.PreferredQuality = rule.PreferredQuality
		decision.RuleIndex = i
		if mode == RouteFavorite && rule.Grant != "follow_favorite" {
			decision.Action = ActionStream
		}
		break
	}
	switch mode {
	case RouteManual:
		download.Auto = true
	case RouteSave:
		download.Auto = download.Auto && (len(download.AutoGrants) == 0 || slices.Contains(download.AutoGrants, "intent"))
	case RouteFavorite:
		download.Auto = download.Auto && (len(download.AutoGrants) == 0 || slices.Contains(download.AutoGrants, "follow_favorite"))
	}
	decision.Download, decision.DownloadKinds, decision.Denial = resolveDownloadPermission(download, decision)
	return decision
}

// DownloadConfig returns the effective download permission block. It is the
// config half of the permission; RouteFor resolves it against the per-rule intent.
func (e *Engine) DownloadConfig() DownloadRules {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.state.rules.Download.Effective()
}

// resolveDownloadPermission turns "the rule asked for a download" into "this
// round may create one, on these channels". Every path that does not end in an
// explicit, non-empty channel list denies, because a denied download is a
// visible no-op while an accidental one copies a show and deletes the source.
func resolveDownloadPermission(cfg DownloadRules, decision RouteDecision) (bool, []string, string) {
	if !strings.EqualFold(strings.TrimSpace(decision.Action), ActionDownload) {
		return false, nil, DenialRuleStream
	}
	if !cfg.Auto {
		return false, nil, DenialPermissionOff
	}

	// The rule narrows the global permission; it never widens it. A rule with
	// no prefer list inherits the configured channels in their written order.
	wanted := decision.Prefer
	if len(wanted) == 0 {
		wanted = cfg.Kinds
	}
	var allowed []string
	for _, kind := range wanted {
		kind = normalizeSourceKind(kind)
		if !IsDownloadKind(kind) {
			continue
		}
		if !containsKind(cfg.Kinds, kind) || containsKind(allowed, kind) {
			continue
		}
		allowed = append(allowed, kind)
	}
	if len(allowed) == 0 {
		return false, nil, DenialNoChannel
	}
	return true, allowed, ""
}

// ShouldPrune evaluates lifecycle.prune.
//
// When pruning is disabled (the shipped default) it is always false: ReelKeeper
// never deletes content unless an operator explicitly turns pruning on.
//
// Only mp4 artifacts written into the library are eligible; strm files (CMS)
// and cloud-drive mounts never are.
// disk_guard is a global gate evaluated by the caller that decides when to run
// the prune pass; this per-artifact function cannot see disk usage.
func (e *Engine) ShouldPrune(artifact *registry.Artifact, user *registry.UserState) bool {
	e.mu.RLock()
	prune := e.state.prune
	lookup := e.lookup
	e.mu.RUnlock()

	if prune == nil || !prune.Enabled || artifact == nil {
		return false
	}
	if !pruneApplies(artifact, prune.AppliesTo) {
		return false
	}
	now := time.Now()
	for _, rule := range prune.Rules {
		if len(rule.When.unknown) > 0 {
			continue
		}
		if !pruneMatches(rule.When, artifact, user, lookup, now) {
			continue
		}
		return strings.EqualFold(strings.TrimSpace(rule.Action), ActionPrune)
	}
	return false
}

// AppendCorrection validates c, appends it to corrections.yaml in a
// human-readable form, and reloads the compiled snapshot so the very next Run
// in this process hits the new rule. This is the "rule solidification" step of
// the closed loop.
func (e *Engine) AppendCorrection(c Correction) error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	path := filepath.Join(e.dir, CorrectionsFile)
	if err := AppendCorrectionFile(path, c); err != nil {
		return err
	}
	return e.Reload()
}

// loadState reads and compiles both YAML documents.
func loadState(dir string) (*engineState, []string, error) {
	generation, err := config.Generation(dir)
	if err != nil {
		return nil, nil, err
	}
	rulesPath := filepath.Join(dir, RulesFile)
	rawRules, err := os.ReadFile(rulesPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("%s: %w", rulesPath, fs.ErrNotExist)
		}
		return nil, nil, fmt.Errorf("read %s: %w", rulesPath, err)
	}
	var set RuleSet
	if err := yaml.Unmarshal(rawRules, &set); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", rulesPath, err)
	}
	// The download permission is validated while loading, not only by
	// `rk rules validate`: `kinds: [tp]` or `auto: true` with no channels would
	// silently mean "never download", and an operator would debug the wrong thing
	// for a while. A load error fails the round/serve wiring loudly instead.
	if err := ValidateDownloadRules(set.Download); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", rulesPath, err)
	}

	var warnings []string
	for i, rule := range set.Routing {
		if err := errors.Join(rule.validatePurpose(), rule.validateQuality()); err != nil {
			return nil, nil, fmt.Errorf("routing[%d]: %w", i, err)
		}
		if unknown := rule.When.UnknownFields(); len(unknown) > 0 {
			warnings = append(warnings, fmt.Sprintf(
				"routing[%d]: unknown when field %s. Skipping rule",
				i, quoteList(unknown)))
		}
	}
	var prune *PruneRules
	if set.Lifecycle.Prune != nil {
		prune = set.Lifecycle.Prune
		for i, rule := range prune.Rules {
			if unknown := rule.When.UnknownFields(); len(unknown) > 0 {
				warnings = append(warnings, fmt.Sprintf(
					"lifecycle.prune.rules[%d] (%s): unknown when field %s. Skipping rule",
					i, rule.Name, quoteList(unknown)))
			}
		}
	}

	correctionsPath := filepath.Join(dir, CorrectionsFile)
	rawCorrections, err := os.ReadFile(correctionsPath)
	if errors.Is(err, fs.ErrNotExist) {
		warnings = append(warnings, fmt.Sprintf("%s missing. Continuing without corrections", correctionsPath))
		rawCorrections = nil
	} else if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", correctionsPath, err)
	}

	var doc CorrectionsDoc
	if len(rawCorrections) > 0 {
		if err := yaml.Unmarshal(rawCorrections, &doc); err != nil {
			return nil, nil, fmt.Errorf("parse %s: %w", correctionsPath, err)
		}
	}
	compiled, err := compileCorrections(doc.Corrections)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", correctionsPath, err)
	}

	if err := config.CheckGeneration(dir, generation); err != nil {
		return nil, nil, err
	}
	return &engineState{
		rules:       set,
		corrections: compiled,
		routing:     set.Routing,
		prune:       prune,
	}, warnings, nil
}

// compileCorrections validates and compiles every rule. Load fails loudly on a
// bad regex rather than silently dropping a correction the operator believes
// is active; `rk rules validate` lists all such problems at once.
func compileCorrections(corrections []Correction) ([]compiledCorrection, error) {
	compiled := make([]compiledCorrection, 0, len(corrections))
	seen := make(map[string]int, len(corrections))
	for i, correction := range corrections {
		if strings.TrimSpace(correction.Pattern) == "" {
			return nil, fmt.Errorf("corrections[%d]: pattern is empty", i)
		}
		if previous, duplicate := seen[correction.Pattern]; duplicate {
			return nil, fmt.Errorf("corrections[%d]: duplicate pattern %q (first at %d)",
				i, correction.Pattern, previous)
		}
		seen[correction.Pattern] = i

		re, err := regexp.Compile(correction.Pattern)
		if err != nil {
			return nil, fmt.Errorf("corrections[%d] (%q): compile pattern: %w", i, correction.Pattern, err)
		}
		if correction.TMDBID <= 0 {
			return nil, fmt.Errorf("corrections[%d] (%q): tmdb_id must be > 0, got %d",
				i, correction.Pattern, correction.TMDBID)
		}
		switch correction.MediaType {
		case "", MediaTypeTV, MediaTypeMovie:
		default:
			return nil, fmt.Errorf("corrections[%d] (%q): media_type %q must be tv or movie",
				i, correction.Pattern, correction.MediaType)
		}
		compiled = append(compiled, compiledCorrection{Correction: correction, re: re})
	}
	return compiled, nil
}

// routeMatches evaluates one routing condition. All present fields must match.
func routeMatches(condition RouteCondition, title *registry.Title, favorited bool) bool {
	if condition.Origin != "" {
		if title == nil || title.Origin == nil {
			return false
		}
		if !strings.EqualFold(strings.TrimSpace(*title.Origin), strings.TrimSpace(condition.Origin)) {
			return false
		}
	}
	if len(condition.Tags) > 0 {
		if title == nil {
			return false
		}
		values := append(jsonList(title.Genres), jsonList(title.Keywords)...)
		for _, want := range condition.Tags {
			if !containsTag(values, want) {
				return false
			}
		}
	}
	if condition.Favorited != nil && *condition.Favorited != favorited {
		return false
	}
	return true
}

// pruneApplies enforces §5.1: only mp4 artifacts are eligible. An explicit
// applies_to list may narrow that further, but it can never enable pruning of
// strm files.
func pruneApplies(artifact *registry.Artifact, appliesTo []string) bool {
	if artifact.Kind == nil || !strings.EqualFold(strings.TrimSpace(*artifact.Kind), "mp4") {
		return false
	}
	if len(appliesTo) == 0 {
		return true
	}
	for _, value := range appliesTo {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "mp4", "artifact_mp4":
			return true
		}
	}
	return false
}

// pruneMatches evaluates one ordered prune condition. Absent fields don't
// constrain; present fields must all match.
func pruneMatches(
	condition PruneCondition,
	artifact *registry.Artifact,
	user *registry.UserState,
	lookup StateLookup,
	now time.Time,
) bool {
	if condition.Favorited != nil {
		favorited := false
		if user != nil && user.Favorited != nil {
			favorited = *user.Favorited
		}
		if *condition.Favorited != favorited {
			return false
		}
	}

	watched := 0
	if user != nil && user.WatchedTo != nil {
		watched = *user.WatchedTo
	}
	if condition.WatchedEpisodes != nil && watched != *condition.WatchedEpisodes {
		return false
	}
	if condition.WatchedEpisodesGE != nil && watched < *condition.WatchedEpisodesGE {
		return false
	}

	if condition.OlderThanDays != nil {
		if artifact.WrittenAt == nil {
			return false
		}
		age := now.Sub(time.Unix(*artifact.WrittenAt, 0))
		if age < time.Duration(*condition.OlderThanDays)*24*time.Hour {
			return false
		}
	}

	if condition.State != "" {
		if lookup == nil || artifact.TMDBID == nil {
			return false
		}
		state, ok := lookup(*artifact.TMDBID)
		if !ok || !strings.EqualFold(state.String(), condition.State) {
			return false
		}
	}
	return true
}

// containsTag reports whether any genre/keyword contains want (case-insensitive
// substring, so "4K" also matches "4K杜比视界").
func containsTag(values []string, want string) bool {
	want = trimLower(want)
	if want == "" {
		return false
	}
	for _, value := range values {
		value = trimLower(value)
		if value == want || strings.Contains(value, want) {
			return true
		}
	}
	return false
}

// jsonList decodes a JSON array stored in a nullable TEXT column. A malformed
// value yields nil rather than failing a routing decision.
func jsonList(raw *string) []string {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	var values []string
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return nil
	}
	return values
}

// quoteList formats unknown field names for warnings.
func quoteList(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, fmt.Sprintf("%q", value))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
