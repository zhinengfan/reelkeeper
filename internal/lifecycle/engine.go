// Package lifecycle is the executor of the state machine in internal/registry: it decides a title's next step and performs exactly that step.
//
// Ownership rules: every state change goes through store.TransitionTitle — the
// only writer of title.state, appending the matching event in the same
// transaction; moves are attempted only after registry.ValidTransition accepts
// them, illegal edges become blocked Steps; external capabilities (match, source,
// materialize) are injected callbacks so the chain tests without network.
// Materialized → Available is optimistic (fact #14: 飞牛 inotify picks up a local
// file within 7–9 seconds); no API call and no wait.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/events"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Action values returned in Step.Action. The first group is the state-machine
// vocabulary of registry.ValidTransition; watch and prune are the two additional
// steps named in the same table.
const (
	ActionMatch       = "match"
	ActionSource      = "source"
	ActionMaterialize = "materialize"
	ActionWatch       = "watch"
	ActionPrune       = "prune"
	ActionNoop        = "noop"
	ActionBlocked     = "blocked"
	// ActionDryRun is reported by the pipeline planner: the step is what a real
	// round would do, and nothing was written. It never comes out of Advance.
	ActionDryRun = "dry-run"
)

// Step.Reason vocabulary: tell the five "nothing happened" outcomes apart
// without parsing prose — policy refusal, empty candidate set, quality miss,
// failure, and existing_task (already done/queued; never re-triggers an
// external call). Each name maps to a different fix.
const (
	// ReasonPermission: the routing decision does not permit landing this title
	// on disk (default stream, download.auto off, or no permitted channel).
	ReasonPermission = "permission"
	// ReasonRulesUnverified: rules.yaml / corrections.yaml could not be re-read, so
	// no permission on disk can be confirmed. A stream may use the previous
	// snapshot; a landing copy may not, because it can delete the cloud source.
	ReasonRulesUnverified = "rules_unverified"
	// ReasonQuality: candidates existed but none met routing.min_quality.
	ReasonQuality = "quality"
	// ReasonQualityUnproven: the rule set an explicit min_quality and the candidate
	// is a landing channel that advertises no resolution at all. A stream may
	// still be attempted (source.quality is a hint), but a copy into the library is
	// an irreversible external write that needs evidence it meets the floor.
	ReasonQualityUnproven = "quality_unproven"
	// ReasonNoCandidate: the source step found nothing usable at all.
	ReasonNoCandidate = "no_candidate"
	// ReasonFailed: a real failure (network, store, materializer error, …).
	ReasonFailed = "failed"
	// ReasonExistingTask: an equivalent task/artifact already exists, so nothing
	// was called. Never a failure by itself.
	ReasonExistingTask = "existing_task"
	// ReasonChannelUnsupported: the policy allows a landing channel this build
	// cannot run unattended (bt needs a finished download, pan needs a transfer
	// adapter for share locators).
	ReasonChannelUnsupported = "channel_unsupported"
	// ReasonTransferPending: the share handoff started (or reused) an external
	// transfer task but the mount does not show the files yet. Nothing was copied;
	// the next round retries, and the task is reused rather than duplicated.
	ReasonTransferPending = "transfer_pending"
	// ReasonWithdrawn: the persisted withdrawal marker covers this
	// work/episode, so no file may be written or downloaded. It is a decision,
	// not a failure: the title stays in its state and `rk library restore
	// --apply` is the only thing that changes the answer.
	ReasonWithdrawn = "withdrawn"
	// ReasonDownloadQueued: an explicit save plan created (or already had)
	// download jobs. It is a decision to stay in the current state, never a
	// reason to move a title forward on the strength of a queued job.
	ReasonDownloadQueued = "download_queued"
)

// SourceSkip reasons reported by a SourceFinder for a channel it did not
// probe. They are what lets the round explain "no candidate" without guessing.
const (
	// SkipPolicy: the routing rule's prefer list excludes this channel.
	SkipPolicy = "policy"
	// SkipPermission: the channel would land on disk and the download gate is off.
	SkipPermission = "permission"
	// SkipUnsupported: no unattended adapter for this channel in this build.
	SkipUnsupported = "unsupported"
	// SkipUnavailable: the channel is configured but unusable right now (no
	// mount, no credentials, alive: false, …).
	SkipUnavailable = "unavailable"
)

// Decision queue kinds: aliases of the single definition in internal/registry.
// They used to be duplicated literals here — the drift that once made a
// no_match backlog unresolvable. Producers now point at registry;
// engine_test.go pins the values.
const (
	KindMatchAmbiguous = registry.KindMatchAmbiguous
	KindNoMatch        = registry.KindNoMatch
	KindNoSource       = registry.KindNoSource
)

// Sentinel errors. Every one of them is wrapped with context before it reaches
// Step.Err, so callers can use errors.Is while still seeing which title failed.
var (
	ErrNoStore         = errors.New("lifecycle: store is not configured")
	ErrNoMatcher       = errors.New("lifecycle: matcher is not configured")
	ErrNoMatchResult   = errors.New("lifecycle: matcher returned no result")
	ErrNoSourceFinder  = errors.New("lifecycle: source finder is not configured")
	ErrNoSource        = errors.New("lifecycle: no source available")
	ErrNoMaterializer  = errors.New("lifecycle: materializer is not configured")
	ErrNoDownloader    = errors.New("lifecycle: pan downloader is not configured")
	ErrNoArtifacts     = errors.New("lifecycle: materializer produced no artifact")
	ErrNoSourceStore   = errors.New("lifecycle: source store is not configured")
	ErrNoUserState     = errors.New("lifecycle: user state store is not configured")
	ErrNoArtifactStore = errors.New("lifecycle: artifact store is not configured")
	ErrNoRules         = errors.New("lifecycle: rule engine is not configured")

	// ErrMatchSkipped marks a matcher call deliberately not attempted because the
	// same title already failed earlier this round (cached transient failure). The
	// engine still reports a blocked Step, but Step.Skipped is set and callers must
	// not count it as a real failure.
	ErrMatchSkipped = errors.New("lifecycle: match skipped for this round")

	// ErrSourceLookup: SourceFinder returned no usable result; the finder's own
	// error carries the reasons. Callers can tell "no source right now" from a
	// store/config failure; advanceMatched blocks either way, backfill treats only
	// this one as no-source and keeps going.
	ErrSourceLookup = errors.New("lifecycle: source lookup failed")

	// ErrDownloadNotPermitted: the title's only usable sources are landing channels
	// (pan/bt) the routing rules do not permit an automated round to use. A policy
	// answer, not a source failure: the fix is a rules.yaml edit (download.auto +
	// download.kinds + action: download) or a manual `rk episode fetch`.
	ErrDownloadNotPermitted = errors.New("lifecycle: automatic download not permitted by routing rules")

	// ErrQualityBelowFloor marks a title whose candidates all advertise a quality
	// below routing.min_quality. It is the difference between "nothing found" and
	// "found, but not good enough".
	ErrQualityBelowFloor = errors.New("lifecycle: no candidate meets routing.min_quality")

	// ErrQualityUnknown marks a title whose only permitted candidates are landing
	// channels that advertise no resolution while the rule sets an explicit
	// min_quality. There is no evidence for the floor, and a copy into the library
	// is not reversible, so it stays closed (a repairable config/source problem).
	ErrQualityUnknown = errors.New("lifecycle: candidate advertises no resolution to prove routing.min_quality")

	// ErrRulesUnverified marks a step whose rules could not be re-read, so the
	// effective disk-landing permission cannot be confirmed. Streaming may continue
	// on the previous snapshot; an automated copy/download must not start.
	ErrRulesUnverified = errors.New("lifecycle: rules could not be re-read; automatic download stays closed")

	// ErrTransferPending marks a share handoff whose external transfer task was
	// accepted but whose files are not readable under the mount yet. It is a
	// retryable external state, not a failure of this round: nothing was copied,
	// nothing was deleted, and the recorded task is reused next time.
	ErrTransferPending = errors.New("lifecycle: pan transfer is still in progress")

	// ErrNoTransferAdapter marks a share locator (a PanSou link) when no handoff
	// adapter is wired: the copy step needs a mount path, and turning a share into
	// one is the QAS/transfer job. Saying so beats "mount path is not inside the
	// mount root".
	ErrNoTransferAdapter = errors.New("lifecycle: no pan transfer adapter is configured for share locators")

	// ErrArtifactConflict marks a copied file whose destination path is already
	// registered to different coordinates (another title, season, episode or kind).
	// Not an idempotent duplicate: counting it as success would let the copy look
	// materialized while the registry points at a different fact.
	ErrArtifactConflict = store.ErrArtifactConflict
)

// Store is the part of store.Store the engine needs. *store.Store satisfies it;
// tests can wrap it to make one title fail without affecting the others.
type Store interface {
	GetTitle(ctx context.Context, tmdbID int64) (*registry.Title, error)
	ListTitlesByState(ctx context.Context, state registry.State, limit int) ([]registry.Title, error)
	TransitionTitle(ctx context.Context, tmdbID int64, to registry.State) error
	UpsertSource(ctx context.Context, source *registry.Source) (int64, error)
	PushDecision(ctx context.Context, kind string, payload any) (int64, error)
	WriteCopiedArtifacts(ctx context.Context, artifacts []registry.Artifact) (written, existing int, err error)
}

// transitionEventStore is the optional capability of store.Store that reports
// the id of the event row written with a transition. When the store implements
// it, every delivered event carries its real id; otherwise the sink resolves it
// from the stream (see events.Bus.EmitDelivered).
type transitionEventStore interface {
	TransitionTitleWithEvent(ctx context.Context, tmdbID int64, to registry.State) (int64, error)
}

// EventSink delivers transitions that are already durable in the event stream.
// events.Bus implements it; a nil sink disables delivery (the event rows are
// still written by the store).
type EventSink = events.Sink

// MatchResult is what a Matcher reports for one Discovered title.
//
// Queued=true means the match pipeline parked the title in decision_queue (the
// engine leaves it in Discovered, no error); an internal/match adapter must set
// it whenever Outcome.Source == queued, even if Outcome.TmdbID carries the best
// ambiguous candidate — the engine must not adopt that. QueueID == 0 means the
// engine writes the queue row.
//
// Transitioned means the matcher already performed Discovered → Matched via
// store.TransitionTitle (internal/match, linkTitle); the engine uses it only for
// webhook delivery so an earlier round never emits title.matched again.
type MatchResult struct {
	TMDBID       int64  `json:"tmdb_id,omitempty"`
	Queued       bool   `json:"queued,omitempty"`
	QueueID      int64  `json:"queue_id,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Detail       string `json:"detail,omitempty"`
	Transitioned bool   `json:"transitioned,omitempty"`
}

// Matcher resolves one Discovered title. Implementations may create/enrich the
// canonical row and may already perform Discovered → Matched via
// store.TransitionTitle (internal/match does); the engine re-reads and issues
// the transition itself only while the state is still Discovered — no second event.
type Matcher interface {
	Match(ctx context.Context, title *registry.Title) (*MatchResult, error)
}

// MatcherFunc adapts a function to Matcher.
type MatcherFunc func(ctx context.Context, title *registry.Title) (*MatchResult, error)

// Match implements Matcher.
func (f MatcherFunc) Match(ctx context.Context, title *registry.Title) (*MatchResult, error) {
	return f(ctx, title)
}

// SourceCandidate is one source location found for a title.
type SourceCandidate struct {
	Kind      string
	Quality   string
	Locator   string
	Season    *int
	Episode   *int
	Alive     *bool
	Priority  *int
	CheckedAt *int64

	// NeedsDownload marks a source that must be copied into the library before it
	// can be played. Informational only: advanceSourced re-reads source.kind from SQLite,
	// so Kind == "pan" is authoritative there.
	NeedsDownload bool
}

// SourceRequest gives a SourceFinder everything the rules-based router would
// use: the title, the route decision and the synced favorited flag.
type SourceRequest struct {
	Title     *registry.Title
	Route     rules.RouteDecision
	Favorited bool

	// Unrestricted probes every configured channel, not just the route-allowed ones.
	// Only an explicit manual repair sets it (rk episode backfill): missing episodes
	// of a title already in the library, nothing downloaded, and a `prefer: [bt]`
	// rule must not turn a repair into "no source".
	Unrestricted bool

	// Year is the release year the match step resolved (0 = unknown). A source
	// lookup needs it: same-name CMS entries are only disambiguated by year, and
	// losing it once turned 黑暗荣耀 (2022, KR) into a 2024 mainland short drama.
	// Finders must use Year when set; Title.Year is the older channel.
	Year int
}

// SourceResult is one source lookup attempt. Sources may include dead entries:
// they are recorded for observability, but only an alive one lets the title
// move to Sourced.
type SourceResult struct {
	Sources []SourceCandidate `json:"sources,omitempty"`
	Detail  string            `json:"detail,omitempty"`

	// Skipped lists the channels the finder deliberately did not probe, with the
	// reason: it lets the engine report "no candidate" apart from "the policy
	// forbade every channel" — both look like Sources == [], but only one is
	// fixed by editing rules.yaml.
	Skipped []SourceSkip `json:"skipped,omitempty"`

	// TargetEpisodes: the finder's expected episode list for the season (TMDB,
	// before per-site caps). Backfill reports "target / have / missing" against it
	// instead of deriving its own list. Empty without a verified TMDB list (no
	// client/key, unannounced season); callers fall back to real candidates.
	TargetEpisodes []EpisodeRef `json:"target_episodes,omitempty"`
}

// SourceOutcome is what the source step did for one title: the finder's result,
// alive count, and kinds recorded as source rows — one implementation of "a finder
// candidate becomes a source row". advanceMatched uses it for Matched → Sourced;
// episode backfill uses it for an Available title that must not move.
type SourceOutcome struct {
	Result   *SourceResult       `json:"result,omitempty"`
	Alive    int                 `json:"alive"`
	Recorded []string            `json:"recorded,omitempty"`
	Route    rules.RouteDecision `json:"route"`
	// RouteNote explains a degraded route resolution (rules.yaml could not be
	// re-read mid-edit, so the previous snapshot was used).
	RouteNote string `json:"route_note,omitempty"`
}

// SourceSkip is one channel a finder did not probe and why (see the Skip* reasons).
type SourceSkip struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// SourceFinder probes the configured sources (cms / pan / bt). The engine adds
// only the state-machine rules around it: any alive source → Sourced, all dead
// → no_source queue entry.
type SourceFinder interface {
	FindSources(ctx context.Context, req SourceRequest) (*SourceResult, error)
}

// SourceFinderFunc adapts a function to SourceFinder.
type SourceFinderFunc func(ctx context.Context, req SourceRequest) (*SourceResult, error)

// FindSources implements SourceFinder.
func (f SourceFinderFunc) FindSources(ctx context.Context, req SourceRequest) (*SourceResult, error) {
	return f(ctx, req)
}

// MaterializationOutcome is the result of one "write the missing episode files"
// pass. It is returned by the Sourced → Materialized step and by
// Engine.MaterializeMissing, so the backfill command reports exactly the numbers
// the state machine acted on.
type MaterializationOutcome struct {
	Unregistered *EpisodeRef `json:"published_unregistered,omitempty"`
	Failed       *EpisodeRef `json:"failed_episode,omitempty"`
	// Pending is the episode list that was requested from the materializer (cms
	// source rows that have no artifact yet).
	Pending []EpisodeRef `json:"pending,omitempty"`
	// Existing is the episode list that already had an artifact and was therefore
	// not rewritten (mtime preserved).
	Existing []EpisodeRef `json:"existing,omitempty"`
	// Artifacts contains only confirmed registrations, including on partial failure.
	Artifacts []registry.Artifact `json:"artifacts,omitempty"`
	// Written counts rows this call inserted; Duplicate counts rows the store
	// already had (store.ErrExists, not a failure).
	Written   int `json:"written"`
	Duplicate int `json:"duplicate,omitempty"`
	// Remaining is the materializer's own batch report: episodes it did not reach
	// in this call.
	Remaining int `json:"remaining,omitempty"`
	// Refused lists episodes the materializer declined to write because the target
	// path was already occupied by a file it must not overwrite. They are not
	// failures of the source selection, and no artifact row or episode mark is
	// written for them.
	Refused []MaterializeRefusal `json:"refused,omitempty"`
	// Withdrawn lists episodes the persisted marker excluded from this call
	// Nothing was written for them; they are not failures and their
	// episode/title state is untouched.
	Withdrawn []EpisodeRef `json:"withdrawn,omitempty"`
	// Conflicts lists registered artifact rows whose path no longer exists (or
	// is unusable). They are neither silently rewritten with a new strm nor
	// counted as a landed file; the caller reports them in the Step detail so a
	// repair can be planned explicitly.
	Conflicts []MaterializeConflict `json:"conflicts,omitempty"`
	Detail    string                `json:"detail,omitempty"`
}

// MaterializeConflict is one registered artifact whose expected file is gone.
type MaterializeConflict struct {
	Episode EpisodeRef `json:"episode"`
	Path    string     `json:"path,omitempty"`
	Kind    string     `json:"kind,omitempty"`
	Reason  string     `json:"reason,omitempty"`
}

// MaterializeRefusal is one episode a materializer protected from being
// overwritten.
type MaterializeRefusal struct {
	Episode EpisodeRef `json:"episode"`
	Reason  string     `json:"reason"`
}

// EpisodeRef identifies one episode of a series. Season is 1 for every show
// materialized today but is carried explicitly so a later multi-season change
// does not touch the contract again. In a MaterializeRequest: Episodes = what to
// write now, Existing = what already has a file. Both are comparable (map keys).
type EpisodeRef struct {
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	Name    string `json:"name,omitempty"`
}

// String renders the episode as S01E01, which is both the strm file suffix and
// the form a log line needs.
func (r EpisodeRef) String() string {
	return fmt.Sprintf("S%02dE%02d", r.Season, r.Episode)
}

// MaterializeRequest is the input of one materialization attempt.
type MaterializeRequest struct {
	Register func(registry.Artifact) error
	Title    *registry.Title
	Sources  []registry.Source
	Route    rules.RouteDecision

	// Episodes is the exact list of episodes this call must write, in (season,
	// episode) order: per-episode source rows minus episodes that already have an
	// artifact. The materializer never guesses how many strm files a series owns —
	// an early version guessed "one" and shipped one file per show.
	Episodes []EpisodeRef

	// Existing lists the episodes that already have an artifact row. A
	// materializer must not rewrite those files: touching the mtime makes 飞牛
	// rescan the show for nothing.
	Existing []EpisodeRef

	// Exclusive asks the materializer to create files without ever replacing an
	// existing path (favorites-first catch-up): a file that is not ours — an old strm
	// without a registry row, an operator's copy, a dangling link — is reported, not
	// silently overwritten. The regular round keeps its write semantics.
	Exclusive bool

	// Withdrawn is the engine's snapshot of episodes excluded by a persisted
	// withdrawal marker. The materializer must not write them even if a source row
	// for them slipped into Sources; report them in MaterializeResult.Withdrawn.
	Withdrawn []EpisodeRef
	// StillWithdrawn re-reads the marker right before a file is published, closing
	// the window between the engine's snapshot and the write: a withdraw landing
	// during a slow L1 probe is seen here, not only by the guarded artifact INSERT.
	// nil means "not wired".
	StillWithdrawn func(season, episode int) (bool, error)
}

// MaterializeResult reports a materialization. A normal cms/bt run returns the
// artifact rows it wrote. Done=true lets a title advance when the materializer
// did work that produces no new artifact row; a pan source never takes this
// path (it is downloaded into a real file, see Downloader).
type MaterializeResult struct {
	Failed    *EpisodeRef         `json:"failed_episode,omitempty"`
	Artifacts []registry.Artifact `json:"artifacts,omitempty"`
	Done      bool                `json:"done,omitempty"`
	Detail    string              `json:"detail,omitempty"`
	// Remaining is how many of the requested episodes still have no file after
	// this call. A positive value keeps the title in Sourced so
	// the next round continues: a budget-limited batch must never look like a
	// finished season, or the missing episodes would wait for nothing.
	Remaining int `json:"remaining,omitempty"`
	// Refused lists episodes whose target path was occupied by a file the
	// materializer must not overwrite. Additive: existing
	// callers ignore it.
	Refused []MaterializeRefusal `json:"refused,omitempty"`
	// Withdrawn lists episodes the materializer skipped because a persisted
	// withdrawal marker covered them. No file was written for them.
	Withdrawn []EpisodeRef `json:"withdrawn,omitempty"`
}

// Materializer writes the chosen source into the media library (strm / mp4 /
// torrent) or records the link. The engine persists the returned artifact rows
// and owns the Sourced → Materialized transition.
type Materializer interface {
	Materialize(ctx context.Context, req MaterializeRequest) (*MaterializeResult, error)
}

// MaterializerFunc adapts a function to Materializer.
type MaterializerFunc func(ctx context.Context, req MaterializeRequest) (*MaterializeResult, error)

// Materialize implements Materializer.
func (f MaterializerFunc) Materialize(ctx context.Context, req MaterializeRequest) (*MaterializeResult, error) {
	return f(ctx, req)
}

// DownloadRequest identifies pan media to copy from a mount into the library.
type DownloadRequest struct {
	MountRoot       string
	MountPath       string
	MediaRoot       string
	Title           *registry.Title
	DeleteAfterCopy bool
}

// DownloadResult reports one pan download. Files are the real files that
// landed in the media library (kind=mp4), never strm rows.
type DownloadResult struct {
	Files    []registry.Artifact `json:"files,omitempty"`
	Bytes    int64               `json:"bytes,omitempty"`
	Deleted  int                 `json:"deleted,omitempty"`
	Warnings []string            `json:"warnings,omitempty"`
	// SourceFiles are the staging files this copy actually read (absolute mount
	// paths of the media entries). The staging audit uses them to show that a
	// staging directory is exactly this copy's: a downloader that does not report
	// them leaves the audit ineligible. Additive field.
	SourceFiles []string `json:"source_files,omitempty"`
	// Reused counts media files that already existed in the library with exactly
	// the same content (a retry after a failed registration). They are recognised,
	// never overwritten: a same-named file with different content fails the copy.
	Reused int `json:"reused,omitempty"`
}

// Downloader copies one pan source into the local media library. The concrete
// implementation is pan.Downloader; the engine only sees this interface so the
// state machine stays testable without a mount or a cloud account.
type Downloader interface {
	Download(ctx context.Context, req DownloadRequest) (*DownloadResult, error)
}

// DownloaderFunc adapts a function to Downloader.
type DownloaderFunc func(ctx context.Context, req DownloadRequest) (*DownloadResult, error)

// LandingPlanner is the strategy seam to the explicit-save planner (*download.Runner,
// reusing the full Plan pass's rules/save-intent/withdrawal/local-file gates but
// writing jobs for one tmdb_id only). It never executes a download: the engine must
// never call RunDue or any blocking operation through this seam. A nil planner keeps
// the legacy behaviour (BT channel_unsupported, pan synchronous downloader).
type LandingPlanner interface {
	PlanTitle(ctx context.Context, now time.Time, tmdbID int64) (download.PlanReport, error)
}

// PrepareRequest asks a landing adapter to make a share identity readable under the
// rclone mount ("QAS transfer + mount handoff"). It is only built after the routing
// permission was verified — twice: the step's decision and the pre-copy re-check.
// Route is carried for diagnostics, not as a second permission source.
type PrepareRequest struct {
	Title *registry.Title
	// TMDBID / Season bind the external staging to one landing object, so a share
	// that carries several works (or a retry in another season) cannot reuse or
	// clean another object's staging. Season 0 = unknown.
	TMDBID   int64
	Season   int
	ShareURL string
	Route    rules.RouteDecision
}

// PrepareResult reports where the transfer's files became readable, and the
// identity of the external task/mount that produced them. Task/SavePath are
// opaque to the engine; it only echoes them into details and later hands them
// back for cleanup.
type PrepareResult struct {
	// ShareURL is the share identity the transfer was started from. It is reported
	// in the step detail and handed back to cleanup; it is never rewritten into the
	// source row (the locator keeps the share identity).
	ShareURL string
	// MountPath is where the transfer's files are readable, and the copy source.
	MountPath string
	// TaskName / SavePath are the staging identity derived from the landing
	// object. They are opaque to the engine; it echoes them and hands them back for
	// the verified cleanup.
	TaskName string
	SavePath string
	// PriorMount reports that the staging was already readable, so this attempt
	// issued no external run (a retry after a failed registration).
	PriorMount bool
	// MediaFiles is how many readable media files proved the mount is ready.
	MediaFiles int
	Detail     string
}

// TransferPreparer turns a share identity into a readable mount path. The
// concrete implementation is the pan handoff; an engine without one can still
// copy pan locators that are already mount paths.
type TransferPreparer interface {
	Prepare(ctx context.Context, req PrepareRequest) (*PrepareResult, error)
}

// TransferPreparerFunc adapts a function to TransferPreparer.
type TransferPreparerFunc func(ctx context.Context, req PrepareRequest) (*PrepareResult, error)

// Prepare implements TransferPreparer.
func (f TransferPreparerFunc) Prepare(ctx context.Context, req PrepareRequest) (*PrepareResult, error) {
	return f(ctx, req)
}

// AuditStagingRequest describes the staging of one transfer whose library copy was
// just registered.
type AuditStagingRequest struct {
	Title *registry.Title
	// Identity of the staging (same values Prepare received).
	TMDBID   int64
	Season   int
	ShareURL string
	TaskName string
	SavePath string
	// MountPath is where the copy read from.
	MountPath string
	// RegisteredPaths are the staging files of this copy whose artifact rows are
	// now in the registry. The audit may only call a staging "this copy's" when its
	// complete media set is exactly these files.
	RegisteredPaths []string
}

// StagingAudit is the evidence an auditor reports about one staging. This build
// never deletes remote content: Retained is always true and the engine only reports
// it. Remote deletion needs two facts unobtainable atomically here (the exact remote
// object list at delete time, and no concurrent additions before a recursive delete),
// so it is deliberately not implemented.
type StagingAudit struct {
	// Retained reports that the staging was kept. It is true for every result in
	// this build, including when the local evidence is complete (Eligible).
	Retained bool
	// Eligible reports that the local evidence identifies the staging as exactly
	// this copy's media. It is reviewable evidence, not permission to delete.
	Eligible bool
	// Reason summarises why the staging is kept / what is missing.
	Reason string
	// Detail is the machine-readable evidence line (paths, media counts).
	Detail string
}

// StagingAuditor reports what is known about a transfer's staging after the
// artifact rows were written. It must not delete anything: this build keeps the
// staging (and the cloud copy) and reports the evidence for a future, safer
// cleanup contract.
type StagingAuditor interface {
	AuditStaging(ctx context.Context, req AuditStagingRequest) (StagingAudit, error)
}

// StagingAuditorFunc adapts a function to StagingAuditor.
type StagingAuditorFunc func(ctx context.Context, req AuditStagingRequest) (StagingAudit, error)

// AuditStaging implements StagingAuditor.
func (f StagingAuditorFunc) AuditStaging(ctx context.Context, req AuditStagingRequest) (StagingAudit, error) {
	return f(ctx, req)
}

// Download implements Downloader.
func (f DownloaderFunc) Download(ctx context.Context, req DownloadRequest) (*DownloadResult, error) {
	return f(ctx, req)
}

// Step is the observable result of one Advance. From and To are the same state
// for noop and blocked steps. Err is non-nil exactly when Action is blocked.
type Step struct {
	TMDBID int64          `json:"tmdb_id"`
	From   registry.State `json:"from"`
	To     registry.State `json:"to"`
	Action string         `json:"action"`
	Detail string         `json:"detail,omitempty"`
	Err    error          `json:"-"`
	// Skipped marks a blocked step that was a deliberate skip rather than a
	// failure: the matcher cache remembered a transient error from earlier in the
	// same round (ErrMatchSkipped). Additive field; existing consumers ignore it.
	Skipped bool `json:"skipped,omitempty"`
	// Reason is the machine-readable disposition of a blocked/skipped step:
	// ReasonPermission / ReasonQuality / ReasonNoCandidate / ReasonFailed /
	// ReasonRulesUnverified / ReasonQualityUnproven / ReasonExistingTask /
	// ReasonChannelUnsupported / ReasonTransferPending. Empty on moved steps/no-ops.
	Reason string `json:"reason,omitempty"`
	// DeliveryError reports that the transition committed but handing its event to
	// the delivery sink failed. The state change stands — never a rollback — but the
	// loss must be visible in the round's report. Additive; empty when delivery
	// succeeded or nothing was delivered.
	DeliveryError string `json:"delivery_error,omitempty"`
}

// String makes a Step readable in CLI output and tests.
func (s *Step) String() string {
	if s == nil {
		return "<nil step>"
	}
	if s.Err != nil {
		return fmt.Sprintf("%d %s→%s %s: %v", s.TMDBID, s.From, s.To, s.Action, s.Err)
	}
	if s.DeliveryError != "" {
		// The transition stands; only the hand-off to the sink was lost.
		return fmt.Sprintf("%d %s→%s %s: %s", s.TMDBID, s.From, s.To, s.Action, s.DeliveryError)
	}
	return fmt.Sprintf("%d %s→%s %s", s.TMDBID, s.From, s.To, s.Action)
}

// Engine wires the registry store, the rules engine and the capability
// callbacks into the lifecycle executor.
type Engine struct {
	store Store
	rules *rules.Engine

	matcher      Matcher
	sources      SourceFinder
	materializer Materializer
	downloader   Downloader
	landing      LandingPlanner
	preparer     TransferPreparer
	staging      StagingAuditor

	// events delivers every persisted transition to external subscribers. nil is
	// valid: events are still written by the store, nothing is delivered.
	events EventSink

	// logger receives one structured line per landed Step (minimal
	// observability). nil is valid and silent: tests and dependency-light uses
	// build engines without it.
	logger *rklog.Logger

	userStates UserStateStore
	artifacts  ArtifactStore
	sourceRows SourceStore

	// episodeTotal reports the total number of episodes of a series. When it
	// is nil, Finished can never be inferred automatically.
	episodeTotal func(ctx context.Context, title *registry.Title) (int, error)

	// dropAfterDays turns "has progress but has not been seen for N days" into
	// Dropped. 0 disables it: the shipped rules.yaml has no field for this yet,
	// so the engine must not invent a threshold.
	dropAfterDays int
	now           func() time.Time

	// advanceCursors rotates limited AdvanceAll passes through each state's rows.
	// Without it a budget smaller than the backlog always served the same head
	// rows and the tail was never visited. Keyed by state; an
	// absent key means this Engine has not selected that state yet.
	advanceCursors map[registry.State]advanceCursor
	// advanceRoundSeed is the number of closed auto rounds read on the first
	// AdvanceAll. A fresh process (every `rk auto` invocation builds a new
	// Engine) starts its first pass at a rotating offset instead of always at the
	// head, so repeated one-shot runs also reach the tail.
	advanceRoundSeed int
	advanceSeedRead  bool
}

// Option configures an Engine.
type Option func(*Engine)

// WithMatcher installs the Discovered → Matched callback.
func WithMatcher(m Matcher) Option { return func(e *Engine) { e.matcher = m } }

// WithSourceFinder installs the Matched → Sourced callback.
func WithSourceFinder(f SourceFinder) Option { return func(e *Engine) { e.sources = f } }

// WithMaterializer installs the Sourced → Materialized callback.
func WithMaterializer(m Materializer) Option { return func(e *Engine) { e.materializer = m } }

// WithTransferPreparer installs the share → mount handoff used when the selected
// pan locator is a share link rather than a mount path.
func WithTransferPreparer(p TransferPreparer) Option { return func(e *Engine) { e.preparer = p } }

// WithStagingAuditor installs the post-registration audit of a transfer's staging
// copy. It is only called after every artifact row was written, and it never
// deletes anything: this build reports the staging as retained.
func WithStagingAuditor(a StagingAuditor) Option { return func(e *Engine) { e.staging = a } }

// WithDownloader installs the callback used when the selected source is a pan
// link: instead of writing a strm, the engine downloads the show into the
// media library and records the resulting files (kind=mp4).
func WithDownloader(d Downloader) Option { return func(e *Engine) { e.downloader = d } }

// WithLandingPlanner installs the explicit-save planning strategy. It is
// optional: without it the BT branch stays channel_unsupported and
// Available/Watching keep their existing user-state decisions.
func WithLandingPlanner(p LandingPlanner) Option { return func(e *Engine) { e.landing = p } }

// WithEventSink installs the delivery side of the event stream.
//
// The engine never writes events itself — store.TransitionTitle does that in the
// state transaction — so the sink only receives already-persisted transitions
// through EmitDelivered. That is what keeps one move from becoming two rows.
func WithEventSink(sink EventSink) Option {
	return func(e *Engine) {
		if sink != nil {
			e.events = sink
		}
	}
}

// WithUserStates installs the user_state reader/writer. It is required for
// Available → Watching and for a conservative prune (a title without synced
// user state is never pruned).
func WithUserStates(s UserStateStore) Option { return func(e *Engine) { e.userStates = s } }

// WithArtifacts installs the artifact reader used by prune and by the
// Watching → Stale decision.
func WithArtifacts(s ArtifactStore) Option { return func(e *Engine) { e.artifacts = s } }

// WithSourceRows installs the title-wide source reader used by
// Sourced → Materialized. store.Store only lists sources per episode, and a
// series title routinely has no episode number at this point.
func WithSourceRows(s SourceStore) Option { return func(e *Engine) { e.sourceRows = s } }

// WithEpisodeTotal installs the total-episode lookup that lets a fully watched
// series move to Finished.
func WithEpisodeTotal(fn func(ctx context.Context, title *registry.Title) (int, error)) Option {
	return func(e *Engine) { e.episodeTotal = fn }
}

// WithDropAfterDays enables Watching → Dropped after N days without a new
// last_seen timestamp. The default 0 means disabled.
func WithDropAfterDays(days int) Option {
	return func(e *Engine) {
		if days > 0 {
			e.dropAfterDays = days
		}
	}
}

// WithClock injects the clock used by the Dropped decision.
func WithClock(now func() time.Time) Option {
	return func(e *Engine) {
		if now != nil {
			e.now = now
		}
	}
}

// WithLogger installs the structured logger that receives one line per landed
// Step. A nil logger keeps the engine silent (the default).
func WithLogger(l *rklog.Logger) Option {
	return func(e *Engine) {
		e.logger = l
	}
}

// New builds an Engine. st and re may be nil for dependency-light uses such as
// library sync without token; every action that needs a missing dependency
// returns a blocked Step instead of panicking.
func New(st Store, re *rules.Engine, opts ...Option) *Engine {
	e := &Engine{store: st, rules: re, now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if re != nil && st != nil {
		// rules.ShouldPrune's `state:` condition has no context parameter, so
		// the lookup closes over the store. It is a read-only call.
		re.SetStateLookup(func(tmdbID int64) (registry.State, bool) {
			title, err := st.GetTitle(context.Background(), tmdbID)
			if err != nil {
				return "", false
			}
			return title.State, true
		})
	}
	return e
}

// Advance pushes one title forward by exactly one step and writes one structured
// log line for the landed Step (when a logger is installed). The returned error is
// the same value as Step.Err — blocked actions return both — so a caller that only
// looks at err still sees the failure. Parked outcomes (a match that went to
// decision_queue) return a Step with Err == nil and a nil error.
func (e *Engine) Advance(ctx context.Context, tmdbID int64) (*Step, error) {
	step, err := e.advance(ctx, tmdbID)
	if step != nil {
		e.logStep(ctx, step)
	}
	return step, err
}

// advance is the step machinery behind Advance; it never logs.
func (e *Engine) advance(ctx context.Context, tmdbID int64) (*Step, error) {
	if e == nil || e.store == nil {
		return blockedStep(tmdbID, "", ActionNoop, "advance", ErrNoStore), ErrNoStore
	}
	if err := ctx.Err(); err != nil {
		step := blockedStep(tmdbID, "", ActionNoop, "advance", err)
		return step, err
	}

	title, err := e.store.GetTitle(ctx, tmdbID)
	if err != nil {
		step := blockedStep(tmdbID, "", ActionNoop, "load title", fmt.Errorf("advance title %d: %w", tmdbID, err))
		return step, step.Err
	}

	var step *Step
	switch title.State {
	case registry.StateDiscovered:
		step = e.advanceDiscovered(ctx, title)
	case registry.StateMatched:
		step = e.advanceMatched(ctx, title)
	case registry.StateSourced:
		step = e.advanceSourced(ctx, title)
	case registry.StateMaterialized:
		step = e.advanceMaterialized(ctx, title)
	case registry.StateAvailable:
		step = e.advanceAvailable(ctx, title)
	case registry.StateWatching:
		step = e.advanceWatching(ctx, title)
	case registry.StateStale:
		step = e.advanceStale(ctx, title)
	case registry.StateFinished, registry.StateDropped, registry.StatePruned:
		step = &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Detail: "terminal state; nothing to advance",
		}
	case registry.StateFailed:
		step = &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Detail: "Failed is a side branch; retry needs an explicit target state",
		}
	default:
		step = blockedStep(title.TMDBID, title.State, ActionNoop, "unknown state",
			fmt.Errorf("advance title %d: unknown state %q", title.TMDBID, title.State))
	}
	return step, step.Err
}

// logStep writes one structured line per landed Step: title, from→to, action,
// and the machine-readable reason when nothing moved. Warn: blocked, skipped,
// delivery-loss. Info: ordinary moves and watch/prune no-ops that left the title
// in Available/Watching/Stale (they answer "why is this title still here" and
// carry no Reason). Debug: quiet no-ops (terminal states, Failed side branch,
// matcher rekey, staying Sourced, counted Reason no-ops). Detail strings pass
// through Redact (an error detail can carry a signed upstream URL); round/pass
// ids come off the context so a round is reconstructable from the log alone.
func (e *Engine) logStep(ctx context.Context, step *Step) {
	if e.logger == nil || step == nil {
		return
	}
	level := rklog.LevelInfo
	switch {
	case step.Err != nil || step.Action == ActionBlocked || step.Skipped || step.DeliveryError != "":
		level = rklog.LevelWarn
	case step.Action == ActionNoop:
		if step.Reason == "" && isWatchOrPruneState(step.From) {
			level = rklog.LevelInfo
		} else {
			level = rklog.LevelDebug
		}
	}
	if !e.logger.Enabled(level) {
		return
	}
	fields := map[string]any{
		"tmdb_id": step.TMDBID,
		"from":    step.From.String(),
		"to":      step.To.String(),
		"action":  step.Action,
	}
	if round := rklog.RoundFrom(ctx); round != "" {
		fields["round"] = round
	}
	if pass, ok := rklog.PassFrom(ctx); ok {
		fields["pass"] = pass
	}
	if step.Reason != "" {
		fields["reason"] = step.Reason
	}
	if step.Skipped {
		fields["skipped"] = true
	}
	if step.Detail != "" {
		fields["detail"] = rklog.Redact(step.Detail)
	}
	if step.DeliveryError != "" {
		fields["delivery_error"] = rklog.Redact(step.DeliveryError)
	}
	if step.Err != nil {
		fields["error"] = rklog.Redact(step.Err.Error())
	}
	e.logger.Log(level, "lifecycle.step", fields)
}

// isWatchOrPruneState reports whether a no-op from this state is a watch/prune
// decision: the engine read synced user state and lifecycle rules and decided to
// leave the title in Available/Watching/Stale. Those no-ops have no Reason and
// their absence is the diagnosis, so info keeps them; every other no-op (terminal,
// Failed side branch, rekey, staying Sourced) is background debug.
func isWatchOrPruneState(from registry.State) bool {
	switch from {
	case registry.StateAvailable, registry.StateWatching, registry.StateStale:
		return true
	default:
		return false
	}
}

// advanceDiscovered calls the matcher. A queued match is a normal outcome and
// must not be reported as an error.
func (e *Engine) advanceDiscovered(ctx context.Context, title *registry.Title) *Step {
	if e.matcher == nil {
		return blockedStep(title.TMDBID, title.State, ActionMatch, "match", ErrNoMatcher)
	}

	result, err := e.matcher.Match(ctx, title)
	if err != nil {
		step := blockedStep(title.TMDBID, title.State, ActionMatch, "match",
			fmt.Errorf("match title %d: %w", title.TMDBID, err))
		if errors.Is(err, ErrMatchSkipped) {
			step.Skipped = true
			step.Detail = "match skipped (cached transient failure in this round)"
		}
		return step
	}
	if result == nil {
		return blockedStep(title.TMDBID, title.State, ActionMatch, "match", ErrNoMatchResult)
	}

	if result.Queued || result.TMDBID <= 0 {
		if !result.Queued {
			return blockedStep(title.TMDBID, title.State, ActionMatch, "match",
				fmt.Errorf("%w: tmdb_id=%d", ErrNoMatchResult, result.TMDBID))
		}
		queueID := result.QueueID
		if queueID == 0 {
			kind := strings.TrimSpace(result.Kind)
			if kind == "" {
				kind = KindMatchAmbiguous
			}
			payload := map[string]any{
				"tmdb_id":     title.TMDBID,
				"name":        titleName(title),
				"media_type":  title.MediaType,
				"reason":      "match did not resolve a TMDB id",
				"engine_note": result.Detail,
			}
			id, pushErr := e.store.PushDecision(ctx, kind, payload)
			if pushErr != nil {
				return blockedStep(title.TMDBID, title.State, ActionMatch, "match",
					fmt.Errorf("enqueue %s decision for title %d: %w", kind, title.TMDBID, pushErr))
			}
			queueID = id
		}
		// Staying in Discovered is the correct outcome, not a failure.
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionMatch,
			Detail: fmt.Sprintf("queued (decision_queue #%d); staying in Discovered", queueID),
		}
	}

	// Always re-read the canonical row: the matcher may have performed the
	// transition itself (internal/match does), and the in-memory title is then
	// stale. Calling TransitionTitle on an already-Matched row would be an
	// attempted illegal edge.
	canonical, err := e.store.GetTitle(ctx, result.TMDBID)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionMatch, "match",
			fmt.Errorf("match resolved title %d to %d, but that row cannot be loaded: %w",
				title.TMDBID, result.TMDBID, err))
	}

	detail := firstNonEmpty(result.Detail, "TMDB id resolved")
	if result.TMDBID != title.TMDBID {
		// internal/match rekeys the temporary negative row onto the resolved TMDB
		// id in place (match.RekeyTitle), so there is exactly one canonical row by
		// the time this step runs; this detail records that, rather than the old
		// "no rekey support" wording which had been false since 7a12cf2.
		detail = fmt.Sprintf("%s; resolved to tmdb %d (temporary row %d was rekeyed in place)",
			detail, result.TMDBID, title.TMDBID)
	}

	switch canonical.State {
	case registry.StateDiscovered:
		return e.transition(ctx, canonical, registry.StateMatched, ActionMatch, detail)
	case registry.StateMatched:
		// The matcher already wrote the transition (and its event). Report the
		// success without issuing a second one. Delivery only happens when the
		// matcher transitioned during this call: a title that was matched by an
		// earlier round must not deliver title.matched twice.
		var deliveryErr error
		if result.Transitioned {
			deliveryErr = e.deliver(ctx, 0, canonical.TMDBID, registry.StateDiscovered, registry.StateMatched)
		}
		step := &Step{
			TMDBID: canonical.TMDBID, From: title.State, To: registry.StateMatched,
			Action: ActionMatch,
			Detail: firstNonEmpty(detail, "matcher already advanced the title"),
		}
		if deliveryErr != nil {
			step.DeliveryError = fmt.Sprintf("event delivery failed (transition committed): %v", deliveryErr)
		}
		return step
	default:
		// The matcher resolved a temporary (negative) row to a title that has
		// already moved on. The matcher rekeys the temporary row in place
		// (match.RekeyTitle), so nothing is left to write here: this is a no-op,
		// not a failure of this round, and must not be reported as one.
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop,
			Detail: fmt.Sprintf("resolved to tmdb %d, which is already %s; the temporary row was rekeyed and nothing is left to advance",
				canonical.TMDBID, canonical.State),
		}
	}
}

// advanceMatched probes the three source kinds. Any alive source wins; all dead
// is recorded as no_source and leaves the title in Matched.
func (e *Engine) advanceMatched(ctx context.Context, title *registry.Title) *Step {
	if e.sources == nil {
		return blockedStep(title.TMDBID, title.State, ActionSource, "source", ErrNoSourceFinder)
	}

	outcome, err := e.RefreshSources(ctx, title)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionSource, "source", err)
	}

	if outcome.Alive == 0 {
		reason := noCandidateReason(outcome.Result, outcome.Route)
		payload := map[string]any{
			"tmdb_id": title.TMDBID,
			"name":    titleName(title),
			"year":    titleYear(title),
			"tried":   outcome.Recorded,
			"detail":  outcome.Result.Detail,
			"reason":  reason,
			"route":   outcome.Route,
		}
		if len(outcome.Result.Skipped) > 0 {
			// The queue payload says which channels were not even tried: a no_source
			// row caused by a policy refusal must not look like "the sites have
			// nothing", or the human fixes the wrong thing.
			payload["skipped"] = outcome.Result.Skipped
		}
		if _, pushErr := e.store.PushDecision(ctx, KindNoSource, payload); pushErr != nil {
			return blockedStep(title.TMDBID, title.State, ActionSource, "source",
				fmt.Errorf("enqueue no_source decision for title %d: %w", title.TMDBID, pushErr))
		}
		// The sentinel error stays in the chain (single %w), so a caller can tell a
		// policy refusal from an empty candidate set with errors.Is while still
		// seeing which channels were skipped.
		err := fmt.Errorf("title %d: %w (tried %s)", title.TMDBID, errForReason(reason), kindsOrNone(outcome.Recorded))
		if skipped := skippedSummary(outcome.Result.Skipped); skipped != "" {
			err = fmt.Errorf("%w; %s", err, skipped)
		}
		err = fmt.Errorf("%w; route: %s", err, routeSummary(outcome.Route))
		if outcome.RouteNote != "" {
			err = fmt.Errorf("%w; %s", err, outcome.RouteNote)
		}
		return blockedWith(title.TMDBID, title.State, ActionSource, reason, err)
	}

	detail := fmt.Sprintf("sources alive=%d kinds=%s route=%s",
		outcome.Alive, strings.Join(outcome.Recorded, ","), routeSummary(outcome.Route))
	if outcome.RouteNote != "" {
		detail += "; " + outcome.RouteNote
	}
	return e.transition(ctx, title, registry.StateSourced, ActionSource, detail)
}

// noCandidateReason maps the finder's per-channel skips to the disposition the
// round reports. Permission wins because it is the one the operator can act on
// (a title whose only source is a forbidden download channel does have a candidate).
// When the decision is degraded (rules could not be re-read), the skipped landing
// channel is reported as rules_unverified: the fix is the file, not download.auto.
func noCandidateReason(result *SourceResult, decision rules.RouteDecision) string {
	if result == nil {
		return ReasonNoCandidate
	}
	permission, unsupported := false, false
	for _, skip := range result.Skipped {
		switch skip.Reason {
		case SkipPermission:
			permission = true
		case SkipUnsupported:
			unsupported = true
		}
	}
	switch {
	case permission && decision.Denial == rules.DenialUnverified:
		return ReasonRulesUnverified
	case permission:
		return ReasonPermission
	case unsupported:
		return ReasonChannelUnsupported
	default:
		return ReasonNoCandidate
	}
}

// errForReason is the sentinel error that matches a disposition, so both the
// report and `errors.Is` callers can tell the five outcomes apart.
func errForReason(reason string) error {
	switch reason {
	case ReasonPermission:
		return ErrDownloadNotPermitted
	case ReasonRulesUnverified:
		return ErrRulesUnverified
	case ReasonQuality:
		return ErrQualityBelowFloor
	case ReasonQualityUnproven:
		return ErrQualityUnknown
	case ReasonTransferPending:
		return ErrTransferPending
	case ReasonChannelUnsupported:
		return ErrNoMaterializer
	default:
		return ErrNoSource
	}
}

// skippedSummary renders the "not even tried" channels for a human reader.
func skippedSummary(skips []SourceSkip) string {
	if len(skips) == 0 {
		return ""
	}
	parts := make([]string, 0, len(skips))
	for _, skip := range skips {
		part := skip.Kind + "=" + skip.Reason
		if skip.Detail != "" {
			part += "(" + skip.Detail + ")"
		}
		parts = append(parts, part)
	}
	return "skipped " + strings.Join(parts, ",")
}

// routeSummary renders the policy a step acted on: which rule matched, whether a
// download was permitted, and the quality floor. One line, machine-greppable.
func routeSummary(decision rules.RouteDecision) string {
	parts := []string{fmt.Sprintf("rule=%d", decision.RuleIndex), "action=" + decision.Action}
	if decision.Download {
		parts = append(parts, "download="+strings.Join(decision.DownloadKinds, "+"))
	} else {
		parts = append(parts, "stream-only")
		if decision.Denial != "" {
			parts = append(parts, "denied="+decision.Denial)
		}
	}
	if decision.MinQuality != "" {
		parts = append(parts, "min_quality="+decision.MinQuality)
	}
	return strings.Join(parts, " ")
}

// RefreshSources runs the source step without the state transition: it asks the
// configured SourceFinder and records every candidate as a source row.
// advanceMatched uses it for Matched → Sourced; episode backfill uses it on a title
// already Available/Watching, where Sourced is neither a legal edge of
// registry.ValidTransition nor desirable. Both share one implementation of "which
// episodes should this show have, and which site serves each" — in the finder,
// never in this package.
func (e *Engine) RefreshSources(ctx context.Context, title *registry.Title) (*SourceOutcome, error) {
	return e.refreshSources(ctx, title, false)
}

// RefreshSourcesManual is RefreshSources for an explicit manual repair
// (`rk episode backfill`): the route decision is still resolved and reported, but
// the finder probes every configured channel. The repair writes strm files from
// existing source rows; it never downloads, so download permission does not apply.
func (e *Engine) RefreshSourcesManual(ctx context.Context, title *registry.Title) (*SourceOutcome, error) {
	return e.refreshSources(ctx, title, true)
}

// refreshSources is the one implementation of the source step; manual only
// changes whether the finder is policy-bound.
func (e *Engine) refreshSources(ctx context.Context, title *registry.Title, manual bool) (*SourceOutcome, error) {
	if e == nil || e.store == nil {
		return nil, ErrNoStore
	}
	if e.sources == nil {
		return nil, ErrNoSourceFinder
	}

	route, routeNote, err := e.routeDecision(ctx, title)
	if err != nil {
		return nil, err
	}

	result, err := e.sources.FindSources(ctx, SourceRequest{
		Title:        title,
		Route:        route.Decision,
		Favorited:    route.Favorited,
		Year:         titleYear(title),
		Unrestricted: manual,
	})
	if err != nil {
		return nil, fmt.Errorf("find sources for title %d: %w: %w", title.TMDBID, ErrSourceLookup, err)
	}
	if result == nil {
		result = &SourceResult{}
	}

	outcome := &SourceOutcome{
		Result: result, Recorded: make([]string, 0, len(result.Sources)),
		Route: route.Decision, RouteNote: routeNote,
	}
	for _, candidate := range result.Sources {
		kind := strings.TrimSpace(candidate.Kind)
		if kind == "" {
			continue
		}
		src := &registry.Source{
			TMDBID:    int64Ptr(title.TMDBID),
			Season:    candidate.Season,
			Episode:   candidate.Episode,
			Kind:      stringPtr(kind),
			Quality:   stringPtr(candidate.Quality),
			Locator:   stringPtr(candidate.Locator),
			Alive:     candidate.Alive,
			Priority:  candidate.Priority,
			CheckedAt: candidate.CheckedAt,
		}
		if src.Alive == nil {
			src.Alive = boolPtr(true) // "not probed" must not mean "dead".
		}
		if *src.Alive {
			outcome.Alive++
		}
		if _, upsertErr := e.store.UpsertSource(ctx, src); upsertErr != nil {
			return nil, fmt.Errorf("record %s source for title %d: %w", kind, title.TMDBID, upsertErr)
		}
		outcome.Recorded = append(outcome.Recorded, kind)
	}
	return outcome, nil
}

// aliveSourceRows returns the title's usable source rows in priority order (the
// store orders them, so the first row is the materialization winner). Alive is
// NULL for sources that were recorded but never probed; that is "unknown", not
// "dead".
func (e *Engine) aliveSourceRows(ctx context.Context, title *registry.Title) ([]registry.Source, error) {
	sources, err := e.sourceRows.ListSourcesByTitle(ctx, title.TMDBID)
	if err != nil {
		return nil, fmt.Errorf("load sources for title %d: %w", title.TMDBID, err)
	}
	alive := make([]registry.Source, 0, len(sources))
	for _, source := range sources {
		if source.Alive == nil || *source.Alive {
			alive = append(alive, source)
		}
	}
	return alive, nil
}

// advanceSourced materializes the already recorded source rows, acting on the
// current routing decision and nothing else: only rows decision.Allows accepts are
// handed to the materializer / downloader; a title with no allowed row blocks with a
// disposition saying why (permission / quality / no_candidate). The same decision was
// used when candidates were acquired, so a disallowed row is policy, not mystery.
func (e *Engine) advanceSourced(ctx context.Context, title *registry.Title) *Step {
	if e.materializer == nil && e.downloader == nil && e.landing == nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", ErrNoMaterializer)
	}
	if e.sourceRows == nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", ErrNoSourceStore)
	}

	aliveSources, err := e.aliveSourceRows(ctx, title)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", err)
	}
	if len(aliveSources) == 0 {
		return blockedWith(title.TMDBID, title.State, ActionMaterialize, ReasonNoCandidate,
			fmt.Errorf("title %d: state is Sourced but it has no alive source rows: %w",
				title.TMDBID, ErrNoSource))
	}

	// Resolve the policy from disk now, not at process start: the side effects
	// below are a CMS query, a library write and possibly a real download.
	resolution, note, err := e.routeDecision(ctx, title)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", err)
	}
	usable, reason, why := selectSourcedRows(aliveSources, resolution.Decision)
	if reason != "" {
		if note != "" {
			why += "; " + note
		}
		return blockedWith(title.TMDBID, title.State, ActionMaterialize, reason,
			fmt.Errorf("title %d: %w: %s", title.TMDBID, errForReason(reason), why))
	}

	// a withdrawal marker is checked before the first side effect
	// (site detail, L1 probe, torrent/copy). The marker covers the work (title
	// scope) or one exact episode (episode scope); a coordinate-less landing row
	// with episode markers present is refused rather than guessed.
	withdrawals, err := e.loadWithdrawals(ctx, title.TMDBID)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", err)
	}
	routeFiltered := len(aliveSources) - len(usable)
	var blockedRows []registry.Source
	if withdrawals.activeFor(title.TMDBID) {
		var ambiguous bool
		usable, blockedRows, ambiguous = filterWithdrawnSources(withdrawals, title.TMDBID, usable)
		if len(usable) == 0 {
			detail := fmt.Sprintf("withdrawal covers %d source rows%s, skipping writes and downloads. Use rk library restore --apply to restore",
				len(blockedRows), withdrawnScopeText(withdrawals, title.TMDBID))
			if ambiguous {
				detail += ". Some source rows lack episode IDs and may be withdrawn, blocking automatic writes"
			}
			return &Step{
				TMDBID: title.TMDBID, From: title.State, To: title.State,
				Action: ActionMaterialize, Reason: ReasonWithdrawn,
				Detail: detail,
			}
		}
	}

	if rules.IsDownloadKind(sourceKind(usable[0])) {
		// With a planner installed, BT is a planning decision rather than a
		// synchronous download. The planner re-reads permissions, save intents,
		// withdrawals/exclusions and local files for this title only; lifecycle
		// never waits for qBittorrent and never calls the executor.
		if sourceKind(usable[0]) == rules.SourceKindBT && e.landing != nil {
			return e.advanceBTWithPlanner(ctx, title, usable, resolution.Decision)
		}
		if withdrawals.activeFor(title.TMDBID) {
			if step := e.checkLandingWithdrawal(ctx, title, usable[0]); step != nil {
				return step
			}
		}
		if step := e.existingTaskStep(ctx, title, usable[0], resolution.Decision); step != nil {
			return step
		}
		return e.downloadSourced(ctx, title, usable[0], resolution.Decision, note)
	}
	if e.materializer == nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", ErrNoMaterializer)
	}

	// the materializer needs to know which episodes to write and
	// which ones already have a file. Without this the old contract was "one file
	// for the whole show", which is how 39 production titles ended up with 39
	// S01E01 strm files.
	pendingEpisodes, existingEpisodes, withdrawnEpisodes, conflicts, scopeErr := e.materializeScope(ctx, title, usable)
	if scopeErr != nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", scopeErr)
	}
	if len(pendingEpisodes) == 0 && len(repairBlockingConflicts(conflicts)) > 0 {
		return blockedWith(title.TMDBID, title.State, ActionMaterialize, ReasonFailed,
			fmt.Errorf("title %d: registered local artifact is missing; refusing to write a duplicate strm over it: %s",
				title.TMDBID, conflictSummary(repairBlockingConflicts(conflicts))))
	}
	if len(pendingEpisodes) == 0 && len(withdrawnEpisodes) > 0 {
		// Every candidate coordinate is covered by a withdrawal marker.
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionMaterialize, Reason: ReasonWithdrawn,
			Detail: fmt.Sprintf("skipped writing %d withdrawn episodes. Use rk library restore --apply to restore", len(withdrawnEpisodes)),
		}
	}

	scope := MaterializationOutcome{
		Pending: pendingEpisodes, Existing: existingEpisodes, Withdrawn: withdrawnEpisodes, Conflicts: conflicts,
	}
	outcome, err := e.materializeSourced(ctx, title, usable, scope, resolution.Decision, false)
	if err != nil {
		if outcome != nil {
			err = fmt.Errorf("registered %d episodes, %w", len(outcome.Artifacts), err)
		}
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "materialize", err)
	}
	if outcome.Written == 0 && len(outcome.Withdrawn) > 0 {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionMaterialize, Reason: ReasonWithdrawn,
			Detail: fmt.Sprintf("skipped writing %d withdrawn episodes. Use rk library restore --apply to restore", len(outcome.Withdrawn)),
		}
	}
	detail := fmt.Sprintf("artifacts written=%d existing=%d route=%s %s",
		outcome.Written, outcome.Duplicate, routeSummary(resolution.Decision), outcome.Detail)
	if summary := conflictSummary(conflicts); summary != "" {
		detail += "; " + summary
	}
	if len(blockedRows) > 0 {
		detail = joinNotes(detail, fmt.Sprintf("%d source row(s) withdrawn", len(blockedRows)))
	}
	if routeFiltered > 0 {
		detail += fmt.Sprintf("; %d source row(s) filtered by the routing decision", routeFiltered)
	}
	if note != "" {
		detail += "; " + note
	}

	// A materializer that capped this batch reports the episodes it did not reach.
	// Reporting Materialized would mark the season done while half has no file, and
	// nothing returns a Materialized title to the source step — stay in Sourced and
	// let the next round write the rest. Just-written files stay written; the next
	// call only sees episodes still without an artifact row.
	if pending := outcome.Remaining + len(outcome.Refused); pending > 0 {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionMaterialize,
			Detail: fmt.Sprintf("%s; %d episode(s) still pending, the next round continues (title stays Sourced)",
				detail, pending),
		}
	}

	return e.transition(ctx, title, registry.StateMaterialized, ActionMaterialize, detail)
}

// advanceBTWithPlanner is the BT branch when an explicit-save planner is wired.
// The planner owns the authorization: it re-reads the routing rule, active save
// intent, withdrawals/exclusions, existing jobs and local files for this title.
// Lifecycle only interprets the report. A created job is a same-state outcome — a
// queued torrent is not a materialized episode; the title moves only when local
// files are registered and present on disk.
func (e *Engine) advanceBTWithPlanner(ctx context.Context, title *registry.Title, sources []registry.Source, decision rules.RouteDecision) *Step {
	report, err := e.landing.PlanTitle(ctx, e.now(), title.TMDBID)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "plan bt landing",
			fmt.Errorf("plan bt landing for title %d: %w", title.TMDBID, err))
	}
	queued, waiting := len(report.Created), len(report.Waiting)
	detail := fmt.Sprintf("download queued=%d waiting=%d", queued, waiting)
	if len(report.Errors) > 0 {
		return blockedWith(title.TMDBID, title.State, ActionMaterialize, ReasonFailed,
			fmt.Errorf("title %d: %s; save plan errors: %s", title.TMDBID, detail, strings.Join(report.Errors, "; ")))
	}
	if queued > 0 || waiting > 0 {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Reason: ReasonDownloadQueued,
			Detail: detail + "; staying " + title.State.String() + " while the download job is active",
		}
	}
	if landingReportHasActiveJob(report) {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Reason: ReasonExistingTask,
			Detail: detail + "; an active download job already covers this title; staying Sourced",
		}
	}
	complete, why := e.btLandingComplete(ctx, title, sources)
	if complete {
		return e.transition(ctx, title, registry.StateMaterialized, ActionMaterialize,
			"BT episodes all landed as registered local files; "+why)
	}
	if report.Considered == 0 {
		// The planner saw no explicit save intent for this title. The old answer
		// stays: BT is a landing channel this build cannot run unattended.
		return e.downloadSourced(ctx, title, sources[0], decision, "")
	}
	return &Step{
		TMDBID: title.TMDBID, From: title.State, To: title.State,
		Action: ActionNoop,
		Detail: joinNotes(detail, why, "no new download job; staying Sourced"),
	}
}

// landingReportHasActiveJob reports that the planner found a job already
// covering this title. Both shapes matter: a skip recorded during planning and
// a waiting job with a JobID (e.g. a capacity wait) are already-owned work, and
// a second round must not create a duplicate or report Materialized.
func landingReportHasActiveJob(report download.PlanReport) bool {
	for _, skip := range report.Skipped {
		if skip.Reason == "active_job" || skip.Reason == "repair_grace" {
			return true
		}
	}
	for _, wait := range report.Waiting {
		if wait.JobID > 0 {
			return true
		}
	}
	return false
}

// btLandingComplete proves the forward edge Sourced → Materialized for BT: every
// expected episode coordinate must have a registered, non-strm artifact whose
// exact path is a real local file. A source row with NULL coordinates maps to
// S01E01, the same default mapping materializeScope uses.
func (e *Engine) btLandingComplete(ctx context.Context, title *registry.Title, sources []registry.Source) (bool, string) {
	expected := make([]EpisodeRef, 0, len(sources))
	seen := make(map[EpisodeRef]struct{}, len(sources))
	for _, source := range sources {
		ref := sourceEpisode(source)
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		expected = append(expected, ref)
	}
	if len(expected) == 0 {
		return false, "no BT episode coordinates in the source rows"
	}
	if e.artifacts == nil {
		return false, "no artifact store to prove the local files"
	}
	rows, err := e.artifacts.ListArtifactsByTitle(ctx, title.TMDBID)
	if err != nil {
		return false, fmt.Sprintf("artifact lookup failed: %v", err)
	}
	missing := make([]string, 0)
	for _, ref := range expected {
		found := false
		for _, row := range rows {
			candidate, ok := artifactEpisode(row)
			if !ok || candidate != ref || row.Path == nil || strings.TrimSpace(*row.Path) == "" {
				continue
			}
			kind := ""
			if row.Kind != nil {
				kind = strings.ToLower(strings.TrimSpace(*row.Kind))
			}
			if kind == "" || kind == "strm" {
				continue // a strm is a stream pointer, not a landed local copy
			}
			info, statErr := os.Lstat(*row.Path)
			if statErr == nil && info.Mode().IsRegular() {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, ref.String())
		}
	}
	if len(missing) > 0 {
		return false, "BT episodes without a registered local file: " + strings.Join(missing, ",")
	}
	return true, fmt.Sprintf("all %d expected episode(s) have a registered local file", len(expected))
}

// savePlanDecision runs the explicit-save planner after the user state has been
// read but before Available/Watching decide a transition. A queued job returns a
// same-state Step and short-circuits the move. The second return value is a
// diagnostic note appended to whatever state decision the caller still makes: a
// planning error never changes that decision, but is never swallowed.
func (e *Engine) savePlanDecision(ctx context.Context, title *registry.Title) (*Step, string) {
	if e == nil || e.landing == nil {
		return nil, ""
	}
	report, err := e.landing.PlanTitle(ctx, e.now(), title.TMDBID)
	if err != nil {
		return nil, fmt.Sprintf("save plan error: %v", err)
	}
	detail := fmt.Sprintf("download queued=%d waiting=%d", len(report.Created), len(report.Waiting))
	if len(report.Errors) > 0 {
		return nil, joinNotes(detail, "save plan errors: "+strings.Join(report.Errors, "; "))
	}
	if len(report.Created) == 0 && len(report.Waiting) == 0 {
		return nil, ""
	}
	return &Step{
		TMDBID: title.TMDBID, From: title.State, To: title.State,
		Action: ActionNoop, Reason: ReasonDownloadQueued,
		Detail: detail + "; staying " + title.State.String() + " (a queued job does not advance the state)",
	}, ""
}

// withSavePlanNote appends the planner's diagnostic note to the state decision
// that was actually taken. It never changes Action, From or To.
func withSavePlanNote(step *Step, note string) *Step {
	if step != nil && strings.TrimSpace(note) != "" {
		step.Detail = joinNotes(step.Detail, note)
	}
	return step
}

// materializeSourced hands the requested episodes to the materializer and records
// the artifact rows it returns. It is the single implementation of that step:
// advanceSourced calls it for Sourced → Materialized, and MaterializeMissing calls
// it for the backfill command, which must not move the title.
func (e *Engine) materializeSourced(ctx context.Context, title *registry.Title, sources []registry.Source, scope MaterializationOutcome, decision rules.RouteDecision, exclusive bool) (*MaterializationOutcome, error) {
	if e.materializer == nil {
		return nil, ErrNoMaterializer
	}
	// Re-read the markers immediately before the call: the caller's scope was
	// computed a few statements ago, and a withdraw can land in between. The
	// materializer also gets a live callback for the moment just before each
	// publish; this check is what keeps the request itself honest.
	withdrawals, err := e.loadWithdrawals(ctx, title.TMDBID)
	if err != nil {
		return nil, fmt.Errorf("materialize title %d: %w", title.TMDBID, err)
	}
	pending, withdrawn := splitWithdrawn(withdrawals, title.TMDBID, scope.Pending)
	scope.Pending = pending
	scope.Withdrawn = append(scope.Withdrawn, withdrawn...)
	if len(pending) == 0 && len(scope.Withdrawn) > 0 {
		scope.Detail = fmt.Sprintf("skipped materialization for %d withdrawn episodes", len(scope.Withdrawn))
		return &scope, nil
	}
	register := func(row registry.Artifact) error {
		rows := []registry.Artifact{row}
		written, duplicate, err := e.writeArtifacts(ctx, title, rows, e.now().Unix())
		if err != nil {
			if row.Season != nil && row.Episode != nil {
				scope.Unregistered = &EpisodeRef{Season: *row.Season, Episode: *row.Episode}
			}
			return err
		}
		scope.Written += written
		scope.Duplicate += duplicate
		scope.Artifacts = append(scope.Artifacts, rows[0])
		return nil
	}
	result, err := e.materializer.Materialize(ctx, MaterializeRequest{
		Register:       register,
		Title:          title,
		Sources:        sources,
		Route:          decision,
		Episodes:       pending,
		Existing:       scope.Existing,
		Exclusive:      exclusive,
		Withdrawn:      scope.Withdrawn,
		StillWithdrawn: e.stillWithdrawn(ctx, title.TMDBID),
	})
	if result == nil {
		if err != nil {
			return &scope, fmt.Errorf("materialize title %d: %w", title.TMDBID, err)
		}
		return &scope, ErrNoArtifacts
	}
	scope.Failed = result.Failed
	scope.Withdrawn = append(scope.Withdrawn, result.Withdrawn...)
	scope.Withdrawn = sortAndCompactEpisodeRefs(scope.Withdrawn)
	scope.Detail = result.Detail
	if len(scope.Withdrawn) > 0 {
		scope.Detail = joinNotes(scope.Detail, fmt.Sprintf(
			"%d episode(s) withdrawn, not written (rk library restore --apply to allow refill)", len(scope.Withdrawn)))
	}
	scope.Remaining = result.Remaining
	scope.Refused = result.Refused
	for _, row := range result.Artifacts {
		if err := register(row); err != nil {
			scope.Failed = scope.Unregistered
			return &scope, err
		}
	}
	if err != nil {
		return &scope, fmt.Errorf("materialize title %d: %w", title.TMDBID, err)
	}
	if !result.Done && len(result.Artifacts) == 0 && len(scope.Artifacts) == 0 {
		return &scope, ErrNoArtifacts
	}
	return &scope, nil
}

// withdrawnScopeText renders the marker scope for one step detail.
func withdrawnScopeText(index *withdrawalIndex, tmdbID int64) string {
	if index == nil || !index.activeFor(tmdbID) {
		return ""
	}
	if _, titleMarked := index.titles[tmdbID]; titleMarked {
		return " (title)"
	}
	parts := make([]string, 0)
	for _, ref := range index.episodesFor(tmdbID) {
		parts = append(parts, ref.String())
	}
	if len(parts) == 0 {
		return ""
	}
	return " (episodes: " + strings.Join(parts, ",") + ")"
}

// sortAndCompactEpisodeRefs reuses the input slice.
func sortAndCompactEpisodeRefs(refs []EpisodeRef) []EpisodeRef {
	if len(refs) == 0 {
		return nil
	}
	sortEpisodeRefs(refs)
	out := refs[:0]
	var last EpisodeRef
	for i, ref := range refs {
		if i > 0 && ref.Season == last.Season && ref.Episode == last.Episode {
			continue
		}
		out = append(out, ref)
		last = ref
	}
	return out
}

// MaterializeMissing writes the files of every episode that has a usable source row
// but no artifact yet, without changing title.state. A round can only materialize a
// title in Sourced and registry.ValidTransition has no Available → Sourced edge — a
// title must not walk backwards to be completed. Backfill reuses the two halves of
// the round (RefreshSources for "which episodes exist and where", this method for
// "write the missing ones") through materializeScope / materializeSourced, so a
// backfilled season and a fresh season land through exactly one code path.
func (e *Engine) MaterializeMissing(ctx context.Context, title *registry.Title, only ...EpisodeRef) (*MaterializationOutcome, error) {
	if e == nil || e.store == nil {
		return nil, ErrNoStore
	}
	if e.materializer == nil {
		return nil, ErrNoMaterializer
	}
	if e.sourceRows == nil {
		return nil, ErrNoSourceStore
	}

	sources, err := e.aliveSourceRows(ctx, title)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("title %d has no alive source rows to fill from: %w", title.TMDBID, ErrNoSource)
	}

	// A repair writes strm. Landing rows (pan/bt) cannot produce one, so they are
	// dropped here rather than handed to a materializer that can only refuse them;
	// `streamSourceRows` is what keeps an explicit repair from ever describing a
	// download, even when the automatic rule for this title prefers pan or bt.
	sources = streamSourceRows(sources)

	if len(only) > 0 {
		wanted := make(map[EpisodeRef]struct{}, len(only))
		for _, ref := range only {
			wanted[EpisodeRef{Season: ref.Season, Episode: ref.Episode}] = struct{}{}
		}
		scoped := sources[:0]
		for _, source := range sources {
			ref, exact := sourceEpisodeExact(source)
			if _, selected := wanted[ref]; exact && selected {
				scoped = append(scoped, source)
			}
		}
		sources = scoped
	}

	pending, existing, withdrawn, conflicts, scopeErr := e.materializeScope(ctx, title, sources)
	if scopeErr != nil {
		return nil, scopeErr
	}
	outcome := MaterializationOutcome{Pending: pending, Existing: existing, Withdrawn: withdrawn, Conflicts: conflicts}
	if len(pending) == 0 {
		// For a round this is ErrNoArtifacts; for a backfill it is the normal
		// answer: either the season is already complete, or the remaining episodes
		// have no cms source row yet. Nothing is written, downloaded or deleted.
		outcome.Detail = fmt.Sprintf("nothing to write: %d episode(s) already materialized", len(existing))
		if len(withdrawn) > 0 {
			outcome.Detail += fmt.Sprintf("; %d episode(s) withdrawn (rk library restore --apply to allow refill)", len(withdrawn))
		}
		if summary := conflictSummary(conflicts); summary != "" {
			outcome.Detail += "; " + summary
		}
		if len(sources) == 0 {
			// Only landing rows exist: this is a no-op, not a failure — a repair
			// writes strm, and a cloud/drive row is not a repair input (a download is
			// the automatic round's decision).
			outcome.Detail += "; the title has no streaming (cms) source row, and an explicit repair never downloads"
		}
		return &outcome, nil
	}
	// Backfill is a manual, explicitly requested repair: it does not apply the
	// automated routing policy (it writes strm from streaming rows and never
	// downloads), so it reports a stream-only decision. That is the contract: a rule
	// that prefers pan must not turn an operator's repair into a cloud copy.
	return e.materializeSourced(ctx, title, sources, outcome, rules.ManualRepairDecision(), false)
}

// ErrMaintainDownloadRequired reports that the effective routing decision only
// permits a landing channel (pan/bt) for this title. The automatic catch-up pass
// never downloads, so it reports this instead of acting on it: downloading is the
// normal round's decision, with its own permission and completion semantics.
var ErrMaintainDownloadRequired = errors.New("lifecycle: the routing decision requires a landing channel; the automatic catch-up pass never downloads")

// MaterializeMissingAuto is MaterializeMissing for the automatic catch-up pass. It
// shares the write path (materializeScope + materializeSourced); what differs is
// policy and write mode:
//
//   - the effective routing decision is resolved from disk now and applied through
//     selectSourcedRows — the catch-up may not sidestep a rule in force for the title;
//   - it never downloads: a decision whose only usable rows are landing channels
//     returns ErrMaintainDownloadRequired with no side effect;
//   - it creates files without replacing anything (Exclusive): an existing strm or
//     foreign file at the target path is reported, not rewritten.
//
// The returned reason (ReasonPermission / ReasonQuality / ReasonNoCandidate) is the
// honest disposition when nothing may be written; "" means allowed. title.state is
// never written.
func (e *Engine) MaterializeMissingAuto(ctx context.Context, title *registry.Title) (*MaterializationOutcome, string, error) {
	if e == nil || e.store == nil {
		return nil, "", ErrNoStore
	}
	if e.materializer == nil {
		return nil, "", ErrNoMaterializer
	}
	if e.sourceRows == nil {
		return nil, "", ErrNoSourceStore
	}
	if title == nil {
		return nil, "", fmt.Errorf("materialize missing (auto): nil title")
	}

	sources, err := e.aliveSourceRows(ctx, title)
	if err != nil {
		return nil, "", err
	}
	if len(sources) == 0 {
		// No usable source row was recorded for this title (the routing-aware finder
		// may have found nothing it is allowed to probe). That is "no candidate",
		// not "a download is required".
		return &MaterializationOutcome{Detail: "no usable source rows"}, ReasonNoCandidate, nil
	}
	resolution, note, err := e.routeDecision(ctx, title)
	if err != nil {
		return nil, "", err
	}
	usable, reason, why := selectSourcedRows(sources, resolution.Decision)
	if reason != "" {
		return &MaterializationOutcome{Detail: joinNotes(why, note)}, reason, nil
	}
	streams := streamSourceRows(usable)
	if len(streams) == 0 {
		return &MaterializationOutcome{
			Detail: joinNotes("route only allows pan/bt downloads. Automatic updates write streams only and never start downloads", note),
		}, ReasonPermission, ErrMaintainDownloadRequired
	}

	pending, existing, withdrawn, conflicts, scopeErr := e.materializeScope(ctx, title, streams)
	if scopeErr != nil {
		return nil, "", scopeErr
	}
	if len(pending) == 0 && len(repairBlockingConflicts(conflicts)) > 0 {
		return &MaterializationOutcome{
			Pending: pending, Existing: existing, Withdrawn: withdrawn, Conflicts: conflicts,
			Detail: conflictSummary(repairBlockingConflicts(conflicts)),
		}, ReasonFailed, fmt.Errorf("title %d: %s", title.TMDBID, conflictSummary(repairBlockingConflicts(conflicts)))
	}
	if len(pending) == 0 {
		detail := fmt.Sprintf("nothing to write: %d episode(s) already have a file", len(existing))
		if len(withdrawn) > 0 {
			detail += fmt.Sprintf("; %d episode(s) withdrawn (rk library restore --apply to allow refill)", len(withdrawn))
		}
		return &MaterializationOutcome{
			Pending: pending, Existing: existing, Withdrawn: withdrawn, Conflicts: conflicts,
			Detail: joinNotes(detail, conflictSummary(conflicts), note),
		}, "", nil
	}
	scope := MaterializationOutcome{Pending: pending, Existing: existing, Withdrawn: withdrawn, Conflicts: conflicts}
	outcome, writeErr := e.materializeSourced(ctx, title, streams, scope, resolution.Decision, true)
	if writeErr != nil {
		return outcome, "", writeErr
	}
	outcome.Detail = joinNotes(outcome.Detail, conflictSummary(conflicts), "route="+routeSummary(resolution.Decision), note)
	return outcome, "", nil
}

// joinNotes joins the non-empty diagnostics with "; ".
func joinNotes(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			kept = append(kept, trimmed)
		}
	}
	return strings.Join(kept, "; ")
}

// MaterializeEpisodes writes exactly the given episodes through the same materializer
// and artifact path as a round, without deriving the whole-title scope
// MaterializeMissing uses. The reconcile repair must not let a rebuild of one missing
// episode write every other pending episode: the operator approved a previewed list.
// This method only checks the title still has usable source rows and hands the exact
// EpisodeRefs to materializeSourced. A materializer that writes nothing and reports no
// artifact is an error, never a successful empty rebuild.
func (e *Engine) MaterializeEpisodes(ctx context.Context, title *registry.Title, refs []EpisodeRef) (*MaterializationOutcome, error) {
	if e == nil || e.store == nil {
		return nil, ErrNoStore
	}
	if e.materializer == nil {
		return nil, ErrNoMaterializer
	}
	if e.sourceRows == nil {
		return nil, ErrNoSourceStore
	}
	if title == nil {
		return nil, fmt.Errorf("materialize episodes: nil title")
	}
	pending := make([]EpisodeRef, 0, len(refs))
	seen := make(map[EpisodeRef]struct{}, len(refs))
	for _, ref := range refs {
		if ref.Season <= 0 || ref.Episode <= 0 {
			continue
		}
		ref.Name = ""
		if _, duplicate := seen[ref]; duplicate {
			continue
		}
		seen[ref] = struct{}{}
		pending = append(pending, ref)
	}
	sortEpisodeRefs(pending)
	if len(pending) == 0 {
		return nil, fmt.Errorf("materialize episodes: no usable (season, episode) in the request: %w", ErrNoArtifacts)
	}
	withdrawals, err := e.loadWithdrawals(ctx, title.TMDBID)
	if err != nil {
		return nil, fmt.Errorf("materialize episodes: %w", err)
	}
	pending, withdrawn := splitWithdrawn(withdrawals, title.TMDBID, pending)
	if len(pending) == 0 {
		return &MaterializationOutcome{
			Withdrawn: withdrawn,
			Detail:    fmt.Sprintf("skipped rebuilding %d withdrawn episodes. Use rk library restore --apply to restore", len(withdrawn)),
		}, nil
	}
	sources, err := e.aliveSourceRows(ctx, title)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("title %d has no alive source rows to fill from: %w", title.TMDBID, ErrNoSource)
	}
	// Same rule as MaterializeMissing: a rebuild is an explicit stream repair. A
	// pan/bt row is not a rebuild input, and handing it over with a
	// download-permitting decision would be exactly the "repair became a
	// download" mistake this entry must not make.
	sources = streamSourceRows(sources)
	if len(sources) == 0 {
		return nil, fmt.Errorf("title %d has no streaming (cms) source row to rebuild from; an explicit repair never downloads: %w",
			title.TMDBID, ErrNoSource)
	}
	return e.materializeSourced(ctx, title, sources, MaterializationOutcome{Pending: pending, Withdrawn: withdrawn}, rules.ManualRepairDecision(), false)
}

// streamSourceRows keeps the rows an explicit repair can write a strm from. Manual
// repair starts from every alive row (RefreshSourcesManual probes all channels), but
// a landing row is not a repair input: no cms locator means the materializer can only
// refuse it, and keeping it would tempt a future change to "just download it instead"
// — the routing policy's decision, not the repair's.
func streamSourceRows(rows []registry.Source) []registry.Source {
	kept := make([]registry.Source, 0, len(rows))
	for _, source := range rows {
		if rules.IsDownloadKind(sourceKind(source)) {
			continue
		}
		kept = append(kept, source)
	}
	return kept
}

// materializeScope answers advanceSourced's two episode questions: which episodes
// still need a file, and which already have one. The expected set comes from the
// source rows themselves (one CMS row per (season, episode)); a NULL-coordinate row
// is a legacy "whole show" row and still maps to S01E01 instead of being dropped.
//
// Local-first: a registered non-strm artifact with a real file is an existing episode
// even when only a CMS source row is present — no new strm is written over it. A
// registered row whose file is gone is a conflict: reported separately and excluded
// from Pending, because writing a strm there would silently duplicate an unmanaged
// fact. A strm row with a missing file stays in Existing but is also a conflict.
func (e *Engine) materializeScope(ctx context.Context, title *registry.Title, sources []registry.Source) (
	pending, existing, withdrawn []EpisodeRef, conflicts []MaterializeConflict, err error,
) {
	index, indexErr := e.loadWithdrawals(ctx, title.TMDBID)
	if indexErr != nil {
		return nil, nil, nil, nil, indexErr
	}
	done := make(map[EpisodeRef]struct{})
	conflicted := make(map[EpisodeRef]struct{})
	seenConflicts := make(map[string]struct{})
	if e.artifacts != nil {
		rows, listErr := e.artifacts.ListArtifactsByTitle(ctx, title.TMDBID)
		if listErr != nil {
			return nil, nil, nil, nil, fmt.Errorf("load artifacts for title %d: %w", title.TMDBID, listErr)
		}
		for _, row := range rows {
			ref, ok := artifactEpisode(row)
			if title.MediaType == "movie" && row.Season == nil && row.Episode == nil {
				ref, ok = EpisodeRef{Season: 1, Episode: 1}, true
			}
			if !ok {
				continue
			}
			path := ""
			if row.Path != nil {
				path = *row.Path
			}
			kind := ""
			if row.Kind != nil {
				kind = strings.TrimSpace(*row.Kind)
			}
			usable := false
			reason := ""
			switch {
			case strings.TrimSpace(path) == "":
				reason = "artifact_path_unset"
			default:
				info, statErr := os.Lstat(path)
				if statErr != nil || !info.Mode().IsRegular() {
					reason = "artifact_file_missing"
				} else {
					usable = true
				}
			}
			if !usable {
				conflicted[ref] = struct{}{}
				key := fmt.Sprintf("%s:%d:%s:%s", ref.String(), row.ID, path, reason)
				if _, dup := seenConflicts[key]; !dup {
					seenConflicts[key] = struct{}{}
					conflicts = append(conflicts, MaterializeConflict{
						Episode: ref, Path: path, Kind: kind, Reason: reason,
					})
				}
				if !artifactKindIsStrm(row.Kind) {
					// A missing local file is not proof that the episode landed.
					continue
				}
			}
			done[ref] = struct{}{}
			existing = append(existing, ref)
		}
	}

	seen := make(map[EpisodeRef]struct{})
	for _, source := range sources {
		if source.Kind == nil || !strings.EqualFold(strings.TrimSpace(*source.Kind), "cms") {
			continue
		}
		ref, exact := sourceEpisodeExact(source)
		if !exact {
			continue
		}
		if _, ok := done[ref]; ok {
			continue
		}
		// Two sites may both have recorded a row for one episode; the list is in
		// priority order, so the first row wins and the episode is written once.
		if _, dup := seen[ref]; dup {
			continue
		}
		if _, isConflict := conflicted[ref]; isConflict {
			continue
		}
		seen[ref] = struct{}{}
		pending = append(pending, ref)
	}

	// A persisted withdrawal marker removes those episodes from this call before
	// any site detail or L1 probe is requested. They are reported separately so a
	// round can say "6 withdrawn, nothing written" instead of "success, 0 files".
	pending, withdrawn = splitWithdrawn(index, title.TMDBID, pending)
	withdrawnRefs := make(map[EpisodeRef]struct{}, len(withdrawn))
	for _, ref := range withdrawn {
		withdrawnRefs[ref] = struct{}{}
	}
	kept := conflicts[:0]
	for _, conflict := range conflicts {
		if _, marked := withdrawnRefs[conflict.Episode]; !marked {
			kept = append(kept, conflict)
		}
	}
	conflicts = kept
	sortEpisodeRefs(pending)
	sortEpisodeRefs(existing)
	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].Episode != conflicts[j].Episode {
			if conflicts[i].Episode.Season != conflicts[j].Episode.Season {
				return conflicts[i].Episode.Season < conflicts[j].Episode.Season
			}
			return conflicts[i].Episode.Episode < conflicts[j].Episode.Episode
		}
		return conflicts[i].Path < conflicts[j].Path
	})
	return pending, existing, withdrawn, conflicts, nil
}

// conflictSummary renders the registered-but-missing files for a Step detail.
func conflictSummary(conflicts []MaterializeConflict) string {
	if len(conflicts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(conflicts))
	for _, conflict := range conflicts {
		part := conflict.Episode.String()
		if conflict.Path != "" {
			part += " path=" + conflict.Path
		}
		if conflict.Kind != "" {
			part += " kind=" + conflict.Kind
		}
		if conflict.Reason != "" {
			part += " " + conflict.Reason
		}
		parts = append(parts, part)
	}
	return "conflicts (needs repair): " + strings.Join(parts, "; ")
}

// repairBlockingConflicts are the missing local files that cannot be replaced
// by a new strm in this call: a registered mp4/mkv path is owned by a local
// artifact, and overwriting it would destroy the evidence of that fact.
func repairBlockingConflicts(conflicts []MaterializeConflict) []MaterializeConflict {
	var blocking []MaterializeConflict
	for _, conflict := range conflicts {
		if !artifactKindIsStrm(stringPtr(conflict.Kind)) {
			blocking = append(blocking, conflict)
		}
	}
	return blocking
}

// sourceEpisode maps one source row's coordinates to an EpisodeRef. NULL (or a
// non-positive value) means "unknown", which legacy writers rendered as S01E01;
// keeping that mapping lets a production database with NULL season/episode
// continue to work without a data migration.
func sourceEpisode(source registry.Source) EpisodeRef {
	ref := EpisodeRef{Season: 1, Episode: 1}
	if source.Season != nil && *source.Season > 0 {
		ref.Season = *source.Season
	}
	if source.Episode != nil && *source.Episode > 0 {
		ref.Episode = *source.Episode
	}
	return ref
}

// artifactEpisode maps one artifact row's coordinates to an EpisodeRef. A row
// without an episode number (a movie mp4, a title-level file) owns no episode of
// a season, so it reports ok=false and never suppresses a strm write.
func artifactEpisode(artifact registry.Artifact) (EpisodeRef, bool) {
	if artifact.Season == nil || artifact.Episode == nil {
		return EpisodeRef{}, false
	}
	if *artifact.Season <= 0 || *artifact.Episode <= 0 {
		return EpisodeRef{}, false
	}
	return EpisodeRef{Season: *artifact.Season, Episode: *artifact.Episode}, true
}

// sortEpisodeRefs orders episodes by season, then episode.
func sortEpisodeRefs(refs []EpisodeRef) {
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Season != refs[j].Season {
			return refs[i].Season < refs[j].Season
		}
		return refs[i].Episode < refs[j].Episode
	})
}

// sourceKind is a source row's kind, normalized ("" when unset).
func sourceKind(source registry.Source) string {
	if source.Kind == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(*source.Kind))
}

// selectSourcedRows applies one routing decision to a title's alive source rows: it
// returns the usable rows in their original priority order, or the disposition
// explaining why nothing is usable. Rows are not reordered — materializeScope and the
// CMS materializer rely on "first row per episode wins".
//
// The quality floor is per channel, not uniform. A stream may act on a hint ("unlabelled
// is not low": CMS remarks often carry no resolution, and treating that as "too low"
// would stop every Korean drama). A landing copy writes into the library and may delete
// the source, so an explicit floor needs evidence — "no label" is not evidence.
func selectSourcedRows(rows []registry.Source, decision rules.RouteDecision) (kept []registry.Source, reason, why string) {
	var forbiddenKinds, lowQuality, unproven []string
	floorRanked := false
	if strings.TrimSpace(decision.MinQuality) != "" {
		_, floorRanked = rules.QualityRank(decision.MinQuality)
	}
	for _, source := range rows {
		kind := sourceKind(source)
		if !decision.Allows(kind) {
			if !containsString(forbiddenKinds, kind) {
				forbiddenKinds = append(forbiddenKinds, kind)
			}
			continue
		}
		quality := sourceQuality(source)
		if ok, _ := rules.MeetsQualityFloor(quality, decision.MinQuality); !ok {
			lowQuality = append(lowQuality, fmt.Sprintf("%s %s", sourceEpisode(source).String(), quality))
			continue
		}
		if floorRanked && rules.IsDownloadKind(kind) {
			if _, labelled := rules.QualityRank(quality); !labelled {
				unproven = append(unproven, fmt.Sprintf("%s %s(%s)", kind, sourceEpisode(source).String(), firstNonEmpty(quality, "unlabelled")))
				continue
			}
		}
		kept = append(kept, source)
	}
	if len(kept) > 0 {
		return kept, "", ""
	}

	// Nothing usable: say which refusal came first in the operator's mind. A
	// forbidden download channel is a permission answer even when the same title
	// also has below-floor rows.
	if len(forbiddenKinds) > 0 {
		landing := false
		for _, kind := range forbiddenKinds {
			if rules.IsDownloadKind(kind) {
				landing = true
				break
			}
		}
		if landing {
			if decision.Denial == rules.DenialUnverified {
				// rules.yaml could not be re-read: the snapshot's grant is not evidence
				// for a copy that can delete the source. Keep it a separate reason so
				// the operator fixes the file, not download.auto.
				return nil, ReasonRulesUnverified, permissionHint(decision, forbiddenKinds)
			}
			return nil, ReasonPermission, permissionHint(decision, forbiddenKinds)
		}
		// A streaming channel the rule's prefer list excludes is a policy choice,
		// not a permission problem: there is nothing to permit, the rule asked for
		// another channel.
		return nil, ReasonNoCandidate, fmt.Sprintf("no usable source: kinds %s are not in this rule's prefer list (%s)",
			strings.Join(forbiddenKinds, ","), routeSummary(decision))
	}
	if len(lowQuality) > 0 {
		// Reached only with a rankable floor: MeetsQualityFloor treats an
		// unparsable floor as "no floor", so a typo can never become a stop.
		why := fmt.Sprintf("min_quality=%s (rule=%d) rejected %s",
			decision.MinQuality, decision.RuleIndex, strings.Join(lowQuality, ","))
		if len(unproven) > 0 {
			why += "; also unlabelled landing rows: " + strings.Join(unproven, ",")
		}
		return nil, ReasonQuality, why
	}
	if len(unproven) > 0 {
		// The floor is explicit and rankable, and these candidates are landing
		// channels with no advertised resolution: no evidence the copy would meet
		// the floor. Streaming the same row would be allowed (a stream writes
		// nothing), so name the channel and give the operator both ways out.
		why := fmt.Sprintf("min_quality=%s (rule=%d): landing channel(s) %s advertise no resolution; "+
			"a copy into the library is not reversible, so it needs advertised evidence "+
			"(stream the same rows, or land them under a rule without min_quality)",
			decision.MinQuality, decision.RuleIndex, strings.Join(unproven, ","))
		return nil, ReasonQualityUnproven, why
	}
	return nil, ReasonNoCandidate, "no usable source rows under the current routing rule"
}

// permissionHint explains how a refused landing channel becomes allowed. It
// names the three keys, because "permission" alone leaves the operator
// guessing which file to edit.
func permissionHint(decision rules.RouteDecision, forbidden []string) string {
	if decision.Denial == rules.DenialUnverified {
		hint := fmt.Sprintf("the title's usable sources are %s, but rules.yaml/corrections.yaml could not be re-read, "+
			"so the disk-landing permission cannot be verified; the previous snapshot still serves streams, "+
			"and automatic landing stays closed until the files parse again (rule=%d, action=%s, denial=%s)",
			strings.Join(forbidden, ","), decision.RuleIndex, decision.Action, decision.Denial)
		return hint + "; manual alternative: rk episode fetch --source " + strings.Join(downloadKindsOf(forbidden), "|")
	}
	hint := fmt.Sprintf("the title's usable sources are %s, but an automated round may not land them on disk; "+
		"set download.auto: true and list the channel in download.kinds, and match a rule with "+
		"action: download and prefer containing it (rule=%d, action=%s, denial=%s)",
		strings.Join(forbidden, ","), decision.RuleIndex, decision.Action,
		firstNonEmpty(decision.Denial, "none"))
	// A landing channel also has a manual path; a streaming channel excluded by
	// prefer does not (it is simply not what this rule wants).
	if landing := downloadKindsOf(forbidden); len(landing) > 0 {
		hint += "; manual alternative: rk episode fetch --source " + strings.Join(landing, "|")
	}
	return hint
}

// downloadKindsOf filters forbidden kinds down to the landing channels, which
// are the only ones with a manual `rk episode fetch` alternative.
func downloadKindsOf(kinds []string) []string {
	var landing []string
	for _, kind := range kinds {
		if rules.IsDownloadKind(kind) {
			landing = append(landing, kind)
		}
	}
	return landing
}

// sourceQuality is a source row's advertised quality ("" when unknown).
func sourceQuality(source registry.Source) string {
	if source.Quality == nil {
		return ""
	}
	return strings.TrimSpace(*source.Quality)
}

// existsString reports whether values already contains want.
func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// existingTaskStep answers "this landing work is already done" before any external
// call. The old title-level short-circuit was wrong twice: one landed episode hid
// every other episode, and a registry row whose file vanished counted as done. The
// answer now needs the source row's kind and coordinate plus a real local file at the
// registered path. A coordinate-less pan source whose registered real file exists is
// still existing_task; a strm is never proof of a landing copy, a missing file never
// done. This narrows the short-circuit; it adds no second download path.
func (e *Engine) existingTaskStep(ctx context.Context, title *registry.Title, source registry.Source, decision rules.RouteDecision) *Step {
	if e.artifacts == nil {
		return nil
	}
	kind := sourceKind(source)
	if !rules.IsDownloadKind(kind) {
		return nil
	}
	rows, err := e.artifacts.ListArtifactsByTitle(ctx, title.TMDBID)
	if err != nil || len(rows) == 0 {
		// A read failure is not a reason to block: the downloader's own write path
		// will detect an existing path through store.ErrExists.
		return nil
	}
	ref, exact := sourceEpisodeExact(source)
	matched := 0
	for _, row := range rows {
		if row.TMDBID != nil && *row.TMDBID != title.TMDBID {
			continue
		}
		if artifactKindIsStrm(row.Kind) || row.Path == nil || strings.TrimSpace(*row.Path) == "" {
			continue
		}
		info, statErr := os.Lstat(*row.Path)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if exact {
			rowRef, ok := artifactEpisode(row)
			if !ok || rowRef != ref {
				continue
			}
		}
		matched++
	}
	if matched == 0 {
		return nil
	}
	scope := "title-level"
	if exact {
		scope = ref.String()
	}
	detail := fmt.Sprintf("%s download skipped: %d registered local artifact(s) for %s already present (existing_task); "+
		"nothing was copied or deleted (route=%s)", kind, matched, scope, routeSummary(decision))
	step := e.transition(ctx, title, registry.StateMaterialized, ActionMaterialize, detail)
	if step.Action != ActionBlocked {
		step.Reason = ReasonExistingTask
	}
	return step
}

// sourceEpisodeExact differs from sourceEpisode: it refuses to guess S01E01 for
// a row without coordinates. A per-episode short-circuit must not be invented
// from a title-level row; only the pan path uses the guessed form.
func sourceEpisodeExact(source registry.Source) (EpisodeRef, bool) {
	if source.Season == nil || source.Episode == nil || *source.Season <= 0 || *source.Episode <= 0 {
		return EpisodeRef{}, false
	}
	return EpisodeRef{Season: *source.Season, Episode: *source.Episode}, true
}

// artifactKindIsStrm reports whether a registered artifact is a stream pointer
// rather than a landed local file. An unset kind is not treated as strm: the pan
// downloader records mp4 by default, and a real file at the path is the proof.
func artifactKindIsStrm(kind *string) bool {
	return kind != nil && strings.EqualFold(strings.TrimSpace(*kind), "strm")
}

// downloadSourced materializes a pan source by copying it into the media library —
// deliberately separate from the CMS/BT materializer: a pan source must never produce
// a strm (the drive is staging, not a stream). Permission is re-asserted here, right
// before the only call that changes the world outside ReelKeeper: a stale authorization
// must not copy a show. The re-check re-reads rules.yaml and resolves the decision
// again, so a rules file that vanished or stopped parsing between the reads closes the
// landing instead of inheriting the earlier grant.
func (e *Engine) downloadSourced(ctx context.Context, title *registry.Title, source registry.Source, decision rules.RouteDecision, note string) *Step {
	kind := sourceKind(source)
	if kind == "" {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download source",
			fmt.Errorf("title %d: download source has no kind: %w", title.TMDBID, ErrNoSource))
	}
	if !decision.Download || !decision.Allows(kind) {
		reason := ReasonPermission
		if decision.Denial == rules.DenialUnverified {
			reason = ReasonRulesUnverified
		}
		return blockedWith(title.TMDBID, title.State, ActionMaterialize, reason,
			fmt.Errorf("title %d: %w: %s", title.TMDBID, errForReason(reason),
				permissionHint(decision, []string{kind})))
	}
	// BT is a landing channel without an unattended adapter in this build: a
	// torrent only produces files once qBittorrent finishes it, which is
	// `rk episode fetch --source bt --wait`. Saying so is better than letting the
	// pan downloader try to copy a magnet URI.
	if kind == rules.SourceKindBT {
		return blockedWith(title.TMDBID, title.State, ActionMaterialize, ReasonChannelUnsupported,
			fmt.Errorf("title %d: bt is permitted by the routing rules but no unattended download adapter is wired "+
				"(a torrent needs a finished download): use rk episode fetch --source bt --wait: %w",
				title.TMDBID, ErrNoDownloader))
	}
	if e.downloader == nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download pan source", ErrNoDownloader)
	}

	locator := ""
	if source.Locator != nil {
		locator = strings.TrimSpace(*source.Locator)
	}
	if locator == "" {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download pan source",
			fmt.Errorf("title %d: %s source has no locator: %w", title.TMDBID, kind, ErrNoSource))
	}

	// Last check before the copy: re-read the rules and resolve the decision again.
	// Every read above took time, and rules.yaml is edited by humans: it may be gone,
	// truncated, invalid, or tighter by now. Landing on the decision resolved two reads
	// ago is what "verify permission before the side effect" forbids.
	checked, reason, checkErr := e.recheckLanding(ctx, title, source)
	if checkErr != nil {
		return blockedWith(title.TMDBID, title.State, ActionMaterialize, reason,
			fmt.Errorf("title %d: %w", title.TMDBID, checkErr))
	}
	decision = checked

	if step := e.checkLandingWithdrawal(ctx, title, source); step != nil {
		return step
	}

	// A PanSou locator is a share identity, not a mount path. Turning it into a readable
	// directory is the transfer handoff (QAS) — the first external side effect of this
	// step (it may create a task in the user's drive) — so it runs only after both
	// permission checks: a round without landing permission never even asks QAS.
	prepared, prepStep := e.prepareShare(ctx, title, source, locator, decision)
	if prepStep != nil {
		return prepStep
	}
	if prepared != nil {
		locator = prepared.MountPath
		// The transfer can take minutes. The permission that allowed it must still
		// be the effective one when the copy starts: a withdrawn landing permission
		// or an unreadable rules file leaves the staging in place, copies nothing and
		// deletes nothing (cleanup only happens after a successful registration).
		checked, reason, checkErr := e.recheckLanding(ctx, title, source)
		if checkErr != nil {
			return blockedWith(title.TMDBID, title.State, ActionMaterialize, reason,
				fmt.Errorf("title %d: landing permission changed during the transfer; staging kept at %q (nothing copied or deleted): %w",
					title.TMDBID, prepared.MountPath, checkErr))
		}
		if step := e.checkLandingWithdrawal(ctx, title, source); step != nil {
			return step
		}
		decision = checked
	}

	result, err := e.downloader.Download(ctx, DownloadRequest{
		MountPath: locator,
		Title:     title,
		// This round does not ask the downloader to delete the cloud copy: deleting it
		// inside Download would remove the only source before the artifact rows exist,
		// so a store failure after the copy would lose the title. The required order is
		// "cleanup of this round's staged artifacts is only permitted after
		// registration succeeds": registration below makes a copy reproducible;
		// cleanup is the separate post-registration step at the end.
		DeleteAfterCopy: false,
	})
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download pan source",
			fmt.Errorf("download %s source %q for title %d: %w", kind, locator, title.TMDBID, err))
	}
	if result == nil || len(result.Files) == 0 {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download pan source", ErrNoArtifacts)
	}

	// A download must produce real files. Relabeling a strm would put the pan
	// source back into the playback path.
	for i := range result.Files {
		fileKind := result.Files[i].Kind
		if fileKind != nil && strings.EqualFold(strings.TrimSpace(*fileKind), "strm") {
			return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download pan source",
				fmt.Errorf("title %d: downloader returned a strm artifact for pan source %q; a pan source must be a real file",
					title.TMDBID, locator))
		}
		if fileKind == nil || strings.TrimSpace(*fileKind) == "" {
			mp4 := "mp4"
			result.Files[i].Kind = &mp4
		}
	}

	now := e.now().Unix()
	for i := range result.Files {
		applyArtifactDefaults(&result.Files[i], title.TMDBID, now)
	}
	written, existing, writeErr := e.store.WriteCopiedArtifacts(ctx, result.Files)
	if writeErr != nil {
		// The copy exists on disk but has no artifact row. Nothing was deleted (the
		// request above asks for no deletion) and the transfer's staging is kept, so
		// the source is still the source of truth and the next round can retry the
		// copy (reusing the recorded transfer task) or re-register the file.
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download pan source",
			fmt.Errorf("register %d copied file(s) (staging retained, source not deleted): %w", len(result.Files), writeErr))
	}

	// Registration succeeded: only now may this round's staging be given up. For a
	// share handoff that is the cloud copy plus the task that would re-create it;
	// for a locator that already names a mount directory there is no transfer
	// staging, and nothing is deleted (that directory is not ours to remove).
	stagingDetail := e.auditStaging(ctx, title, source, prepared, locator, result.SourceFiles)

	detail := fmt.Sprintf("pan copy files=%d bytes=%d artifacts written=%d existing=%d route=%s",
		len(result.Files), result.Bytes, written, existing, routeSummary(decision))
	if prepared != nil {
		detail += "; " + prepared.describe()
	}
	detail += "; " + stagingDetail
	if result.Deleted > 0 {
		detail += fmt.Sprintf("; warning: the downloader reported %d deleted item(s) although this round asked for no deletion", result.Deleted)
	}
	if len(result.Warnings) > 0 {
		detail += "; warnings: " + strings.Join(result.Warnings, "; ")
	}
	if note != "" {
		detail += "; " + note
	}
	return e.transition(ctx, title, registry.StateMaterialized, ActionMaterialize, detail)
}

// shareLocator reports whether a pan locator is a share link (PanSou) rather
// than a path inside the rclone mount. A share identity is what the finder
// records today; only a handoff adapter can turn it into a mount path.
func shareLocator(locator string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(locator))
	return strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://")
}

// prepareShare runs the transfer handoff for a share locator. It returns (nil, nil)
// for a locator that already names a mount path, so the existing copy path is
// unchanged. Every failure becomes a blocked Step with its own disposition: a
// still-pending transfer is retryable (ReasonTransferPending); a missing adapter or a
// failed transfer is a configuration/runtime failure.
func (e *Engine) prepareShare(ctx context.Context, title *registry.Title, source registry.Source, locator string, decision rules.RouteDecision) (*PrepareResult, *Step) {
	if !shareLocator(locator) {
		return nil, nil
	}
	if e.preparer == nil {
		return nil, blockedWith(title.TMDBID, title.State, ActionMaterialize, ReasonChannelUnsupported,
			fmt.Errorf("title %d: pan locator %q is a share link but no transfer handoff is wired "+
				"(configure the QAS transfer block, or record a mount path instead): %w",
				title.TMDBID, locator, ErrNoTransferAdapter))
	}
	prepared, err := e.preparer.Prepare(ctx, PrepareRequest{
		Title: title, TMDBID: title.TMDBID, Season: sourceSeason(source), ShareURL: locator, Route: decision,
	})
	if err != nil {
		reason := ReasonFailed
		if errors.Is(err, ErrTransferPending) || isContextRetryable(err) {
			reason = ReasonTransferPending
		}
		return nil, blockedWith(title.TMDBID, title.State, ActionMaterialize, reason,
			fmt.Errorf("title %d: transfer share %q: %w", title.TMDBID, locator, err))
	}
	if prepared == nil || strings.TrimSpace(prepared.MountPath) == "" {
		return nil, blockedStep(title.TMDBID, title.State, ActionMaterialize, "transfer share",
			fmt.Errorf("title %d: transfer handoff returned no mount path for %q: %w",
				title.TMDBID, locator, ErrNoSource))
	}
	return prepared, nil
}

// isContextRetryable reports whether err is a cancellation/deadline. A caller
// that gave up is not a policy answer and not a permanent failure either; the
// step reports it as retryable so a serve shutdown does not look like a broken
// source.
func isContextRetryable(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// describe renders a prepared transfer in one greppable line: task, save path,
// whether the task was reused, and where the copy read from.
func (r *PrepareResult) describe() string {
	if r == nil {
		return ""
	}
	parts := []string{"transfer staging=" + r.TaskName}
	if r.SavePath != "" {
		parts = append(parts, "save="+r.SavePath)
	}
	if r.PriorMount {
		parts = append(parts, "prior_mount=true")
	}
	if r.MediaFiles > 0 {
		parts = append(parts, fmt.Sprintf("mount_media=%d", r.MediaFiles))
	}
	if r.Detail != "" {
		parts = append(parts, r.Detail)
	}
	return strings.Join(parts, " ")
}

// auditStaging reports the staging of a completed transfer, strictly after the
// artifact rows were written. It never deletes anything: this build has no safe
// remote-delete contract, so the step says "local registration complete, staging
// retained" with the local evidence (or why it is incomplete). Keeping the cloud copy
// is the conservative answer; a failed registration never destroys the only source.
func (e *Engine) auditStaging(ctx context.Context, title *registry.Title, source registry.Source, prepared *PrepareResult, mountPath string, sourceFiles []string) string {
	if prepared == nil {
		return "staging retained: the locator was a mount path, not a transfer this round created"
	}
	if e.staging == nil {
		return "staging retained: local registration complete; no staging auditor is configured"
	}
	registered := make([]string, 0, len(sourceFiles))
	for _, file := range sourceFiles {
		if trimmed := strings.TrimSpace(file); trimmed != "" {
			registered = append(registered, trimmed)
		}
	}
	audit, err := e.staging.AuditStaging(ctx, AuditStagingRequest{
		Title:           title,
		TMDBID:          title.TMDBID,
		Season:          sourceSeason(source),
		ShareURL:        prepared.ShareURL,
		TaskName:        prepared.TaskName,
		SavePath:        prepared.SavePath,
		MountPath:       mountPath,
		RegisteredPaths: registered,
	})
	if err != nil {
		return fmt.Sprintf("staging retained: local registration complete; staging audit failed (%v)", err)
	}
	evidence := audit.Detail
	if evidence == "" {
		evidence = fmt.Sprintf("eligible=%t", audit.Eligible)
	}
	reason := strings.TrimSpace(audit.Reason)
	if reason == "" {
		if audit.Eligible {
			reason = "local evidence complete; remote cleanup is not implemented in this build"
		} else {
			reason = "local evidence incomplete"
		}
	}
	return fmt.Sprintf("staging retained: local registration complete; %s (%s)", reason, evidence)
}

// sourceSeason returns a source row's season (0 when unknown). It is part of the
// staging identity: the same share attempted for two seasons must not share one
// external staging.
func sourceSeason(source registry.Source) int {
	if source.Season == nil || *source.Season <= 0 {
		return 0
	}
	return *source.Season
}

// recheckLanding re-reads the rule files and resolves the landing permission again for
// the single channel this step is about to use — deliberately a second read, not a
// reuse of the step's decision: the caller already spent time on store and artifact
// reads, exactly the window a missing/truncated/tightened rules.yaml lands in. It never
// reloads a degraded fallback: an unreadable file closes the landing
// (ErrRulesUnverified), because the previous snapshot may be the one that granted it.
func (e *Engine) recheckLanding(ctx context.Context, title *registry.Title, source registry.Source) (rules.RouteDecision, string, error) {
	if e.rules == nil {
		return rules.RouteDecision{}, ReasonRulesUnverified, fmt.Errorf("%w: no rule engine", ErrRulesUnverified)
	}
	user, found, err := e.loadUserState(ctx, title.TMDBID)
	if err != nil {
		return rules.RouteDecision{}, ReasonFailed, fmt.Errorf("reload user state for landing: %w", err)
	}
	if err := e.rules.Reload(); err != nil {
		return rules.RouteDecision{}, ReasonRulesUnverified, fmt.Errorf("%w: %v", ErrRulesUnverified, err)
	}
	favorited := found && user.Favorited != nil && *user.Favorited
	decision := e.rules.RouteFor(title, favorited, rules.RouteAuto)
	if _, reason, why := selectSourcedRows([]registry.Source{source}, decision); reason != "" {
		return decision, reason, fmt.Errorf("%w: %s", errForReason(reason), why)
	}
	return decision, "", nil
}

type materializedStore interface {
	RegisterMaterialized(context.Context, *registry.Artifact) (bool, error)
}

func (e *Engine) registerMaterialized(ctx context.Context, row *registry.Artifact) (bool, error) {
	st, ok := e.store.(materializedStore)
	if !ok {
		return false, fmt.Errorf("cannot verify registrations and update episode state: %w", ErrArtifactConflict)
	}
	return st.RegisterMaterialized(ctx, row)
}

func (e *Engine) writeArtifacts(ctx context.Context, title *registry.Title, artifacts []registry.Artifact, now int64) (written, existing int, err error) {
	for i := range artifacts {
		row := &artifacts[i]
		applyArtifactDefaults(row, title.TMDBID, now)
		if *row.TMDBID != title.TMDBID {
			return written, existing, ErrArtifactConflict
		}
		duplicate, err := e.registerMaterialized(ctx, row)
		if err != nil {
			return written, existing, err
		}
		if duplicate {
			existing++
		} else {
			written++
		}
	}
	return written, existing, nil
}

func applyArtifactDefaults(row *registry.Artifact, tmdbID, writtenAt int64) {
	if row.TMDBID == nil {
		row.TMDBID = int64Ptr(tmdbID)
	}
	if row.WrittenAt == nil {
		row.WrittenAt = int64Ptr(writtenAt)
	}
}

// advanceMaterialized is the optimistic step: no API probe, no sleep, no
// confirmation. 飞牛's inotify picks the file up in 7–9 seconds (fact #14).
func (e *Engine) advanceMaterialized(ctx context.Context, title *registry.Title) *Step {
	return e.transition(ctx, title, registry.StateAvailable, ActionMaterialize,
		"optimistic advance: FNTV inotify scans local writes within 7–9s, not waiting for confirmation")
}

// advanceAvailable reads the synced user state. Any watch progress means the
// user has started the title. An explicit save plan is allowed to create jobs
// here, but a queued job must not make the title Watching.
func (e *Engine) advanceAvailable(ctx context.Context, title *registry.Title) *Step {
	if e.userStates == nil {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Detail: "user state store not configured; cannot decide Available → Watching",
		}
	}

	user, found, err := e.userStore().GetUserState(ctx, title.TMDBID)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionWatch, "read user state",
			fmt.Errorf("read user state for title %d: %w", title.TMDBID, err))
	}
	queued, planNote := e.savePlanDecision(ctx, title)
	if queued != nil {
		return queued
	}
	if !found {
		return withSavePlanNote(&Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Detail: "no synced user state yet; staying Available",
		}, planNote)
	}
	if user.WatchedTo != nil && *user.WatchedTo > 0 {
		return withSavePlanNote(e.transition(ctx, title, registry.StateWatching, ActionWatch,
			fmt.Sprintf("watched_to=%d", *user.WatchedTo)), planNote)
	}
	return withSavePlanNote(&Step{
		TMDBID: title.TMDBID, From: title.State, To: title.State,
		Action: ActionNoop, Detail: "no watch progress yet; a favorite alone does not mean Watching",
	}, planNote)
}

// advanceWatching applies the lifecycle rules in order: finished, then the prune
// rules (which produce Stale), then the optional inactivity rule (Dropped). With
// pruning disabled — the shipped default — Stale is unreachable through this step. The
// save plan runs first: a queued download is never evidence for a terminal state.
func (e *Engine) advanceWatching(ctx context.Context, title *registry.Title) *Step {
	if e.userStates == nil {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Detail: "user state store not configured; cannot judge Watching",
		}
	}
	user, found, err := e.userStore().GetUserState(ctx, title.TMDBID)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionWatch, "read user state",
			fmt.Errorf("read user state for title %d: %w", title.TMDBID, err))
	}
	queued, planNote := e.savePlanDecision(ctx, title)
	if queued != nil {
		return queued
	}
	if !found {
		return withSavePlanNote(&Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Detail: "no synced user state; staying Watching",
		}, planNote)
	}
	if user.Favorited == nil && user.WatchedTo == nil && user.LastSeen == nil {
		return withSavePlanNote(&Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop, Detail: "synced user_state has no usable fields; staying Watching",
		}, planNote)
	}

	watched := 0
	if user.WatchedTo != nil {
		watched = *user.WatchedTo
	}

	// 1. Finished is a fact, not a threshold: it needs a known episode count.
	if watched > 0 && e.episodeTotal != nil {
		total, totalErr := e.episodeTotal(ctx, title)
		if totalErr != nil {
			return withSavePlanNote(blockedStep(title.TMDBID, title.State, ActionWatch, "episode total",
				fmt.Errorf("count episodes for title %d: %w", title.TMDBID, totalErr)), planNote)
		}
		if total > 0 && watched >= total {
			return withSavePlanNote(e.transition(ctx, title, registry.StateFinished, ActionWatch,
				fmt.Sprintf("watched_to=%d of %d episodes", watched, total)), planNote)
		}
	}

	// 2. Stale comes from the configured prune rules, never from a hard-coded
	//    age threshold. ShouldPrune itself returns false when pruning is off.
	stale, detail, staleErr := e.shouldStale(ctx, title, &user)
	if staleErr != nil {
		return withSavePlanNote(blockedStep(title.TMDBID, title.State, ActionWatch, "lifecycle rules", staleErr), planNote)
	}
	if stale {
		return withSavePlanNote(e.transition(ctx, title, registry.StateStale, ActionWatch, detail), planNote)
	}

	// 3. Dropped is opt-in because rules.yaml has no field for it yet.
	if e.dropAfterDays > 0 && watched > 0 && user.LastSeen != nil {
		age := e.now().Sub(time.Unix(*user.LastSeen, 0))
		if age >= time.Duration(e.dropAfterDays)*24*time.Hour {
			return withSavePlanNote(e.transition(ctx, title, registry.StateDropped, ActionWatch,
				fmt.Sprintf("no new playback for %d days (watched_to=%d)", int(age.Hours()/24), watched)), planNote)
		}
	}

	return withSavePlanNote(&Step{
		TMDBID: title.TMDBID, From: title.State, To: title.State,
		Action: ActionNoop,
		Detail: fmt.Sprintf("watched_to=%d; no lifecycle rule asked for a terminal state", watched),
	}, planNote)
}

// advanceStale asks the same eligibility predicate as `rk doctor --prune`
// (stalePruneEligibility, internal/lifecycle/reconcile.go) before marking a Stale
// title Pruned: a synced user_state, then a lifecycle.prune rule that says prune for a
// kind=mp4 artifact. `rk auto` used to push every Stale title to Pruned as soon as
// prune.enabled was true, marking favorites and strm artifacts Pruned (terminal, no way
// back) by mistake. There is exactly one copy of that predicate; never grow a
// second. Pruned is a state mark: this function never deletes a file.
func (e *Engine) advanceStale(ctx context.Context, title *registry.Title) *Step {
	if !e.pruneEnabled() {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop,
			Detail: "lifecycle.prune.enabled=false; Stale→Pruned is unreachable by design",
		}
	}
	eligible, reason, err := e.stalePruneEligibility(ctx, title)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionPrune, "stale prune eligibility", err)
	}
	if !eligible {
		return &Step{
			TMDBID: title.TMDBID, From: title.State, To: title.State,
			Action: ActionNoop,
			Detail: "Stale→Pruned skipped: " + reason,
		}
	}
	return e.transition(ctx, title, registry.StatePruned, ActionPrune,
		"state marked Pruned after "+reason+" (no file was deleted; physical cleanup is a later task)")
}

// AdvanceStateStat describes one state's slice of a limited AdvanceAll pass.
// It is the evidence a log reader needs to answer "why did this round touch
// these rows?": Total rows existed, Picked were selected, Deferred waited for a
// later pass/round, and Cursor is the last selected tmdb_id.
type AdvanceStateStat struct {
	State registry.State `json:"state"`
	// Quota is the effective row limit for this state. Zero means unlimited.
	Quota    int   `json:"quota"`
	Total    int   `json:"total"`
	Picked   int   `json:"picked"`
	Deferred int   `json:"deferred"`
	Cursor   int64 `json:"cursor,omitempty"`
	Wrapped  bool  `json:"wrapped,omitempty"`
}

// AdvanceStats is the sampling summary of one AdvanceAll pass.
type AdvanceStats struct {
	// Limit is the limit the caller passed; 0 means unlimited.
	Limit int `json:"limit"`
	// PerState is the floor share of the limit per state (limit/7) and nothing else:
	// the real budget is not uniform — the first limit%7 states get one extra row
	// (50 → 8/7/7/7/7/7/7, never 7*7=49). The JSON key is per_state_floor so a
	// `rk auto --json` reader cannot take it for "every state gets 7"; the real
	// numbers are QuotaPerState and States[i].Quota. Go name stays for pipeline.
	PerState int `json:"per_state_floor"`
	// QuotaPerState is the quota actually handed to each state, aligned with
	// States (the seven budgeted states of the rotation, Discovered first).
	QuotaPerState []int `json:"quota_per_state,omitempty"`
	// Visited is how many titles the pass selected.
	Visited int `json:"visited"`
	// Deferred is how many titles existed but were not selected, i.e. how many
	// wait for the cursor to come around.
	Deferred int                `json:"deferred"`
	States   []AdvanceStateStat `json:"states,omitempty"`
}

// advanceCursor is the rotation position of one state. afterID is the last
// tmdb_id a pass visited; the next pass starts at the first row with a larger
// id and wraps to the head at the end. An id (not an index) keeps the position
// stable when rows leave the state, which happens on every successful match.
type advanceCursor struct {
	afterID int64
	seen    bool
}

// roundCounterStore is the optional store capability that lets AdvanceAll
// resume its rotation across processes: the number of closed auto rounds is a
// durable counter that already exists in the event stream.
type roundCounterStore interface {
	CountEventsByTopic(ctx context.Context, topic string) (int, error)
}

// advanceRoundSeed reads how many auto rounds already closed. Best effort: a
// store without the capability (test doubles) or a read error just starts at 0.
func (e *Engine) advanceRoundSeedValue(ctx context.Context) int {
	if e.advanceSeedRead {
		return e.advanceRoundSeed
	}
	e.advanceSeedRead = true
	counter, ok := e.store.(roundCounterStore)
	if !ok {
		return 0
	}
	rounds, err := counter.CountEventsByTopic(ctx, events.TopicAutomationRun)
	if err != nil || rounds < 0 {
		return 0
	}
	e.advanceRoundSeed = rounds
	return rounds
}

// advanceStateQuota splits one pass's budget across the states; the remainder goes
// to the first states (limit=50 over 7 states → 8/7/7/7/7/7/7, not 7*7=49). A limit
// below the number of states still takes one row per state: the point is to keep every
// state visible, and that small overrun is the documented old behaviour.
func advanceStateQuota(limit, index, states int) int {
	if limit <= 0 {
		return 0 // unlimited
	}
	base := limit / states
	if base < 1 {
		return 1
	}
	if index < limit%states {
		return base + 1
	}
	return base
}

// selectAdvanceWindow picks the next rotation window from titles (ordered by tmdb_id)
// and returns the cursor for the following pass. quota <= 0 means "all rows".
// roundSeed > 0 is used only when this Engine has not selected the state yet, so a
// fresh process starts at a rotating offset instead of the head.
func selectAdvanceWindow(titles []registry.Title, cursor advanceCursor, roundSeed, quota int) (
	picked []registry.Title, next advanceCursor, wrapped bool,
) {
	total := len(titles)
	if total == 0 {
		return nil, advanceCursor{}, false
	}
	start := 0
	switch {
	case cursor.seen:
		start = total // no id after the cursor -> wrap to the head
		for i, title := range titles {
			if title.TMDBID > cursor.afterID {
				start = i
				break
			}
		}
	case roundSeed > 0 && quota > 0:
		start = (roundSeed * quota) % total
	}
	if start >= total {
		start = 0
		wrapped = true
	}
	count := total
	if quota > 0 && quota < total {
		count = quota
	}
	picked = make([]registry.Title, 0, count)
	for i := 0; i < count; i++ {
		index := start + i
		if index >= total {
			index -= total
			wrapped = true
		}
		picked = append(picked, titles[index])
	}
	next = advanceCursor{afterID: picked[len(picked)-1].TMDBID, seen: true}
	return picked, next, wrapped
}

// AdvanceAll scans every unfinished title once and advances each by one step. The
// title list is snapshotted before any transition, so a title that moves into a
// later state is not picked up again by the same call (Advance is one step by
// contract). Titles are processed one at a time (SQLite has a single writer), but a
// failure on one never stops the rest: its blocked Step is recorded and the loop
// continues.
//
// limit is shared fairly across states, not filled from Discovered downwards — in
// state order a discovery backlog would hide every Matched/Sourced row and nothing
// could ever reach Available. The selected window rotates per state
// (advanceCursor): a fixed head would let one transient failure keep a row
// permanently out of reach. Each pass continues after the last visited tmdb_id and
// wraps; AdvanceStats reports Picked/Deferred/Cursor so the selection is
// explainable. AdvanceAll is the compatibility wrapper without those stats.
func (e *Engine) AdvanceAll(ctx context.Context, limit int) ([]Step, error) {
	steps, _, err := e.AdvanceAllWithStats(ctx, limit)
	return steps, err
}

// AdvanceAllWithStats is AdvanceAll plus the sampling summary of the pass.
func (e *Engine) AdvanceAllWithStats(ctx context.Context, limit int) ([]Step, AdvanceStats, error) {
	return e.AdvanceAllWithMatchLimit(ctx, limit, 0)
}

// AdvanceAllWithMatchLimit also caps the Discovered window at matchLimit rows.
// A zero match limit leaves the state's share of the pass budget unchanged.
func (e *Engine) AdvanceAllWithMatchLimit(ctx context.Context, limit, matchLimit int) ([]Step, AdvanceStats, error) {
	stats := AdvanceStats{Limit: limit}
	if e == nil || e.store == nil {
		return nil, stats, ErrNoStore
	}

	states := []registry.State{
		registry.StateDiscovered,
		registry.StateMatched,
		registry.StateSourced,
		registry.StateMaterialized,
		registry.StateAvailable,
		registry.StateWatching,
		registry.StateStale,
	}
	// Failed is intentionally omitted: it is a side branch and retrying it needs an
	// explicit target state, which no configuration defines.
	if limit > 0 {
		stats.PerState = limit / len(states)
	}
	if e.advanceCursors == nil {
		e.advanceCursors = make(map[registry.State]advanceCursor)
	}
	roundSeed := e.advanceRoundSeedValue(ctx)

	type entry struct {
		state registry.State
		title registry.Title
	}
	var entries []entry
	for index, state := range states {
		// Load the whole state, not just the head: the rotated window may start
		// anywhere, and Total is what makes Deferred meaningful. The registry is
		// a local SQLite file and a state holds at most a few thousand rows; the
		// expensive part (one TMDB/source call per title) stays bounded by quota.
		titles, err := e.store.ListTitlesByState(ctx, state, 0)
		if err != nil {
			return nil, stats, fmt.Errorf("advance all: list %s titles: %w", state, err)
		}
		quota := advanceStateQuota(limit, index, len(states))
		if state == registry.StateDiscovered && matchLimit > 0 && (quota == 0 || quota > matchLimit) {
			quota = matchLimit
		}
		picked, next, wrapped := selectAdvanceWindow(titles, e.advanceCursors[state], roundSeed, quota)
		e.advanceCursors[state] = next

		stateStat := AdvanceStateStat{
			State:   state,
			Quota:   quota,
			Total:   len(titles),
			Picked:  len(picked),
			Cursor:  next.afterID,
			Wrapped: wrapped,
		}
		if len(picked) > 0 {
			stateStat.Deferred = len(titles) - len(picked)
		}
		stats.States = append(stats.States, stateStat)
		stats.QuotaPerState = append(stats.QuotaPerState, quota)
		stats.Visited += len(picked)
		stats.Deferred += stateStat.Deferred
		for _, title := range picked {
			entries = append(entries, entry{state: state, title: title})
		}
	}

	steps := make([]Step, 0, len(entries))
	for _, item := range entries {
		if err := ctx.Err(); err != nil {
			return steps, stats, err
		}
		step, _ := e.Advance(ctx, item.title.TMDBID)
		if step == nil {
			step = blockedStep(item.title.TMDBID, item.state, ActionNoop, "advance",
				fmt.Errorf("advance title %d returned no step", item.title.TMDBID))
		}
		steps = append(steps, *step)
	}
	return steps, stats, nil
}

// transition is the single gateway to store.TransitionTitle. It checks
// registry.ValidTransition first, so an illegal edge is reported without ever
// being attempted, and it never writes state itself.
func (e *Engine) transition(ctx context.Context, title *registry.Title, to registry.State, action, detail string) *Step {
	step := &Step{
		TMDBID: title.TMDBID,
		From:   title.State,
		To:     to,
		Action: action,
		Detail: detail,
	}
	if title.State == to {
		step.Action = ActionNoop
		return step
	}
	if !registry.ValidTransition(title.State, to) {
		step.Action = ActionBlocked
		step.To = title.State
		step.Err = fmt.Errorf("title %d: %s → %s: %w",
			title.TMDBID, title.State, to, store.ErrInvalidTransition)
		return step
	}
	var eventID int64
	var err error
	if capable, ok := e.store.(transitionEventStore); ok {
		eventID, err = capable.TransitionTitleWithEvent(ctx, title.TMDBID, to)
	} else {
		err = e.store.TransitionTitle(ctx, title.TMDBID, to)
	}
	if err != nil {
		step.Action = ActionBlocked
		step.To = title.State
		step.Err = fmt.Errorf("transition title %d %s → %s: %w",
			title.TMDBID, title.State, to, err)
		return step
	}
	if err := e.deliver(ctx, eventID, title.TMDBID, title.State, to); err != nil {
		step.DeliveryError = fmt.Sprintf("event delivery failed (transition committed): %v", err)
	}
	title.State = to
	return step
}

// transitionPayload is the JSON body of a title.<state> event. It must stay
// byte-identical to store.transitionPayload: the delivery layer matches an
// event to a stored row by topic + tmdb_id, and consumers parse both streams
// with the same struct.
type transitionPayload struct {
	TMDBID int64  `json:"tmdb_id"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// deliver hands one already-persisted transition to the event sink. A sink failure
// never turns a successful transition into a failed step: the event row is durable, and
// the only expected error (ErrClosed during shutdown) must not make a state change look
// failed. The error is returned, not discarded: the caller records it on the step so a
// real delivery failure stays visible in the round's report.
func (e *Engine) deliver(ctx context.Context, eventID, tmdbID int64, from, to registry.State) error {
	if e.events == nil {
		return nil
	}
	events_ := events.Event{
		ID:      eventID,
		At:      e.now().Unix(),
		Topic:   to.TitleTopic(),
		Payload: transitionPayload{TMDBID: tmdbID, From: from.String(), To: to.String()},
	}
	err := e.events.EmitDelivered(ctx, events_)
	if errors.Is(err, events.ErrClosed) {
		// Shutdown: the bus is closing by design, delivery is best-effort and
		// the event rows stay durable. Recording this would make every closing
		// round look like it lost events.
		return nil
	}
	return err
}

// loadUserState is the nil-safe user state reader.
func (e *Engine) loadUserState(ctx context.Context, tmdbID int64) (registry.UserState, bool, error) {
	if e.userStates == nil {
		return registry.UserState{}, false, nil
	}
	return e.userStates.GetUserState(ctx, tmdbID)
}

// userStore returns the configured user state store (possibly nil).
func (e *Engine) userStore() UserStateStore { return e.userStates }

// pruneEnabled reports whether lifecycle.prune.enabled is true. A missing
// prune block is equivalent to disabled (rules.DefaultPruneEnabled).
func (e *Engine) pruneEnabled() bool {
	if e == nil || e.rules == nil {
		return false
	}
	set := e.rules.Rules()
	return set.Lifecycle.Prune != nil && set.Lifecycle.Prune.Enabled
}

// routeResolution is the routing policy resolved for one title by one step.
type routeResolution struct {
	Decision  rules.RouteDecision
	Favorited bool
	// Note explains a degraded resolution: the rule files could not be re-read
	// (a human is mid-edit), so the previous snapshot stayed active.
	Note string
}

// routeDecision resolves the policy a step acts on, from disk. The re-read is mandatory,
// not a cache refresh: titles are retried across rounds, every external side effect must
// be authorized by the rules effective now (not at process start), and `rk serve` runs for
// weeks — a rules.yaml edit must take effect without a restart.
//
// A failed re-read is not an error for streaming: internal/rules.Reload keeps the previous
// snapshot mid-edit and the note says so. But it may only serve a stream — a copy/download
// that writes into the library (and can delete the cloud source) fails closed with its own
// reason instead of inheriting the stale grant.
func (e *Engine) routeDecision(ctx context.Context, title *registry.Title) (routeResolution, string, error) {
	note := ""
	unverified := false
	if e.rules != nil {
		if err := e.rules.Reload(); err != nil {
			unverified = true
			note = fmt.Sprintf("rules reload failed, the previous snapshot serves streams only and disk landing stays closed: %v", err)
		}
	}

	user, found, err := e.loadUserState(ctx, title.TMDBID)
	if err != nil {
		return routeResolution{}, note, fmt.Errorf("load user state for routing: %w", err)
	}
	favorited := found && user.Favorited != nil && *user.Favorited

	// No rule engine means no policy: stream only. A download permission cannot
	// exist without the document that grants it.
	decision := rules.RouteDecision{Action: rules.ActionStream, RuleIndex: -1, Denial: rules.DenialPermissionOff}
	if e.rules != nil {
		decision = e.rules.RouteFor(title, favorited, rules.RouteAuto)
	}
	if unverified {
		decision = decision.FailClosedForLanding()
	}
	return routeResolution{Decision: decision, Favorited: favorited, Note: note}, note, nil
}

// blockedStep builds a consistent blocked Step.
func blockedStep(tmdbID int64, from registry.State, action, detail string, err error) *Step {
	return blockedStepReason(tmdbID, from, action, detail, err, ReasonFailed)
}

// blockedWith is a blocked step whose Detail is the error text: the new
// dispositions (permission / quality / channel support) are only useful if the
// explanation is in the step log, not just in the separate error list.
func blockedWith(tmdbID int64, from registry.State, action, reason string, err error) *Step {
	step := blockedStepReason(tmdbID, from, action, "", err, reason)
	if err != nil {
		step.Detail = err.Error()
	}
	return step
}

// blockedStepReason is blockedStep plus the disposition the round reports.
func blockedStepReason(tmdbID int64, from registry.State, action, detail string, err error, reason string) *Step {
	return &Step{
		TMDBID: tmdbID,
		From:   from,
		To:     from,
		Action: ActionBlocked,
		Detail: firstNonEmpty(detail, "blocked"),
		Err:    err,
		Reason: reason,
	}
}

func titleName(title *registry.Title) string {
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

func titleYear(title *registry.Title) int {
	if title == nil || title.Year == nil {
		return 0
	}
	return *title.Year
}

func kindsOrNone(kinds []string) string {
	if len(kinds) == 0 {
		return "no candidates"
	}
	return strings.Join(kinds, ",")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func int64Ptr(v int64) *int64    { return &v }
func intPtr(v int) *int          { return &v }
func boolPtr(v bool) *bool       { return &v }
func stringPtr(v string) *string { return &v }
