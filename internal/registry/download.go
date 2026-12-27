package registry

import (
	"errors"
	"fmt"
	"strings"
)

// Download job states. A job moves through one bounded step at a time; waiting
// is a resumable pause and failed is an operator decision, while completed and
// canceled close the coordinate.
type JobState string

const (
	JobRequested   JobState = "requested"
	JobSearching   JobState = "searching"
	JobQueued      JobState = "queued"
	JobDownloading JobState = "downloading"
	JobVerifying   JobState = "verifying"
	JobIngesting   JobState = "ingesting"
	JobCompleted   JobState = "completed"
	JobWaiting     JobState = "waiting"
	JobFailed      JobState = "failed"
	JobCanceled    JobState = "canceled"
)

var knownJobStates = map[JobState]struct{}{
	JobRequested:   {},
	JobSearching:   {},
	JobQueued:      {},
	JobDownloading: {},
	JobVerifying:   {},
	JobIngesting:   {},
	JobCompleted:   {},
	JobWaiting:     {},
	JobFailed:      {},
	JobCanceled:    {},
}

// jobForward is the main line from synthesis §4. Waiting, failed and canceled
// are side branches handled by ValidJobTransition.
var jobForward = map[JobState][]JobState{
	JobRequested:   {JobSearching},
	JobSearching:   {JobQueued},
	JobQueued:      {JobDownloading},
	JobDownloading: {JobVerifying},
	JobVerifying:   {JobIngesting},
	JobIngesting:   {JobCompleted},
}

// Terminal reports a state with no outgoing edge at all.
func (s JobState) Terminal() bool {
	return s == JobCompleted || s == JobCanceled
}

// ClosesCoordinate reports a state that no longer participates in the active
// uniqueness index. Failed is included because a failed job is an operator
// decision, not an in-flight duplicate.
func (s JobState) ClosesCoordinate() bool {
	return s == JobCompleted || s == JobFailed || s == JobCanceled
}

// ValidJobResumeState reports a state a waiting job may resume into.
func ValidJobResumeState(s JobState) bool {
	switch s {
	case JobRequested, JobSearching, JobQueued, JobDownloading, JobVerifying, JobIngesting:
		return true
	default:
		return false
	}
}

// ValidJobTransition reports whether from -> to is a legal job transition.
func ValidJobTransition(from, to JobState) bool {
	if _, ok := knownJobStates[from]; !ok {
		return false
	}
	if _, ok := knownJobStates[to]; !ok {
		return false
	}
	if from == to || from.Terminal() {
		return false
	}
	if from == JobFailed {
		return to == JobRequested || to == JobCanceled
	}
	if to == JobWaiting {
		return ValidJobResumeState(from)
	}
	if from == JobWaiting {
		return ValidJobResumeState(to) || to == JobFailed || to == JobCanceled
	}
	if to == JobFailed || to == JobCanceled {
		return true
	}
	for _, next := range jobForward[from] {
		if next == to {
			return true
		}
	}
	return false
}

// JobTransition carries the evidence a job transition needs. Empty/nil values
// mean "not set"; the store enforces the waiting evidence invariant.
type JobTransition struct {
	StepFailed      bool
	PanCursor       string
	RejectedAttempt int64
	MeasuredQuality string
	MeasuredWidth   int
	MeasuredHeight  int
	ResumeState     JobState
	WaitReason      string
	NextAttemptAt   *int64
	ErrorClass      string
	ErrorDetail     string
	AttemptNo       *int
	FinishedAt      *int64
}

// JobAuthorization records why a job exists. "intent" jobs are planner-created
// from a persisted local_save_intent and keep the automatic gates (including
// download.auto). "manual" jobs are the one-shot authorization of an explicit
// command such as `rk episode fetch --source bt`; they carry no save intent and
// must never create one, but still pass the same route/withdrawal/exclusion/
// local/capacity/quality/verification/publication gates.
type JobAuthorization string

const (
	JobAuthorizationIntent JobAuthorization = "intent"
	JobAuthorizationManual JobAuthorization = "manual"
)

const (
	PausedByAgent      = "agent_paused"
	SubmissionReview   = "submission_review"
	VerificationReview = "verification_review"
)

func (j DownloadJob) Paused() bool {
	if j.State != JobWaiting || j.WaitReason == nil || j.ResumeState == nil {
		return false
	}
	switch *j.WaitReason {
	case PausedByAgent, SubmissionReview, VerificationReview:
		return true
	}
	return false
}

func (j DownloadJob) ValidGrant() bool {
	switch j.Authorization {
	case JobAuthorizationManual:
		return j.IntentID == nil && j.IntentRevision == nil
	case JobAuthorizationIntent:
		return j.IntentID != nil && j.IntentRevision != nil
	}
	return false
}

// DownloadJob records the quality policy chosen for one episode. TargetQuality
// is the preference. MinWidth and MinHeight include the effective probe floor.
// Historical terminal rows remain so a new generation is never mistaken for an
// overwrite.
type DownloadJob struct {
	StepFailures   int              `db:"step_failures" json:"-"`
	PanCursor      string           `db:"pan_cursor" json:"-"`
	Route          string           `db:"route" json:"-"`
	ID             int64            `db:"id"`
	IdemKey        string           `db:"idem_key"`
	MediaType      string           `db:"media_type"`
	TMDBID         int64            `db:"tmdb_id"`
	Season         *int             `db:"season"`
	Episode        *int             `db:"episode"`
	TargetQuality  string           `db:"target_quality"`
	UpgradeFrom    *int64           `db:"upgrade_from"` // Previous committed ingest, never a filename guess.
	State          JobState         `db:"state"`
	Version        int64            `db:"version"`
	IntentID       *int64           `db:"intent_id"`
	IntentRevision *int64           `db:"intent_revision"`
	AttemptNo      int              `db:"attempt_no"`
	NextAttemptAt  *int64           `db:"next_attempt_at"`
	ResumeState    *string          `db:"resume_state"`
	WaitReason     *string          `db:"wait_reason"`
	ErrorClass     *string          `db:"error_class"`
	ErrorDetail    *string          `db:"error_detail"`
	Authorization  JobAuthorization `db:"authorization"`
	CreatedAt      int64            `db:"created_at"`
	UpdatedAt      int64            `db:"updated_at"`
	FinishedAt     *int64           `db:"finished_at"`

	MinQuality      string `db:"min_quality"`
	QualityUpgrade  string `db:"quality_upgrade"`
	QualityRevision string `db:"quality_revision"`
	MinWidth        int    `db:"min_width"`
	MinHeight       int    `db:"min_height"`
	LegacyQuality   bool   `db:"legacy_quality"`
}

// ValidDownloadJob checks the coordinate shape and enumerated values before a
// row reaches the database.
func ValidDownloadJob(j *DownloadJob) error {
	if j == nil {
		return errors.New("download job: nil row")
	}
	if j.TMDBID <= 0 {
		return fmt.Errorf("download job: tmdb_id must be > 0, got %d", j.TMDBID)
	}
	if err := validMediaType(j.MediaType); err != nil {
		return fmt.Errorf("download job: %w", err)
	}
	switch j.MediaType {
	case "tv":
		if j.Season == nil || j.Episode == nil || *j.Season <= 0 || *j.Episode <= 0 {
			return errors.New("download job: a tv job requires season/episode > 0")
		}
	case "movie":
		if j.Season != nil || j.Episode != nil {
			return errors.New("download job: a movie job must not carry season/episode")
		}
	}
	if strings.TrimSpace(j.TargetQuality) == "" {
		return errors.New("download job: target_quality is required")
	}
	if _, ok := knownJobStates[j.State]; !ok {
		return fmt.Errorf("download job: unknown state %q", j.State)
	}
	if !j.ValidGrant() {
		return fmt.Errorf("download job: invalid authorization %q or intent identity", j.Authorization)
	}
	if j.Version < 0 {
		return fmt.Errorf("download job: version must not be negative, got %d", j.Version)
	}
	return nil
}

// Attempt submission states describe the local side of a downloader submission.
// The downloader's own vocabulary belongs in external_state, never here.
const (
	SubmissionPending   = "pending"
	SubmissionSubmitted = "submitted"
	SubmissionConfirmed = "confirmed"
	SubmissionUnknown   = "unknown"
	SubmissionFailed    = "failed"
)

var submissionStates = map[string]struct{}{
	SubmissionPending:   {},
	SubmissionSubmitted: {},
	SubmissionConfirmed: {},
	SubmissionUnknown:   {},
	SubmissionFailed:    {},
}

// DownloadAttempt is one candidate/one submission. Downloader-specific facts
// live here; the job state machine never branches on them.
type DownloadAttempt struct {
	Rechecks             int     `db:"rechecks"`
	ID                   int64   `db:"id"`
	JobID                int64   `db:"job_id"`
	Generation           int     `db:"generation"`
	CandidateSnapshot    *string `db:"candidate_snapshot"`
	ProwlarrGUID         *string `db:"prowlarr_guid"`
	PayloadRef           *string `db:"payload_ref"`
	PayloadSHA256        *string `db:"payload_sha256"`
	DownloaderKind       string  `db:"downloader_kind"`
	DownloaderInstanceID string  `db:"downloader_instance_id"`
	ExternalID           *string `db:"external_id"`
	ExternalState        *string `db:"external_state"`
	SavePath             *string `db:"save_path"`
	Tags                 *string `db:"tags"`
	Category             *string `db:"category"`
	SubmissionState      string  `db:"submission_state"`
	SubmittedAt          *int64  `db:"submitted_at"`
	SubmitCount          int     `db:"submit_count"`
	LastSeenAt           *int64  `db:"last_seen_at"`
	StallSince           *int64  `db:"stall_since"`
	LastDownloaded       int64   `db:"last_downloaded"`
	FailureClass         *string `db:"failure_class"`
	CreatedAt            int64   `db:"created_at"`
	UpdatedAt            int64   `db:"updated_at"`
}

// ValidDownloadAttempt checks identity and the submission vocabulary.
func ValidDownloadAttempt(a *DownloadAttempt) error {
	if a == nil {
		return errors.New("download attempt: nil row")
	}
	if a.JobID <= 0 {
		return fmt.Errorf("download attempt: job_id must be > 0, got %d", a.JobID)
	}
	if a.Generation <= 0 {
		return fmt.Errorf("download attempt: generation must be > 0, got %d", a.Generation)
	}
	if _, ok := submissionStates[a.SubmissionState]; !ok {
		return fmt.Errorf("download attempt: unknown submission_state %q", a.SubmissionState)
	}
	return nil
}

// Torrent ownership records what ReelKeeper knows about a downloader torrent.
// unresolved is the default; external reuse stays disabled by policy and the
// schema must not import or adopt a torrent automatically.
const (
	TorrentOwnershipManaged    = "managed"
	TorrentOwnershipExternal   = "external"
	TorrentOwnershipUnresolved = "unresolved"
)

// DownloadTorrent is the stable (downloader instance, infohash) association.
// The qB infohash belongs here, not on the attempt; the attempt references it
// through external_id.
type DownloadTorrent struct {
	ID                   int64   `db:"id"`
	DownloaderKind       string  `db:"downloader_kind"`
	DownloaderInstanceID string  `db:"downloader_instance_id"`
	Infohash             string  `db:"infohash"`
	Ownership            string  `db:"ownership"`
	ExpectedSavePath     *string `db:"expected_save_path"`
	ExpectedCategory     *string `db:"expected_category"`
	CreatedAt            int64   `db:"created_at"`
	LastObservedAt       *int64  `db:"last_observed_at"`
	SelectionState       string  `db:"selection_state"`
	SelectionHash        string  `db:"selection_hash"`
}

// ValidDownloadTorrent checks the identity and ownership vocabulary.
func ValidDownloadTorrent(t *DownloadTorrent) error {
	if t == nil {
		return errors.New("download torrent: nil row")
	}
	if strings.TrimSpace(t.DownloaderKind) == "" {
		return errors.New("download torrent: downloader_kind is required")
	}
	if strings.TrimSpace(t.DownloaderInstanceID) == "" {
		return errors.New("download torrent: downloader_instance_id is required")
	}
	if strings.TrimSpace(t.Infohash) == "" {
		return errors.New("download torrent: infohash is required")
	}
	switch t.Ownership {
	case TorrentOwnershipManaged, TorrentOwnershipExternal, TorrentOwnershipUnresolved:
	default:
		return fmt.Errorf("download torrent: unknown ownership %q", t.Ownership)
	}
	return nil
}

// Per-episode ledger states for a pack or a single-file attempt. Packs stay
// disabled initially, but the ledger is what makes partial-pack recovery and
// per-episode refill possible later.
const (
	AttemptEpisodePlanned      = "planned"
	AttemptEpisodeVerified     = "verified"
	AttemptEpisodePublished    = "published"
	AttemptEpisodeRegistered   = "registered"
	AttemptEpisodeRetired      = "retired"
	AttemptEpisodeNotInRelease = "not_in_release"
	AttemptEpisodeRejected     = "rejected"
	AttemptEpisodeWithdrawn    = "withdrawn"
)

var attemptEpisodeStates = map[string]struct{}{
	AttemptEpisodePlanned:      {},
	AttemptEpisodeVerified:     {},
	AttemptEpisodePublished:    {},
	AttemptEpisodeRegistered:   {},
	AttemptEpisodeRetired:      {},
	AttemptEpisodeNotInRelease: {},
	AttemptEpisodeRejected:     {},
	AttemptEpisodeWithdrawn:    {},
}

// DownloadAttemptEpisode is one episode's row in an attempt ledger.
type DownloadAttemptEpisode struct {
	AttemptID       int64   `db:"attempt_id"`
	Season          int     `db:"season"`
	Episode         int     `db:"episode"`
	State           string  `db:"state"`
	MeasuredQuality string  `db:"measured_quality"`
	MeasuredWidth   int     `db:"measured_width"`
	MeasuredHeight  int     `db:"measured_height"`
	SourceFileIndex *int    `db:"source_file_index"`
	SourceRelPath   *string `db:"source_rel_path"`
	LibraryPath     *string `db:"library_path"`
	Bytes           *int64  `db:"bytes"`
	SHA256          *string `db:"sha256"`
	ArtifactID      *int64  `db:"artifact_id"`
	ErrorClass      *string `db:"error_class"`
	UpdatedAt       int64   `db:"updated_at"`
}

// ValidDownloadAttemptEpisode checks the ledger identity and state vocabulary.
func ValidDownloadAttemptEpisode(e *DownloadAttemptEpisode) error {
	if e == nil {
		return errors.New("download attempt episode: nil row")
	}
	if e.AttemptID <= 0 {
		return fmt.Errorf("download attempt episode: attempt_id must be > 0, got %d", e.AttemptID)
	}
	if e.Season <= 0 || e.Episode <= 0 {
		return fmt.Errorf("download attempt episode: coordinates must be > 0, got S%02dE%02d", e.Season, e.Episode)
	}
	if _, ok := attemptEpisodeStates[e.State]; !ok {
		return fmt.Errorf("download attempt episode: unknown state %q", e.State)
	}
	return nil
}
