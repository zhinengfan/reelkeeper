package panel

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type AgentAction string

const (
	ActionCheck      AgentAction = "check"
	ActionStatus     AgentAction = "status"
	ActionUnmatched  AgentAction = "unmatched"
	ActionWhy        AgentAction = "why"
	ActionSubmit     AgentAction = "submit"
	ActionPause      AgentAction = "pause"
	ActionRetry      AgentAction = "retry"
	ActionPreference AgentAction = "preference"
)

type AgentDraft struct {
	AcceptUnknownSeeders bool        `json:"accept_unknown_seeders,omitempty"`
	Action               AgentAction `json:"action,omitempty"`
	DefaultDownloaderID  string      `json:"default_downloader_id,omitempty"`
	TMDBID               int64       `json:"tmdb,omitempty"`
	Season               int         `json:"season,omitempty"`
	Episode              int         `json:"episode,omitempty"`
	JobID                int64       `json:"job_id,omitempty"`
	IfVersion            int64       `json:"if_version,omitempty"`
	Preferred            string      `json:"preferred,omitempty"`
	InboxID              string      `json:"inbox_id,omitempty"`
}

// Limit the identifiers in one receipt. The count includes the full set.
const MaxPreviewItems = 100

type PreviousDownloader struct {
	InstanceID string  `json:"instance_id"`
	Count      int     `json:"count"`
	JobIDs     []int64 `json:"job_ids,omitempty"`
}

type PreferenceChange struct {
	Previous    []string `json:"previous"`
	Preferred   string   `json:"preferred"`
	NewJobsOnly bool     `json:"new_jobs_only"`
}

func qualityLabel(value string) bool {
	_, ok := rules.QualityRank(value)
	return ok && config.ValidServiceID(value)
}

// UnmatchedFavorite identifies a panel entry by its short label.
type UnmatchedFavorite struct {
	Ref        string `json:"ref"`
	TMDBID     int64  `json:"tmdb_id,omitempty"`
	MediaType  string `json:"media_type"`
	Reason     string `json:"reason"`
	Authorized bool   `json:"authorized"`
	CanMatch   bool   `json:"can_match"`
}

var favoriteLabel = regexp.MustCompile(`^[0-9a-f]{8}$`)

func (u UnmatchedFavorite) safe() bool {
	if !favoriteLabel.MatchString(u.Ref) || u.TMDBID < 0 ||
		(u.MediaType != "tv" && u.MediaType != "movie" && u.MediaType != "unknown") {
		return false
	}
	if u.CanMatch && (u.MediaType != "tv" || u.TMDBID != 0) {
		return false
	}
	switch u.Reason {
	case "favorite_unmatched", "favorite_unregistered", "favorite_movie", "favorite_special":
		return true
	}
	return false
}

// AgentReport carries identifiers and reason codes, never setup forms or raw diagnostics.
type AgentReport struct {
	Preference          *PreferenceChange   `json:"preference,omitempty"`
	Unmatched           []UnmatchedFavorite `json:"unmatched,omitempty"`
	PreviousDownloader  *PreviousDownloader `json:"previous_downloader,omitempty"`
	BusinessHealth      *health.Report      `json:"business_health,omitempty"`
	Why                 *AgentWhy           `json:"why,omitempty"`
	Revision            string              `json:"revision"`
	RunningRevision     string              `json:"running_revision,omitempty"`
	DefaultDownloaderID string              `json:"default_downloader_id,omitempty"`
	Downloaders         []string            `json:"downloaders,omitempty"`
	RestartRequired     bool                `json:"restart_required,omitempty"`
	Reason              string              `json:"reason,omitempty"`
	State               string              `json:"state,omitempty"`
	JobID               int64               `json:"job_id,omitempty"`
	Version             int64               `json:"version,omitempty"`
	Count               int                 `json:"count,omitempty"`
}

// AgentWhy describes the job and version on AgentReport. Times are Unix seconds.
type AgentWhy struct {
	Reason          string `json:"reason,omitempty"`
	NextStep        string `json:"next_step,omitempty"`
	AttemptID       int64  `json:"attempt_id,omitempty"`
	Channel         string `json:"channel,omitempty"`
	InstanceID      string `json:"instance_id,omitempty"`
	SubmissionState string `json:"submission_state,omitempty"`
	LastSeenAt      int64  `json:"last_seen_at,omitempty"`
	NextCheckAt     int64  `json:"next_check_at,omitempty"`
}

// A well-formed code can still contain private data. Only known decisions
// and public service identifiers may cross the agent socket.
func (w AgentWhy) Sanitized() AgentWhy {
	switch w.Reason {
	case "title_unregistered", "episode_unregistered", "episode_dates_missing", "episode_unaired",
		"episode_unaired_or_unknown", "episode_date_pending", "episode_metadata", "episode_conflict",
		"withdrawn", "excluded", "withdrawal", "exclusion", "intent_missing", "intent_off", "intent_paused",
		"intent_stale", "intent_changed", "intent_not_active_on", "route_permission", "authorization", "channel_not_allowed",
		"favorite_season_not_allowed", "favorite_unmatched", "favorite_sync_required", "favorite_syncing",
		"favorite_disabled", "favorite_baseline_pending", "favorite_identity_unverified", "favorite_incomplete",
		"favorite_removal_unconfirmed", "favorite_unavailable", "manual_delivery_required", "downloader_required",
		"local_present", "local_changed", "local_conflict", "local_unmanaged", "local_missing", "local_quality_unknown",
		"target_met", "target_quality_unknown", "repair_disabled", "repair_grace", "upgrade_path_conflict",
		"capacity", "capacity_candidate", "quality_unspecified", "quality_policy_changed", "quality_unknown",
		"below_min_quality", "below_target_quality", "no_candidate", "search_failed", "hash_unknown", "title_metadata",
		registry.PausedByAgent, registry.SubmissionReview, registry.VerificationReview, "manual_pause", "selection_pending", "selection_unconfirmed", "selection_changed",
		"add_unknown", "add_unreconciled", "add_unknown_after_error", "receipt_required", "action_open",
		"external_conflict", "torrent_missing", "torrent_error", "torrent_changed", "invalid_torrent_file",
		"inspect_failed", "file_selection_unavailable", "files_failed", "file_not_ready", "stall",
		"drive_search_failed", "drive_search_partial", "drive_search_progress", "drive_unavailable", "drive_evidence", "drive_authorization",
		"drive_confirmation", "drive_isolation", "drive_quota", "drive_busy", "delivery_missing", "delivery_policy",
		"delivery_record", "handoff_unconfirmed", "handoff_invalid", "handoff_changed", "transfer_unknown",
		"transfer_not_sent", "transfer_unconfirmed", "transfer_unresolved", "fetch_not_sent", "fetch_unknown",
		"fetch_invalid", "fetch_unresolved", "verification", "invalid_media", "verifier_unavailable", "staging_filesystem",
		"registration_retry", "registration_review", "destination_exists", "ingest_rollback":
	default:
		w.Reason = ""
	}
	switch w.NextStep {
	case "check_registration", "check_downloader", "check_drive", "check_environment", "review_withdrawal",
		"review_exclusion", "review_plan", "review_conflict", "review_failure", "await_scan_confirmation",
		"no_action", "scheduled_retry", "run_executor", "await_plan", "explicit_authorization", "resume_job":
	default:
		w.NextStep = ""
	}
	switch w.SubmissionState {
	case registry.SubmissionPending, registry.SubmissionSubmitted, registry.SubmissionUnknown,
		registry.SubmissionConfirmed, registry.SubmissionFailed:
	default:
		w.SubmissionState = ""
	}
	if w.Channel != rules.SourceKindBT && w.Channel != rules.SourceKindPan {
		w.Channel = ""
	}
	id := w.InstanceID
	if w.Channel == "" || !config.ValidServiceID(id) || decision.DisplayName(id) != id || strings.Contains(strings.ToLower(id), "private") {
		w.InstanceID = ""
	}
	if w.AttemptID <= 0 {
		w.AttemptID, w.SubmissionState = 0, ""
		if w.InstanceID == "" {
			w.Channel = ""
		}
	}
	if w.SubmissionState != registry.SubmissionConfirmed || w.Channel == "" || w.LastSeenAt < 0 {
		w.LastSeenAt = 0
	}
	if w.NextCheckAt < 0 || w.Reason == registry.PausedByAgent || w.Reason == registry.SubmissionReview || w.Reason == registry.VerificationReview || w.Reason == "manual_pause" {
		w.NextCheckAt = 0
	}
	return w
}

// Safe validates the complete response before serving or printing it.
func (r AgentReport) Safe() bool {
	if !r.BusinessHealth.Safe() {
		return false
	}
	if r.State == "unmatched" || len(r.Unmatched) > 0 {
		if r.State != "unmatched" || len(r.Unmatched) != min(MaxPreviewItems, r.Count) {
			return false
		}
		for _, u := range r.Unmatched {
			if !u.safe() {
				return false
			}
		}
	}
	if change := r.Preference; change != nil {
		if !change.NewJobsOnly || !qualityLabel(change.Preferred) || len(change.Previous) == 0 || len(change.Previous) > MaxPreviewItems {
			return false
		}
		for _, value := range change.Previous {
			if !qualityLabel(value) {
				return false
			}
		}
	}
	if old := r.PreviousDownloader; old != nil {
		if !config.ValidServiceID(old.InstanceID) || r.DefaultDownloaderID == "" || r.DefaultDownloaderID == old.InstanceID ||
			len(old.JobIDs) != min(MaxPreviewItems, old.Count) {
			return false
		}
		var last int64
		for _, id := range old.JobIDs {
			if id <= last {
				return false
			}
			last = id
		}
	}
	if w := r.Why; w != nil {
		if *w != w.Sanitized() || r.Reason != "" && r.Reason != w.Reason && r.Reason != w.NextStep {
			return false
		}
		state := registry.JobState(r.State)
		if state != "" && state != registry.JobWaiting && !state.ClosesCoordinate() && !registry.ValidJobResumeState(state) {
			return false
		}
		if w.NextCheckAt != 0 && state != registry.JobWaiting || w.NextStep == "scheduled_retry" && w.NextCheckAt == 0 {
			return false
		}
		if (w.AttemptID != 0 || w.InstanceID != "") && (r.JobID <= 0 || r.Version <= 0) {
			return false
		}
	}
	for _, code := range []string{r.Revision, r.RunningRevision, r.Reason, r.State} {
		if code != "" && !revisionID.MatchString(code) {
			return false
		}
	}
	for _, id := range r.Downloaders {
		if !config.ValidServiceID(id) {
			return false
		}
	}
	return r.DefaultDownloaderID == "" || config.ValidServiceID(r.DefaultDownloaderID)
}

// Agent enforces business authorization, including the eligibility of existing
// downloaders and the scope and version of a save request.
type Agent interface {
	AgentStatus(context.Context) (AgentReport, error)
	AgentPreview(context.Context, Change[AgentDraft]) (AgentReport, error)
	AgentApply(context.Context, Change[AgentDraft]) (AgentReport, error)
}

const agentLimit = 4096

func ReadAgentDraft(r io.Reader) (*AgentDraft, error) {
	in := &io.LimitedReader{R: r, N: agentLimit + 1}
	var draft AgentDraft
	if decodeJSON(in, &draft) != nil || in.N == 0 {
		return nil, ErrInvalid
	}
	return &draft, nil
}

func ValidAgentChange(change Change[AgentDraft], apply bool) bool {
	if change.Draft == nil {
		return false
	}
	d := *change.Draft
	if d.Action == ActionStatus || d.Action == ActionWhy || d.Action == ActionUnmatched {
		if apply || (change.RequestID != "" || change.BaseRevision != "") && !change.Valid() {
			return false
		}
	} else if !change.Valid() {
		return false
	}

	// Match the entire draft so extra fields cannot change the chosen operation.
	want := AgentDraft{Action: d.Action}
	switch d.Action {
	case "":
		if !config.ValidServiceID(d.DefaultDownloaderID) {
			return false
		}
		want.DefaultDownloaderID = d.DefaultDownloaderID
	case ActionStatus, ActionCheck, ActionUnmatched:
	case ActionWhy, ActionSubmit:
		if d.TMDBID <= 0 || d.Season <= 0 || d.Episode < 0 || d.Action == ActionWhy && d.Episode == 0 {
			return false
		}
		want.TMDBID, want.Season, want.Episode = d.TMDBID, d.Season, d.Episode
		if d.Action == ActionSubmit && config.ValidServiceID(d.InboxID) {
			want.InboxID = d.InboxID
			want.AcceptUnknownSeeders = d.AcceptUnknownSeeders
		}
	case ActionPause, ActionRetry:
		if d.JobID <= 0 || d.IfVersion <= 0 {
			return false
		}
		want.JobID, want.IfVersion = d.JobID, d.IfVersion
	case ActionPreference:
		if !qualityLabel(d.Preferred) {
			return false
		}
		want.Preferred = d.Preferred
	default:
		return false
	}
	return d == want
}

func agentAPI(app Agent) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var report AgentReport
		var err error
		switch r.URL.Path {
		case "/agent/status":
			if r.Method != http.MethodGet {
				reject(w, http.StatusMethodNotAllowed)
				return
			}
			report, err = app.AgentStatus(r.Context())
		case "/agent/preview", "/agent/apply":
			var change Change[AgentDraft]
			if !readJSON(w, r, agentLimit, &change) {
				return
			}
			apply := r.URL.Path == "/agent/apply"
			if !ValidAgentChange(change, apply) {
				reject(w, http.StatusBadRequest)
				return
			}
			switch {
			case change.Draft.Action == ActionStatus:
				report, err = app.AgentStatus(r.Context())
			case apply:
				report, err = app.AgentApply(r.Context(), change)
			default:
				report, err = app.AgentPreview(r.Context(), change)
			}
		default:
			reject(w, http.StatusNotFound)
			return
		}
		if err == nil && !report.Safe() {
			err = ErrUnavailable
		}
		respond(w, report, err)
	}
}
