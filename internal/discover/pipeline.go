package discover

// Discovery pulls candidates from many sources, deduplicates them, and writes
// them into the registry.
//
// Dedupe order is a hard contract: ExternalID first (the source's own identity),
// then normalized title+year (heuristic fallback and alias-loss recovery);
// reversing it lets one item enter under two identities. Normalization reuses
// internal/match's Normalize — douban gives no year, so "title+0" and
// "title+2023" deliberately never match (year 0 is no wildcard). Temporary IDs
// are deterministic negative crc32 values: re-pulls always land on the same
// row; crc32 collisions surface as the collision outcome, never overwrites.

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/match"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// The disposition of one candidate in this run. These strings are the --json
// output contract; CLI consumers and regression tests pin them.
const (
	OutcomeNew       = "new"       // 新插入 title
	OutcomeExists    = "exists"    // 去重命中（alias 或 标题+年份）
	OutcomeSkipped   = "skipped"   // 没有可用标题，丢弃
	OutcomeCollision = "collision" // 确定性临时 ID 撞上了另一部作品
	OutcomeDryRun    = "dry-run"   // 只拉取，没写库
	OutcomeFailed    = "failed"    // 写库失败；单条失败不中断整轮，其余候选继续
)

// Failure categories. A pull failure means the source itself is down; a store
// failure means the candidate was fetched but its fact row did not land (this
// includes "stored but alias lost"). Consumers must not read the latter as
// "the site is down".
const (
	FailureKindPull  = "pull"  // 源拉取失败
	FailureKindStore = "store" // 候选写库失败
)

// SourceFailure is the structured form of one failure: Errors keeps the flat
// form for logs, Failures keeps source name and category for --json output.
type SourceFailure struct {
	Source string
	Kind   string
	Err    error
}

// ItemOutcome is the final disposition of one candidate. Items stays the
// []Candidate contract; this struct only adds the status and temporary ID.
type ItemOutcome struct {
	Candidate
	TMDBID int64
	Status string
}

// RunResult summarizes one Run.
type RunResult struct {
	Pulled  int // 所有成功源返回的候选总数
	New     int // 新插入（含已写库但别名未落的候选）
	Skipped int // 去重跳过（exists + skipped + collision）
	// Failed counts candidates whose fact row never landed. A candidate that
	// was stored but lost only its ExternalID alias does not count here: it
	// counts as new/exists and the missing alias goes to Errors/Failures.
	// In the store path, Pulled = New + Skipped + Failed.
	Failed int
	// Errors collects source pull failures and candidate store failures;
	// neither interrupts the rest of the run.
	Errors []error
	Items  []Candidate // 任务书 §2.1 的原始候选（按源顺序）
	// Outcomes corresponds to Items one-to-one (dry-run: every Status is
	// dry-run; a candidate whose store failed gets Status failed).
	Outcomes []ItemOutcome
	// Failures is the structured version of Errors.
	Failures []SourceFailure

	// itemOptions records the Options that produced Items[i]. Unexported:
	// one run can carry several discover: rows, each with its own
	// region/class/tag, and discovered_from must name the row that pulled
	// the candidate, not the Run argument.
	itemOptions []Options
}

// candidateStore is the minimal store surface persist needs (*store.Store
// satisfies it). It is an interface so regression tests can inject a
// single-candidate store failure and prove it does not stop the round.
type candidateStore interface {
	GetAlias(ctx context.Context, raw string) (int64, bool, error)
	GetTitle(ctx context.Context, tmdbID int64) (*registry.Title, error)
	ListTitlesByState(ctx context.Context, state registry.State, limit int) ([]registry.Title, error)
	CreateTitle(ctx context.Context, title *registry.Title) error
	PutAlias(ctx context.Context, raw string, tmdbID int64, note string) error
}

// Pipeline deduplicates candidates from many sources and writes them into
// the registry.
//
// A nil store means dry-run: pull and return results only, never open or
// write the database. This keeps the CLI's --dry-run from duplicating the
// pull and failure-isolation logic.
type Pipeline struct {
	store   candidateStore
	sources []Source
}

// New builds a Pipeline. Nil sources are ignored (a Source implementation
// must not panic, but a nil passed in must not crash the pipeline either);
// st may be nil (dry-run). nil must be stored as a true nil interface: a
// typed-nil would defeat Run's dry-run check.
func New(st *store.Store, sources ...Source) *Pipeline {
	filtered := make([]Source, 0, len(sources))
	for _, source := range sources {
		if source != nil {
			filtered = append(filtered, source)
		}
	}
	var store candidateStore
	if st != nil {
		store = st
	}
	return &Pipeline{store: store, sources: filtered}
}

// Sources returns the sources in registration order, for printing or asserting.
func (p *Pipeline) Sources() []Source {
	out := make([]Source, len(p.sources))
	copy(out, p.sources)
	return out
}

// Run pulls every source and stores the result, returning the summary.
//
// A source failure is recorded (Kind=pull) and the other sources keep going;
// only when every source failed does Run return an error — otherwise the CLI
// would disguise a down site as "nothing new today". Candidate store failures
// are recorded (Kind=store) without stopping the round: a fact row that never
// landed is outcome=failed; a stored title that lost its alias counts as
// new/exists with the missing alias in Errors, so the report does not
// overstate failures. ctx cancellation stops persist early instead of
// grinding through the remaining candidates.
func (p *Pipeline) Run(ctx context.Context, opts Options) (*RunResult, error) {
	result := &RunResult{
		Items:    make([]Candidate, 0),
		Outcomes: make([]ItemOutcome, 0),
	}
	if len(p.sources) == 0 {
		return result, errors.New("discover: pipeline has no sources")
	}

	for _, source := range p.sources {
		// A source that carries its own Options (one discover: row) uses them for
		// this Pull; everything else keeps receiving the Run options as before.
		sourceOpts := opts
		if optioned, ok := source.(PullOptionser); ok {
			sourceOpts = optioned.PullOptions()
		}
		candidates, err := source.Pull(ctx, sourceOpts)
		if err != nil {
			failure := SourceFailure{Source: source.Name(), Kind: FailureKindPull, Err: err}
			result.Failures = append(result.Failures, failure)
			result.Errors = append(result.Errors, fmt.Errorf("%s: %w", source.Name(), err))
			continue
		}
		result.Items = append(result.Items, candidates...)
		for range candidates {
			result.itemOptions = append(result.itemOptions, sourceOpts)
		}
	}
	result.Pulled = len(result.Items)

	if len(result.Failures) == len(p.sources) {
		return result, fmt.Errorf("discover: all %d sources failed: %w",
			len(result.Failures), errors.Join(result.Errors...))
	}

	if p.store == nil {
		for _, candidate := range result.Items {
			result.Outcomes = append(result.Outcomes, ItemOutcome{
				Candidate: candidate,
				Status:    OutcomeDryRun,
			})
		}
		return result, nil
	}

	if err := p.persist(ctx, opts, result); err != nil {
		return result, err
	}
	return result, nil
}

// persist deduplicates result.Items into the store one by one and writes the
// status back into result.Outcomes. A candidate store failure is recorded in
// Failures/Errors and the round continues: no single failure interrupts the
// rest. ctx cancellation stops early — remaining candidates are re-pulled
// next round; grinding through them would only repeat the same fact as noise.
func (p *Pipeline) persist(ctx context.Context, opts Options, result *RunResult) error {
	known, err := p.loadKnownTitleKeys(ctx)
	if err != nil {
		return fmt.Errorf("discover: load existing titles: %w", err)
	}

	for i, candidate := range result.Items {
		if err := ctx.Err(); err != nil {
			return err
		}
		// The Options of the row that produced this candidate, so the
		// discovered_from label matches the configuration that pulled it.
		candidateOpts := opts
		if i < len(result.itemOptions) {
			candidateOpts = result.itemOptions[i]
		}
		outcome, err := p.persistCandidate(ctx, candidateOpts, known, candidate)
		if err != nil {
			// The same fact is written twice: Failures for structured
			// consumers, Errors for flat logs. The error text carries the
			// candidate title so CLI warnings can name it.
			if isAliasLost(err) {
				// The title row is already in the store (inserted this round
				// or pre-existing); only the ExternalID alias is missing, so
				// the next round's title+year dedupe hits and nothing is
				// inserted twice. Count by outcome and report the missing
				// alias as a failure fact — the report does not overstate.
				switch outcome.Status {
				case OutcomeNew:
					result.New++
				default:
					result.Skipped++
				}
				result.Outcomes = append(result.Outcomes, outcome)
				wrapped := fmt.Errorf("discover: candidate %q stored (title %d) but ExternalID alias missing: %w",
					candidate.Title, outcome.TMDBID, err)
				result.Failures = append(result.Failures, SourceFailure{Source: candidate.Source, Kind: FailureKindStore, Err: wrapped})
				result.Errors = append(result.Errors, wrapped)
				continue
			}
			result.Failed++
			wrapped := fmt.Errorf("discover: store candidate %q: %w", candidate.Title, err)
			result.Failures = append(result.Failures, SourceFailure{Source: candidate.Source, Kind: FailureKindStore, Err: wrapped})
			result.Errors = append(result.Errors, wrapped)
			result.Outcomes = append(result.Outcomes, ItemOutcome{
				Candidate: candidate, TMDBID: outcome.TMDBID, Status: OutcomeFailed,
			})
			continue
		}
		switch outcome.Status {
		case OutcomeNew:
			result.New++
		default:
			result.Skipped++
		}
		result.Outcomes = append(result.Outcomes, outcome)
	}
	return nil
}

// aliasLostError marks a store failure where the title row is already in the
// store and only the ExternalID alias is missing. That is a different fact
// from "the fact row never landed": here the candidate is not lost (dedupe
// still hits); there it is lost.
type aliasLostError struct{ err error }

func (e *aliasLostError) Error() string { return e.err.Error() }
func (e *aliasLostError) Unwrap() error { return e.err }

func isAliasLost(err error) bool {
	var lost *aliasLostError
	return errors.As(err, &lost)
}

// persistCandidate dedupes by ExternalID → alias first, then normalized
// title+year → title; a hit skips, otherwise it inserts with the
// deterministic temporary ID.
func (p *Pipeline) persistCandidate(
	ctx context.Context,
	opts Options,
	known map[string]knownTitle,
	candidate Candidate,
) (ItemOutcome, error) {
	title := strings.TrimSpace(candidate.Title)
	outcome := ItemOutcome{Candidate: candidate, Status: OutcomeSkipped}
	if title == "" {
		return outcome, nil
	}

	// Step 1: ExternalID → alias. The key carries the "discover:<source>:"
	// prefix so bare numeric douban/TMDB IDs never pollute alias.raw's
	// real-title semantics.
	aliasKey := ExternalAliasKey(candidate)
	if aliasKey != "" {
		existing, err := p.aliasTitle(ctx, aliasKey)
		if err != nil {
			return outcome, err
		}
		if existing != nil {
			outcome.TMDBID = existing.TMDBID
			outcome.Status = OutcomeExists
			return outcome, nil
		}
	}

	// Step 2: normalized title + year → an existing title (any lifecycle state).
	titleKey := TitleKey(title, candidate.Year)
	if existing, found := known[titleKey]; found {
		if existing.mediaType == registryMediaType(candidate.MediaType) {
			outcome.TMDBID = existing.id
		}
		outcome.Status = OutcomeExists
		return outcome, p.rememberAlias(ctx, aliasKey, outcome)
	}

	// Step 3: deterministic negative temporary ID.
	tempID := TemporaryTitleID(title, candidate.Year)
	outcome.TMDBID = tempID
	outcome.Status = OutcomeNew
	row := buildDiscoveredTitle(candidate, tempID, opts)
	if err := p.store.CreateTitle(ctx, row); err != nil {
		if !errors.Is(err, store.ErrExists) {
			return outcome, err
		}
		// Temporary ID exists: the same item pulled concurrently → exists; a different item hashing onto it → collision.
		existing, getErr := p.store.GetTitle(ctx, tempID)
		if getErr != nil {
			return outcome, getErr
		}
		if !isSameKnownTitle(existing, title, candidate.Year) {
			outcome.Status = OutcomeCollision
			return outcome, nil
		}
		outcome.Status = OutcomeExists
		if existing.MediaType != row.MediaType {
			outcome.TMDBID = 0
			return outcome, nil
		}
	}
	if titleKey != "" {
		known[titleKey] = knownTitle{id: tempID, mediaType: row.MediaType}
	}
	return outcome, p.rememberAlias(ctx, aliasKey, outcome)
}

func (p *Pipeline) aliasTitle(ctx context.Context, key string) (*registry.Title, error) {
	id, found, err := p.store.GetAlias(ctx, key)
	if err != nil || !found {
		return nil, err
	}
	title, err := p.store.GetTitle(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return title, err
}

func (p *Pipeline) rememberAlias(ctx context.Context, key string, outcome ItemOutcome) error {
	if key == "" || outcome.TMDBID == 0 {
		return nil
	}
	if err := p.store.PutAlias(ctx, key, outcome.TMDBID, "discover "+outcome.Source); err != nil {
		// Reaching here means the title row is already in the store (known
		// hit or this round's CreateTitle succeeded): what is missing is the
		// alias, not the candidate.
		return &aliasLostError{err: err}
	}
	return nil
}

type knownTitle struct {
	id        int64
	mediaType string
}

func (p *Pipeline) loadKnownTitleKeys(ctx context.Context) (map[string]knownTitle, error) {
	known := make(map[string]knownTitle)
	for _, state := range registry.LifecycleStates() {
		titles, err := p.store.ListTitlesByState(ctx, state, 0)
		if err != nil {
			return nil, fmt.Errorf("list titles in state %s: %w", state, err)
		}
		for _, title := range titles {
			if key := TitleKey(titleDisplayName(&title), titleYear(&title)); key != "" {
				if prev, found := known[key]; found && prev.id != title.TMDBID {
					known[key] = knownTitle{} // No unique target for an external alias.
				} else {
					known[key] = knownTitle{id: title.TMDBID, mediaType: title.MediaType}
				}
			}
		}
	}
	return known, nil
}

// TitleKey is the "normalized title + year" dedupe key. Normalization reuses
// internal/match.Normalize instead of copying the logic here: the
// full-width/simplified/season/year rules must stay identical to the match
// layer. It returns "" when the normalized title is empty (punctuation-only),
// leaving the deterministic temporary ID as the only fallback.
func TitleKey(title string, year int) string {
	normalized := match.Normalize(title)
	if normalized == "" {
		return ""
	}
	return normalized + "|" + strconv.Itoa(year)
}

// TemporaryTitleID returns the deterministic negative ID of an unmatched
// work: -crc32(TitleKey). The same candidate pulled again must land on the
// same row. crc32 == 0 becomes 1, because -0 is not negative and 0 can never
// be a valid temporary ID.
func TemporaryTitleID(title string, year int) int64 {
	checksum := crc32.ChecksumIEEE([]byte(TitleKey(title, year)))
	if checksum == 0 {
		checksum = 1
	}
	return -int64(checksum)
}

// ExternalAliasKey separates external IDs by source. TMDB numbers movies and
// shows separately, so it uses discover:tmdb:<media_type>:<external_id>;
// other sources use discover:<source>:<external_id>.
func ExternalAliasKey(candidate Candidate) string {
	externalID := strings.TrimSpace(candidate.ExternalID)
	source := strings.TrimSpace(candidate.Source)
	if externalID == "" || source == "" {
		return ""
	}
	if source == "tmdb" {
		source += ":" + registryMediaType(candidate.MediaType)
	}
	return "discover:" + source + ":" + externalID
}

// buildDiscoveredTitle maps a candidate to a Discovered registry row.
func buildDiscoveredTitle(candidate Candidate, tempID int64, opts Options) *registry.Title {
	now := time.Now().Unix()
	from := discoveredFromLabel(candidate, opts)
	row := &registry.Title{
		TMDBID:         tempID,
		MediaType:      registryMediaType(candidate.MediaType),
		State:          registry.StateDiscovered,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}
	if name := strings.TrimSpace(candidate.Title); name != "" {
		row.NameZH = &name
	}
	if candidate.Year > 0 {
		year := candidate.Year
		row.Year = &year
	}
	if origin := strings.ToUpper(strings.TrimSpace(candidate.Origin)); origin != "" {
		row.Origin = &origin
	}
	// popularity means TMDB popularity; mixing
	// other sources' chart scores in would poison later ordering, so only
	// the tmdb source fills this column.
	if candidate.Source == "tmdb" && candidate.Score > 0 {
		popularity := candidate.Score
		row.Popularity = &popularity
	}
	return row
}

// discoveredFromLabel builds title.discovered_from, e.g. "douban:热门",
// "tmdb:discover:KR", "bangumi:calendar", "mikan:classic", "cms:demoalpha".
func discoveredFromLabel(candidate Candidate, opts Options) string {
	switch candidate.Source {
	case "douban":
		tag := strings.TrimSpace(opts.Tag)
		if tag == "" {
			tag = DoubanDefaultTag
		}
		return "douban:" + tag
	case "tmdb":
		if region := strings.ToUpper(strings.TrimSpace(opts.Region)); region != "" {
			return "tmdb:discover:" + region
		}
		return "tmdb:trending"
	case "bangumi":
		switch mode := strings.ToLower(strings.TrimSpace(opts.Tag)); mode {
		case "calendar", "daily":
			return "bangumi:calendar"
		default:
			return "bangumi:rank"
		}
	case "mikan":
		return "mikan:classic"
	default:
		// the cms Source is already "cms:<siteKey>"; use it directly as the label.
		return candidate.Source
	}
}

// registryMediaType maps a candidate media type to the two values
// registry.title allows (movie | tv). "anime" is a series and lands as tv.
func registryMediaType(candidate string) string {
	if strings.EqualFold(strings.TrimSpace(candidate), MediaMovie) {
		return MediaMovie
	}
	return MediaTV
}

// isSameKnownTitle reports whether the existing row is the same work
// (normalized title + year). It only applies to temporary IDs (negative):
// real TMDB rows dedupe by ExternalID or title+year and never reach the
// "same ID, different work" path.
func isSameKnownTitle(existing *registry.Title, title string, year int) bool {
	if existing == nil || existing.TMDBID >= 0 {
		return false
	}
	if titleYear(existing) != year {
		return false
	}
	name := titleDisplayName(existing)
	if key := TitleKey(title, year); key != "" {
		return key == TitleKey(name, year)
	}
	return strings.TrimSpace(name) == strings.TrimSpace(title)
}

// titleDisplayName is the display/compare name: Chinese first, English fallback.
func titleDisplayName(title *registry.Title) string {
	if title == nil {
		return ""
	}
	if title.NameZH != nil && strings.TrimSpace(*title.NameZH) != "" {
		return *title.NameZH
	}
	if title.NameEN != nil {
		return *title.NameEN
	}
	return ""
}

// titleYear reads the nullable year column as 0 for unknown.
func titleYear(title *registry.Title) int {
	if title == nil || title.Year == nil {
		return 0
	}
	return *title.Year
}
