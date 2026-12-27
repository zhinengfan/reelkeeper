// Package download plans and advances explicit local-save intents one bounded
// step at a time. The state machine is downloader-neutral; qBittorrent facts
// enter only through adapters and are persisted as attempt facts.
package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

var (
	ErrUnsupported      = errors.New("download: unsupported by this acceptance gate")
	ErrCapacity         = errors.New("download: insufficient capacity")
	ErrAuthorization    = errors.New("download: authorization withdrawn or stale")
	ErrNoCandidate      = errors.New("download: no eligible candidate")
	ErrUnknownHash      = errors.New("download: candidate infohash is unknown")
	ErrExternalConflict = errors.New("download: external task identity does not match")
	ErrInvalidFile      = errors.New("download: torrent file is not an exact single-episode candidate")
	ErrVerification     = errors.New("download: verification failed")
)

// Policy is the single rules.yaml source. Implementations must return the
// effective DownloadRules; rules.Engine satisfies this interface.
type Policy interface {
	rules.DownloadPolicy
	CurrentPolicy() (rules.DownloadPolicy, error)
}

// Store is the persistence seam. *store.Store is the production implementation.
// The executor keeps transactions short and never invokes adapter/file/tool
// operations while a Store transaction is open.
type Store interface {
	CheckDispatch() error
	IsFavorited(context.Context, int64) (bool, error)
	DecideEpisodeSave(context.Context, registry.EpisodeKey) (registry.SaveDecision, error)
	DeliveryExclusions(context.Context, registry.DownloadJob, int, int) (map[string]string, error)
	DeliveryOrigin(context.Context, registry.DeliveryStep) (string, string, error)
	DeliveryStep(context.Context, int64, string) (registry.DeliveryStep, error)
	AdvanceDelivery(context.Context, registry.DeliveryStep, int64, string, string, string, int64) (registry.DeliveryStep, error)
	CheckJobSaveGrant(context.Context, registry.DownloadJob, string) (registry.SaveDecision, error)
	CheckJobRetry(context.Context, registry.DownloadJob) (registry.SaveDecision, error)
	ListSaveIntents(context.Context, int64, bool) ([]registry.LocalSaveIntent, error)
	GetSaveIntent(context.Context, int64) (registry.LocalSaveIntent, error)
	GetTitle(context.Context, int64) (*registry.Title, error)
	ListAliasesByTitle(context.Context, int64) ([]store.AliasRef, error)
	GetEpisode(context.Context, int64, int, int) (registry.Episode, error)
	ListEpisodes(context.Context, int64, int, int) ([]registry.Episode, error)
	ListAllEpisodes(context.Context, int64, int) ([]registry.Episode, error)
	ListExclusions(context.Context, int64, bool) ([]registry.LocalSaveExclusion, error)
	ListWithdrawals(context.Context, int64) ([]registry.Withdrawal, error)
	ListArtifactsFiltered(context.Context, store.ArtifactFilter) ([]registry.Artifact, error)
	GetArtifact(context.Context, int64) (*registry.Artifact, error)
	ListJobs(context.Context, store.JobFilter) ([]registry.DownloadJob, error)
	GetJob(context.Context, int64) (registry.DownloadJob, error)
	CreateJob(context.Context, registry.DownloadJob) (registry.DownloadJob, error)
	CreateAgentJob(context.Context, registry.DownloadJob) (registry.DownloadJob, error)
	TransitionJob(context.Context, int64, int64, registry.JobState, registry.JobTransition) (registry.DownloadJob, error)
	AppendEvent(context.Context, string, any) error
	AppendDownloadPlan(context.Context, string, any) error
	AppendDownloadSearch(context.Context, string, any, any) error
	RecordClosedProbe(context.Context, registry.DownloadAttempt, int64, bool) error
	RecordWithdrawalProbe(context.Context, registry.DownloadAttempt, int64) error
	UnresolvedSubmissions(context.Context, bool) ([]int64, error)
	ListAttempts(context.Context, int64) ([]registry.DownloadAttempt, error)
	ListManagedTorrentSubmissions(context.Context, string, string, string) ([]store.TorrentSubmission, error)
	GetDownloadTorrentByIdentity(context.Context, string, string, string) (registry.DownloadTorrent, error)
	CheckTorrentInstance(context.Context, string, string) error
	RejectedDownloads(context.Context, int64, int) ([]store.RejectedDownload, error)
	TorrentBindings(context.Context, registry.DownloadTorrent) ([]store.TorrentBinding, error)
	SetTorrentSelection(context.Context, registry.DownloadTorrent, string, string) error
	DownloadReservations(context.Context, string, string, string) (int64, int64, error)
	PendingSelections(context.Context, string, string, int) ([]string, error)
	FinishSelection(context.Context, registry.DownloadTorrent) error
	GetAttempt(context.Context, int64) (registry.DownloadAttempt, error)
	CreateDownloadSubmissions(context.Context, []store.DownloadSubmission) ([]store.SubmittedEpisode, error)
	MarkAttemptSubmitted(context.Context, int64, string) (registry.DownloadAttempt, error)
	RevertUnsentDownloadSubmission(context.Context, registry.DownloadAttempt) error
	ConfirmDownloadSubmission(context.Context, int64, string, *string, *string, *string, int64) (registry.DownloadAttempt, error)
	MarkDownloadUnknown(context.Context, int64, int64, string) (registry.DownloadAttempt, error)
	UpdateDownloadObservation(context.Context, int64, *string, *string, *string, int64, *int64, int64) (registry.DownloadAttempt, error)
	UpsertAttemptEpisode(context.Context, registry.DownloadAttemptEpisode) error
	ListAttemptEpisodes(context.Context, int64) ([]registry.DownloadAttemptEpisode, error)
	ListIngests(context.Context, store.IngestFilter) ([]registry.LibraryIngest, error)
	GetIngest(context.Context, int64) (registry.LibraryIngest, error)
	PrepareIngest(context.Context, registry.LibraryIngest) (registry.LibraryIngest, error)
	TransitionIngest(context.Context, int64, int64, registry.IngestState, string) (registry.LibraryIngest, error)
	RollbackIngest(context.Context, int64, int64, string) (registry.LibraryIngest, error)
	CommitDownloadIngest(context.Context, int64, int64) (registry.LibraryIngest, error)
	MarkIngestCleaned(context.Context, int64, int64, int64) (registry.LibraryIngest, error)
	MarkIngestScanNotified(context.Context, int64, int64, int64) (registry.LibraryIngest, error)
}

// Capabilities describes optional adapter operations. Delete is deliberately
// absent from the interface and false for the BT adapter: qB tasks/data are
// retained and continue seeding.
type Capabilities struct {
	Search        bool
	Hydrate       bool
	Submit        bool
	Inspect       bool
	ListFiles     bool
	Cancel        bool
	Delete        bool
	ExternalReuse bool
}

type ExternalHandle struct {
	InstanceID string `json:"instance_id"`
	ID         string `json:"id"`
}

type ExternalState struct {
	Handle       ExternalHandle `json:"handle"`
	State        string         `json:"state"`
	SavePath     string         `json:"save_path"`
	Category     string         `json:"category"`
	Tags         []string       `json:"tags,omitempty"`
	Size         int64          `json:"size"`
	Downloaded   int64          `json:"downloaded"`
	Progress     float64        `json:"progress"`
	Complete     bool           `json:"complete"`
	Error        string         `json:"error,omitempty"`
	LastActivity int64          `json:"last_activity,omitempty"`
}

type ExternalFile struct {
	Index     int     `json:"index"`
	Name      string  `json:"name"`
	Size      int64   `json:"size"`
	Completed int64   `json:"completed"`
	Progress  float64 `json:"progress"`
	Priority  int     `json:"priority"`
}

type SearchQuery struct {
	Receipt       func(string, bt.SearchResult) `json:"-"`
	Attempt       int                           `json:"attempt,omitempty"`
	BySeason      bool                          `json:"by_season,omitempty"`
	Observe       func(string, int, error)      `json:"-"`
	Titles        []string                      `json:"titles"`
	MediaType     string                        `json:"media_type"`
	Season        int                           `json:"season"`
	Episode       int                           `json:"episode"`
	TargetQuality string                        `json:"target_quality"`
}

type Candidate struct {
	Imported      bool              `json:"imported,omitempty"`
	Provider      string            `json:"provider,omitempty"`
	Manifest      bool              `json:"manifest,omitempty"`
	Selective     bool              `json:"selective,omitempty"`
	Title         string            `json:"title"`
	Indexer       string            `json:"indexer,omitempty"`
	GUID          string            `json:"guid,omitempty"`
	MediaType     string            `json:"media_type,omitempty"`
	Quality       string            `json:"quality,omitempty"`
	Size          int64             `json:"size"`
	Seeders       int               `json:"seeders"`
	ExternalID    string            `json:"external_id,omitempty"`
	PayloadKind   string            `json:"payload_kind,omitempty"`
	PayloadSHA256 string            `json:"payload_sha256,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`

	// Payload is transient until the private payload store has written it. It
	// is excluded from the durable candidate snapshot.
	Payload []byte `json:"-"`
}

// Prowlarr GUIDs may themselves be private download URLs or magnets.
func (c Candidate) Snapshot() (string, error) {
	c.GUID, c.Attributes, c.Payload = "", nil, nil
	c.Indexer = decision.DisplayName(c.Indexer)
	body, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("download: marshal candidate: %w", err)
	}
	return string(body), nil
}

type SubmitRequest struct {
	Stopped       bool           `json:"stopped,omitempty"`
	Handle        ExternalHandle `json:"handle"`
	Payload       []byte         `json:"-"`
	PayloadKind   string         `json:"payload_kind"`
	PayloadSHA256 string         `json:"payload_sha256"`
	SavePath      string         `json:"save_path"`
	Category      string         `json:"category"`
	Tags          []string       `json:"tags,omitempty"`
}

// FileSelector is needed only for downloads bound to a verified manifest.
type FileSelector interface {
	SelectionSupported(context.Context) (bool, error)
	SetFilePriority(context.Context, ExternalHandle, []int, int) error
	Start(context.Context, ExternalHandle) error
	Stop(context.Context, ExternalHandle) error
}

type BTIndexer interface {
	Search(context.Context, SearchQuery) ([]Candidate, error)
	Hydrate(context.Context, *Candidate) error
}

type BTDownloader interface {
	Kind() string
	InstanceID() string
	Capabilities() Capabilities
	Submit(context.Context, SubmitRequest) error
	Inspect(context.Context, ExternalHandle) (ExternalState, bool, error)
	ListFiles(context.Context, ExternalHandle) ([]ExternalFile, error)
	Cancel(context.Context, ExternalHandle) error
}

type StoredPayload struct {
	Ref    string `json:"ref"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type PayloadStore interface {
	Put(context.Context, string, []byte) (StoredPayload, error)
	Read(context.Context, string, string) ([]byte, error)
	Remove(context.Context, string) error
}

type CapacityPolicy struct {
	RequiredFreeBytes int64 `json:"required_free_bytes"`
}

type CapacityResult struct {
	Path          string `json:"path"`
	FreeBytes     int64  `json:"free_bytes"`
	RequiredBytes int64  `json:"required_bytes"`
	Sufficient    bool   `json:"sufficient"`
}

type CapacityChecker interface {
	Check(context.Context, string, CapacityPolicy) (CapacityResult, error)
}

type VerifyPolicy struct {
	Probe               string        `json:"probe"`
	Decode              string        `json:"decode"`
	Hash                string        `json:"hash"`
	EnforceQualityFloor bool          `json:"enforce_quality_floor"`
	MinWidth            int           `json:"min_width"`
	MinHeight           int           `json:"min_height"`
	ResolutionTolerance float64       `json:"resolution_tolerance"`
	TargetQuality       string        `json:"target_quality"`
	MinQuality          string        `json:"min_quality,omitempty"`
	ExpectedBytes       int64         `json:"expected_bytes,omitempty"`
	MinDuration         time.Duration `json:"min_duration"`
	ExpectedDuration    time.Duration `json:"expected_duration,omitempty"`
	DurationTolerance   float64       `json:"duration_tolerance"`
	ExpectedSHA256      string        `json:"expected_sha256"`

	// Resolved floors already include the original and current tolerances.
	floorResolved bool
}

type Verification struct {
	Complete       bool          `json:"complete"`
	Container      string        `json:"container,omitempty"`
	Duration       time.Duration `json:"duration"`
	Width          int           `json:"width"`
	Height         int           `json:"height"`
	VideoStreams   int           `json:"video_streams"`
	AudioStreams   int           `json:"audio_streams"`
	DecodedFrames  int           `json:"decoded_frames"`
	Bytes          int64         `json:"bytes"`
	SHA256         string        `json:"sha256"`
	ProbeVersion   string        `json:"probe_version,omitempty"`
	DecoderVersion string        `json:"decoder_version,omitempty"`
}

type Verifier interface {
	Verify(context.Context, string, VerifyPolicy) (Verification, error)
}

type PreparedFile = libraryfile.PreparedFile
type PublishedFile = libraryfile.PublishedFile

type Library interface {
	ExpectedPath(*registry.Title, int, int, string, string) (string, error)
	Publish(context.Context, string, string, PreparedFile) (PublishedFile, error)
}

type ScanNotifier interface {
	Notify(context.Context, string) error
}

type LockManager interface {
	LockScheduler(context.Context) (func(), error)
	LockWork(context.Context, string) (func(), error)
	LockLibrary(context.Context) (func(), error)
}

type Hooks interface {
	Boundary(context.Context, string, map[string]any) error
}

type Config struct {
	ObserveIndex  func(string, bt.SearchResult)
	Location      *time.Location
	RefreshDates  func(context.Context, int64, int) string
	Policy        Policy
	Store         Store
	Adapter       BTDownloader
	Drives        []Drive
	SearchShares  ShareSearch
	Indexer       BTIndexer
	Instances     map[string]Instance
	Identity      string
	LegacyDefault bool
	Payloads      PayloadStore
	Capacity      CapacityChecker
	Verifier      Verifier
	Library       Library
	ScanNotifier  ScanNotifier
	Locks         LockManager

	MediaRoot         string
	PrivateDir        string
	StagingDir        string
	LockDir           string
	SavePath          string
	Category          string
	AdapterKind       string
	AdapterInstanceID string
	FFprobePath       string
	FFMpegPath        string
	Now               func() time.Time
	Hooks             Hooks
	// Logger receives one structured line per job state transition (minimal
	// observability). nil keeps the runner silent; the production wiring
	// installs the process-wide logger.
	Logger *rklog.Logger
}

type PlanReport struct {
	Now        int64                  `json:"now"`
	Considered int                    `json:"considered"`
	Created    []registry.DownloadJob `json:"created"`
	Waiting    []PlanWait             `json:"waiting"`
	Skipped    []PlanSkip             `json:"skipped"`
	Errors     []string               `json:"errors"`
}

type PlanWait struct {
	TMDBID  int64  `json:"tmdb_id"`
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	JobID   int64  `json:"job_id,omitempty"`
	Reason  string `json:"reason"`
	Detail  string `json:"detail,omitempty"`
}

type PlanSkip struct {
	TargetQuality string `json:"target_quality,omitempty"`
	MinQuality    string `json:"min_quality,omitempty"`
	LocalQuality  string `json:"local_quality,omitempty"`
	TMDBID        int64  `json:"tmdb_id"`
	Season        int    `json:"season"`
	Episode       int    `json:"episode"`
	Scope         string `json:"scope,omitempty"`
	Reason        string `json:"reason"`
	Detail        string `json:"detail,omitempty"`
}

type JobStep struct {
	JobID  int64             `json:"job_id"`
	From   registry.JobState `json:"from"`
	To     registry.JobState `json:"to"`
	Reason string            `json:"reason,omitempty"`
}

type RunReport struct {
	Advanced int       `json:"advanced"`
	Steps    []JobStep `json:"steps"`
	Errors   []string  `json:"errors"`
}

type RecoveryReport struct {
	Ingests    int      `json:"ingests"`
	Reconciled int      `json:"reconciled"`
	Errors     []string `json:"errors"`
}

// Planner and Executor are the production-shaped entry points.
type Planner interface {
	Plan(context.Context, time.Time) (PlanReport, error)
}
type Executor interface {
	RunDue(context.Context, int) (RunReport, error)
	Recover(context.Context) (RecoveryReport, error)
	Cancel(context.Context, int64, int64) (registry.DownloadJob, error)
}

func qualityTag(quality string) string {
	q := strings.ToLower(strings.TrimSpace(quality))
	switch q {
	case "2160p", "4k", "uhd":
		return ".4K"
	case "1080p", "1080i", "fhd":
		return ".1080p"
	case "720p", "720i", "hd":
		return ".720p"
	case "480p", "sd":
		return ".480p"
	default:
		return ""
	}
}

func sortCandidates(candidates []Candidate, quality rules.QualityPolicy) {
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		lr, rr := quality.Priority(left.Quality), quality.Priority(right.Quality)
		if lr != rr {
			return lr > rr
		}
		if left.Seeders != right.Seeders {
			return left.Seeders > right.Seeders
		}
		if left.Size != right.Size {
			return left.Size < right.Size
		}
		if left.Title != right.Title {
			return left.Title < right.Title
		}
		return left.GUID < right.GUID
	})
}
