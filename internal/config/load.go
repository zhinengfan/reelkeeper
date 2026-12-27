package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// ErrNotFound means the requested configuration file does not exist. Callers
// use errors.Is to tell "operator has not created this file yet" apart from a
// read, parse, or validation failure. A missing file is never silently treated
// as an empty document: an empty site table would make every request 404.
var ErrNotFound = errors.New("config: file not found")

// envRefPattern matches the ${VAR} form. Substitution happens on the raw YAML
// text before decoding, so secrets (CMS tokens, BT passwords) can live in the
// environment instead of in a file that ends up in git.
var envRefPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// LoadSources reads and validates a sources.yaml document from path.
//
// Validation covers the CMS table because it is the only source kind wired
// into playback: key, name and api are required, key must be
// unique, and api must be an absolute http(s) URL. BT entries are decoded but not
// validated until their adapter needs it.
//
// The discover: section is the one section that is decoded strictly: a
// misspelled field such as `regions` or `limt` fails the load instead of
// silently reverting to trending. Only discover: is strict on purpose — the
// pan adapter reads pan[].base separately, so KnownFields(true) on the
// whole document would reject a supported field.
func LoadSources(path string) (*Sources, error) {
	text, err := readConfigText(path)
	if err != nil {
		return nil, fmt.Errorf("load sources %q: %w", path, err)
	}
	return parseSources(path, text)
}

func ParseSources(raw []byte) (*Sources, error) {
	return parseSources("sources.yaml", ExpandEnv(string(raw)))
}

func parseSources(path, text string) (*Sources, error) {
	if err := strictDiscoverFields(text); err != nil {
		return nil, fmt.Errorf("load sources %q: %w", path, err)
	}
	if err := strictPlaybackFields(text); err != nil {
		return nil, fmt.Errorf("load sources %q: %w", path, err)
	}
	if err := strictCMSAPIPolicyFields(text); err != nil {
		return nil, fmt.Errorf("load sources %q: %w", path, err)
	}
	if err := strictCMSEndpointsFields(text); err != nil {
		return nil, fmt.Errorf("load sources %q: %w", path, err)
	}
	var doc Sources
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, fmt.Errorf("load sources %q: parse YAML: %w", path, err)
	}
	if err := doc.validate(); err != nil {
		return nil, fmt.Errorf("validate sources %q: %w", path, err)
	}
	return &doc, nil
}

// HasDiscoverSection reports whether the document at path contains a non-empty
// discover: section, without validating anything else.
//
// It keeps two very different failures apart: "this deployment
// never configured automatic discovery" (fall back to the built-in `all` order,
// the original behaviour) and "the operator configured discover:, but
// the document does not load" (never fall back silently — the round that really
// discovers reports the configuration error instead). A document that cannot be
// read or parsed answers false; the caller already has that error.
func HasDiscoverSection(path string) bool {
	text, err := readConfigText(path)
	if err != nil {
		return false
	}
	section, err := discoverSectionNode(text)
	if err != nil || section == nil {
		return false
	}
	// `discover:` with nothing after it is the same as absent.
	if section.Kind == yaml.ScalarNode && section.Tag == "!!null" {
		return false
	}
	if section.Kind == yaml.SequenceNode {
		return len(section.Content) > 0
	}
	// A wrong shape (discover: tmdb, a mapping instead of a list) is still a
	// configured section; its load error is deferred, not silently replaced by
	// the built-in order.
	return true
}

// LoadRules reads a rules.yaml document from path. Rules are validated by
// "rk rules validate" (a later task), not while loading: the loader must stay
// usable by the hot-reload path even when a human is mid-edit.
//
// the limits: block is optional but carries code defaults. The raw
// document is decoded twice on purpose — once into Rules for the effective
// values, once into a *int probe that tells an absent key from an explicit 0.
func LoadRules(path string) (*Rules, error) {
	text, err := readConfigText(path)
	if err != nil {
		return nil, fmt.Errorf("load rules %q: %w", path, err)
	}
	var doc Rules
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, fmt.Errorf("load rules %q: parse YAML: %w", path, err)
	}
	explicit, err := explicitLimitFields(text)
	if err != nil {
		return nil, fmt.Errorf("load rules %q: parse YAML: %w", path, err)
	}
	doc.applyLimitDefaults(explicit)
	doc.applyVerifyDefaults()
	if err := doc.validateLimits(); err != nil {
		return nil, fmt.Errorf("validate rules %q: %w", path, err)
	}
	if err := doc.validateVerify(); err != nil {
		return nil, fmt.Errorf("validate rules %q: %w", path, err)
	}
	return &doc, nil
}

// explicitLimitFields reports which limits.* keys the document actually named
// The *int decode is the presence check: a plain int decodes both
// "absent" and "explicitly 0" to 0, which is the ambiguity the default has to
// resolve. A null value (`max_episodes_per_title:`) counts as absent — it
// cannot be an operator's intentional 0.
func explicitLimitFields(text string) (LimitFields, error) {
	var probe struct {
		Limits struct {
			MaxEpisodesPerTitle *int `yaml:"max_episodes_per_title"`
		} `yaml:"limits"`
	}
	if err := yaml.Unmarshal([]byte(text), &probe); err != nil {
		return LimitFields{}, err
	}
	return LimitFields{
		MaxEpisodesPerTitle: probe.Limits.MaxEpisodesPerTitle != nil,
	}, nil
}

// applyLimitDefaults fills in the built-in safety net for keys rules.yaml does
// not name, while leaving every explicit value — including 0 — untouched
// ("default on, explicit 0 takes it down").
func (r *Rules) applyLimitDefaults(explicit LimitFields) {
	if !explicit.MaxEpisodesPerTitle {
		r.Limits.MaxEpisodesPerTitle = DefaultMaxEpisodesPerTitle
	}
	r.Limits.Explicit = explicit
}

// applyVerifyDefaults fills the verify: block for a document that omits it (or
// omits a key). The zero-value distinction is the config's, not the caller's:
// a nil BeforeWrite means "say nothing" and therefore the default (on), while
// an explicit `before_write: false` is the only way to turn L1 off.
func (r *Rules) applyVerifyDefaults() {
	if r.Verify.BeforeWrite == nil {
		value := DefaultVerifyBeforeWrite
		r.Verify.BeforeWrite = &value
	}
	if r.Verify.Concurrency == 0 {
		r.Verify.Concurrency = DefaultVerifyConcurrency
	}
	if r.Verify.TTLDays == 0 {
		r.Verify.TTLDays = DefaultVerifiedTTLDays
	}
}

// validateVerify rejects a verify: block that cannot mean what it says. A
// negative concurrency would be read as "default" by the `> 0` check the
// materializer uses, and a negative TTL would make every artifact look stale.
func (r *Rules) validateVerify() error {
	if r.Verify.Concurrency < 0 {
		return fmt.Errorf("verify.concurrency %d must be >= 0 (0 = default %d)",
			r.Verify.Concurrency, DefaultVerifyConcurrency)
	}
	if r.Verify.TTLDays < 0 {
		return fmt.Errorf("verify.ttl_days %d must be >= 0 (0 = default %d)",
			r.Verify.TTLDays, DefaultVerifiedTTLDays)
	}
	return nil
}

// validateLimits rejects a limits: block that cannot mean what it says. A
// negative cap would be silently treated as "unlimited" by the `> 0` check the
// materializer uses, which is the opposite of what an operator typing -1
// intends.
func (r *Rules) validateLimits() error {
	if r.Limits.MaxEpisodesPerTitle < 0 {
		return fmt.Errorf("limits.max_episodes_per_title %d must be >= 0 (0 = unlimited)",
			r.Limits.MaxEpisodesPerTitle)
	}
	return nil
}

// LoadCorrections reads a corrections.yaml document from path.
func LoadCorrections(path string) (*Corrections, error) {
	var doc Corrections
	if err := loadYAML(path, &doc); err != nil {
		return nil, fmt.Errorf("load corrections %q: %w", path, err)
	}
	return &doc, nil
}

// LoadHooks reads a hooks.yaml document from path.
func LoadHooks(path string) (*Hooks, error) {
	var doc Hooks
	if err := loadYAML(path, &doc); err != nil {
		return nil, fmt.Errorf("load hooks %q: %w", path, err)
	}
	return &doc, nil
}

// SelectionFile is the CMS rule document name. Kept for callers that
// predate the per-kind files; prefer SelectionFileFor(kind).
const SelectionFile = "selection.cms.yaml"

// SelectionFileFor returns the rule document name for one source kind:
// selection.cms.yaml / selection.bt.yaml / selection.pan.yaml.
func SelectionFileFor(kind string) string {
	return "selection." + strings.ToLower(strings.TrimSpace(kind)) + ".yaml"
}

// selectionKind validates a source kind. An unknown kind is a programming error
// (the three adapters are known at compile time), so it fails instead of
// silently loading the CMS rules for a BT lookup.
func selectionKind(kind string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", selector.KindCMS:
		return selector.KindCMS, nil
	case selector.KindBT:
		return selector.KindBT, nil
	case selector.KindPan:
		return selector.KindPan, nil
	default:
		return "", fmt.Errorf("selection: unknown source kind %q (want cms, bt or pan)", kind)
	}
}

// LoadSelection reads selection.cms.yaml into selector.Rules.
//
// Decoding starts from selector.DefaultRules, so a partial file only overrides
// the keys it actually names; an absent file is a normal deployment and yields
// ErrNotFound, which LoadSelectionOrDefault turns into the built-in defaults.
func LoadSelection(path string) (*selector.Rules, error) {
	return LoadSelectionFor(path, selector.KindCMS)
}

// LoadSelectionFor reads any selection.<kind>.yaml document into
// selector.Rules: cms, bt or pan. Decoding starts from
// that kind's defaults, so an absent key keeps the built-in value and a partial
// file cannot accidentally inherit CMS weights (e.g. BT must not inherit
// filters.type_blacklist).
func LoadSelectionFor(path, kind string) (*selector.Rules, error) {
	resolved, err := selectionKind(kind)
	if err != nil {
		return nil, err
	}
	rules := selector.DefaultRulesFor(resolved)
	if err := loadYAML(path, rules); err != nil {
		return nil, fmt.Errorf("load selection %q: %w", path, err)
	}
	// Kind is yaml:"-", so the file cannot spoof it.
	rules.Kind = resolved
	if err := rules.Validate(); err != nil {
		return nil, fmt.Errorf("validate selection %q: %w", path, err)
	}
	return rules, nil
}

// LoadSelectionOrDefault loads <dir>/selection.cms.yaml, falling back to the
// built-in CMS defaults when the file does not exist (backward compatible).
// Any other error — unreadable file, bad YAML, negative weight — is
// returned so a hand-edited config cannot be silently ignored.
func LoadSelectionOrDefault(dir string) (*selector.Rules, error) {
	return LoadSelectionForOrDefault(dir, selector.KindCMS)
}

// LoadSelectionForOrDefault loads <dir>/selection.<kind>.yaml, falling back to
// that kind's built-in defaults. Missing is normal; everything else is loud.
func LoadSelectionForOrDefault(dir, kind string) (*selector.Rules, error) {
	resolved, err := selectionKind(kind)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, SelectionFileFor(resolved))
	rules, err := LoadSelectionFor(path, resolved)
	if errors.Is(err, ErrNotFound) {
		return selector.DefaultRulesFor(resolved), nil
	}
	return rules, err
}

// loadYAML reads path, expands ${VAR} references, and decodes one YAML
// document into out.
func loadYAML(path string, out any) error {
	text, err := readConfigText(path)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal([]byte(text), out); err != nil {
		return fmt.Errorf("parse YAML: %w", err)
	}
	return nil
}

// readConfigText reads path and expands ${VAR} references. Splitting the read
// from the decode lets LoadSources make one extra, section-scoped strict pass
// without re-reading the file.
func readConfigText(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("empty config path")
	}
	dir := filepath.Dir(path)
	generation, err := Generation(dir)
	if err != nil {
		return "", err
	}
	raw, err := ReadDocument(path)
	if check := CheckGeneration(dir, generation); check != nil {
		return "", check
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrNotFound, path)
		}
		return "", fmt.Errorf("read config: %w", err)
	}
	return ExpandEnv(string(raw)), nil
}

// ReadDocument reads the operator's YAML before environment expansion.
func ReadDocument(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		rklog.WarnDocumentPermissions("configuration", info.Mode())
	}
	return io.ReadAll(f)
}

func discoverSectionNode(text string) (*yaml.Node, error) {
	return topLevelSectionNode(text, "discover")
}

// topLevelSectionNode returns the value node of one top-level key, or nil when
// the document has no such key. A parse error is returned as-is: the normal
// decode reports it, and the node walk here must not mask it.
func topLevelSectionNode(text, name string) (*yaml.Node, error) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil {
		return nil, err
	}
	if len(document.Content) == 0 {
		return nil, nil
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == name {
			return root.Content[i+1], nil
		}
	}
	return nil, nil
}

// strictDiscoverFields rejects unknown keys inside discover: rows.
// It is the section-scoped equivalent of yaml.Decoder.KnownFields(true):
// the accepted names come from the DiscoverSource tags, and the diagnostic lists
// them, because "field not found in type" alone does not tell an operator that
// `regions` should be `region`.
//
// A parse error or a wrong shape (e.g. `discover: tmdb`) is left to the normal
// decode and validate; this walk only polices key names of well-formed rows.
func strictDiscoverFields(text string) error {
	section, err := discoverSectionNode(text)
	if err != nil || section == nil || section.Kind != yaml.SequenceNode {
		return nil
	}
	fields := discoverFieldNames()
	known := make(map[string]bool, len(fields))
	for _, name := range fields {
		known[name] = true
	}
	var problems []string
	for i, row := range section.Content {
		if row.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(row.Content); j += 2 {
			key := row.Content[j]
			if known[key.Value] {
				continue
			}
			problems = append(problems, fmt.Sprintf("discover[%d] line %d: unknown field %q", i, key.Line, key.Value))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s (allowed discover fields: %s)",
		strings.Join(problems, ". "), strings.Join(fields, ", "))
}

// strictPlaybackFields rejects unknown keys inside the playback: block.
// The block carries tunables only; a misspelled `concurreny` would
// otherwise silently keep the default, and the operator would tune a knob that
// does not exist. It is section-scoped for the same reason discover: is: the
// rest of sources.yaml still carries fields this package does not model.
func strictPlaybackFields(text string) error {
	section, err := topLevelSectionNode(text, "playback")
	if err != nil || section == nil || section.Kind != yaml.MappingNode {
		return nil
	}
	problems := unknownMappingKeys(section, "playback", structFieldNames(PlaybackRules{}))
	// playback.weights is the one nested mapping with its own key set.
	for i := 0; i+1 < len(section.Content); i += 2 {
		if section.Content[i].Value != "weights" {
			continue
		}
		weights := section.Content[i+1]
		if weights.Kind != yaml.MappingNode {
			continue
		}
		problems = append(problems, unknownMappingKeys(weights, "playback.weights", structFieldNames(PlaybackWeights{}))...)
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s (allowed playback fields: %s)",
		strings.Join(problems, ". "), strings.Join(structFieldNames(PlaybackRules{}), ", "))
}

// strictCMSAPIPolicyFields rejects misspelled station gate fields. Only the
// api_policy subtree is strict; other deployment-specific cms[] fields remain
// tolerated as before.
func strictCMSAPIPolicyFields(text string) error {
	section, err := topLevelSectionNode(text, "cms")
	if err != nil || section == nil || section.Kind != yaml.SequenceNode {
		return nil
	}
	var problems []string
	for i, row := range section.Content {
		if row.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(row.Content); j += 2 {
			if row.Content[j].Value != "api_policy" {
				continue
			}
			policy := row.Content[j+1]
			if policy.Kind != yaml.MappingNode {
				continue
			}
			problems = append(problems, unknownMappingKeys(policy,
				fmt.Sprintf("cms[%d].api_policy", i), structFieldNames(CMSAPIPolicy{}))...)
			for k := 0; k+1 < len(policy.Content); k += 2 {
				rate := policy.Content[k+1]
				if rate.Kind != yaml.MappingNode {
					continue
				}
				problems = append(problems, unknownMappingKeys(rate,
					fmt.Sprintf("cms[%d].api_policy.%s", i, policy.Content[k].Value), structFieldNames(CMSAPIRate{}))...)
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s (allowed cms[].api_policy fields: %s)",
		strings.Join(problems, ". "), strings.Join(structFieldNames(CMSAPIPolicy{}), ", "))
}

// strictCMSEndpointsFields rejects unknown keys inside cms[].endpoints[] rows.
// The endpoint block is new, so no existing document can carry unknown keys
// there, and a misspelled `shared_ids` would silently make a mirror unusable
// for old strm detail requests — the exact failure this field exists to avoid.
// The rest of cms[] stays lenient: deployments may carry fields this package
// does not model.
func strictCMSEndpointsFields(text string) error {
	section, err := topLevelSectionNode(text, "cms")
	if err != nil || section == nil || section.Kind != yaml.SequenceNode {
		return nil
	}
	known := structFieldNames(CMSEndpoint{})
	var problems []string
	for i, row := range section.Content {
		if row.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(row.Content); j += 2 {
			if row.Content[j].Value != "endpoints" {
				continue
			}
			list := row.Content[j+1]
			if list.Kind != yaml.SequenceNode {
				continue
			}
			for k, entry := range list.Content {
				if entry.Kind != yaml.MappingNode {
					continue
				}
				problems = append(problems, unknownMappingKeys(entry,
					fmt.Sprintf("cms[%d].endpoints[%d]", i, k), known)...)
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s (allowed cms[].endpoints[] fields: %s)",
		strings.Join(problems, ". "), strings.Join(known, ", "))
}

// unknownMappingKeys lists the keys of one mapping node that are not in known.
func unknownMappingKeys(node *yaml.Node, section string, known []string) []string {
	allowed := make(map[string]bool, len(known))
	for _, name := range known {
		allowed[name] = true
	}
	var problems []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if allowed[key.Value] {
			continue
		}
		problems = append(problems, fmt.Sprintf("%s line %d: unknown field %q", section, key.Line, key.Value))
	}
	return problems
}

// structFieldNames returns the YAML names of a struct type, in field order.
func structFieldNames(value any) []string {
	typ := reflect.TypeOf(value)
	names := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		tag := strings.Split(typ.Field(i).Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		names = append(names, tag)
	}
	return names
}

// ExpandEnv replaces every ${VAR} in text with os.Getenv("VAR"). An unset
// variable expands to the empty string, which is how optional secrets express
// "not configured".
func ExpandEnv(text string) string {
	if !strings.Contains(text, "${") {
		return text
	}
	return envRefPattern.ReplaceAllStringFunc(text, func(ref string) string {
		name := ref[2 : len(ref)-1]
		return os.Getenv(name)
	})
}

// validate checks the parts of sources.yaml that would otherwise fail much
// later with a confusing HTTP error.
func (s *Sources) validate() error {
	if s.FNTv.ScanOnIngest && !ValidServiceID(s.FNTv.TVLibraryGUID) {
		return errors.New("fntv.scan_on_ingest requires a tv_library_guid")
	}
	if root := s.FNTv.StrmZeroModeRoot; root != "" && (!filepath.IsAbs(root) || filepath.Clean(root) != root || root == string(filepath.Separator)) {
		return errors.New("fntv.strm_zero_mode_root must be a clean absolute media directory path other than the filesystem root")
	}
	if err := s.Playback.Validate(); err != nil {
		return err
	}
	seen := make(map[string]int, len(s.CMS))
	cmsOrder := make([]string, 0, len(s.CMS))
	for i := range s.CMS {
		site := &s.CMS[i]
		where := fmt.Sprintf("cms[%d]", i)
		key := strings.TrimSpace(site.Key)
		if key == "" {
			return fmt.Errorf("%s: key is required", where)
		}
		if previous, dup := seen[key]; dup {
			return fmt.Errorf("%s: duplicate key %q (already used by cms[%d])", where, key, previous)
		}
		site.Key = key
		seen[key] = i
		cmsOrder = append(cmsOrder, key)

		if strings.TrimSpace(site.Name) == "" {
			return fmt.Errorf("%s (%s): name is required", where, key)
		}
		if api := strings.TrimSpace(site.API); api != "" {
			if err := validateHTTPURL(api); err != nil {
				return fmt.Errorf("%s (%s): api %q: %w", where, key, api, err)
			}
			if referer := strings.TrimSpace(site.Referer); referer != "" {
				if err := validateHTTPURL(referer); err != nil {
					return fmt.Errorf("%s (%s): referer %q: %w", where, key, referer, err)
				}
			}
		}
		for j := range site.Endpoints {
			endpoint := &site.Endpoints[j]
			endpoint.API = strings.TrimSpace(endpoint.API)
			endpoint.Referer = strings.TrimSpace(endpoint.Referer)
			endpointWhere := fmt.Sprintf("%s.endpoints[%d]", where, j)
			if err := validateHTTPURL(endpoint.API); err != nil {
				return fmt.Errorf("%s (%s): api %q: %w", endpointWhere, key, endpoint.API, err)
			}
			if endpoint.Referer != "" {
				if err := validateHTTPURL(endpoint.Referer); err != nil {
					return fmt.Errorf("%s (%s): referer %q: %w", endpointWhere, key, endpoint.Referer, err)
				}
			}
		}
		// One API base may appear only once per site: a duplicate would turn the
		// ordered mirror list into a request sent twice to the same host.
		if err := validateCMSEndpointsUnique(*site); err != nil {
			return fmt.Errorf("%s (%s): %w", where, key, err)
		}
		if len(site.EndpointList()) == 0 {
			return fmt.Errorf("%s (%s): api is required (or at least one endpoints[].api)", where, key)
		}
	}

	// discover: is the automatic discovery plan. A row is a source
	// plus the Options handed to its Pull; a typo there would otherwise surface
	// only as "discovered=0" inside the serve timer. Fields a given source does
	// not read are still passed through (Options is shared by design), so only
	// structural mistakes are rejected here.
	for i := range s.Discover {
		entry := &s.Discover[i]
		where := fmt.Sprintf("discover[%d]", i)
		entry.Source = strings.ToLower(strings.TrimSpace(entry.Source))
		entry.Site = strings.TrimSpace(entry.Site)
		entry.Region = strings.TrimSpace(entry.Region)
		entry.Class = strings.TrimSpace(entry.Class)
		entry.Tag = strings.TrimSpace(entry.Tag)

		switch entry.Source {
		case "":
			return fmt.Errorf("%s: source is required (douban, tmdb, bangumi, mikan or cms)", where)
		case "douban", "tmdb", "bangumi", "mikan":
			if entry.Site != "" {
				return fmt.Errorf("%s (%s): site %q is only valid for source: cms", where, entry.Source, entry.Site)
			}
		case "cms":
			if entry.Site == "" {
				return fmt.Errorf("%s (cms): site is required (a cms[].key from the same file)", where)
			}
			if _, ok := seen[entry.Site]; !ok {
				return fmt.Errorf("%s (cms): site %q is not a cms[].key (available: %s)",
					where, entry.Site, strings.Join(cmsOrder, ", "))
			}
		default:
			return fmt.Errorf("%s: unknown source %q (want douban, tmdb, bangumi, mikan or cms; omit discover: to keep the built-in order)",
				where, entry.Source)
		}
		if entry.Limit < 0 {
			return fmt.Errorf("%s (%s): limit %d must be >= 0 (0 = default)", where, entry.Source, entry.Limit)
		}
	}
	return nil
}

// validateCMSEndpointsUnique rejects a site that lists the same API base twice
// (including api repeated inside endpoints[]).
func validateCMSEndpointsUnique(site CMSSource) error {
	seen := make(map[string]int, len(site.Endpoints)+1)
	for i, endpoint := range site.EndpointList() {
		if previous, dup := seen[endpoint.API]; dup {
			return fmt.Errorf("endpoints: api %q appears twice (entry %d and %d)", endpoint.API, previous, i)
		}
		seen[endpoint.API] = i
	}
	return nil
}

// validateHTTPURL requires an absolute http(s) URL. A CMS API base without a
// scheme would be parsed as a relative path and every request would silently
// go nowhere.
func validateHTTPURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https")
	}
	if u.Hostname() == "" {
		return errors.New("missing host")
	}
	return nil
}
