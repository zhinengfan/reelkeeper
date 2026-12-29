package decision

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type Filter struct {
	TMDBID  int64 `json:"tmdb_id"`
	Season  int   `json:"season"`
	Episode int   `json:"episode"`
	Limit   int   `json:"limit"`
	Before  int64 `json:"before,omitempty"`
}

func (f Filter) Validate() error {
	if f.TMDBID <= 0 || f.Season <= 0 || f.Episode <= 0 {
		return errors.New("--tmdb, --season and --episode must be positive integers")
	}
	if f.Limit < 1 || f.Limit > 10 || f.Before < 0 {
		return errors.New("--limit must be 1 to 10 and --before must be nonnegative")
	}
	return nil
}

type Current struct {
	Favorited      *bool  `json:"favorited"`
	Registered     bool   `json:"episode_registered"`
	Withdrawn      bool   `json:"withdrawn"`
	Excluded       bool   `json:"excluded"`
	IntentID       int64  `json:"intent_id,omitempty"`
	IntentRevision int64  `json:"intent_revision,omitempty"`
	IntentScope    string `json:"intent_scope,omitempty"`
	IntentState    string `json:"intent_state,omitempty"`
	IntentEnabled  bool   `json:"intent_enabled"`
	TargetQuality  string `json:"target_quality,omitempty"`
	MinQuality     string `json:"min_quality,omitempty"`
	NextStep       string `json:"next_step"`
}

type Report struct {
	Current Current `json:"current"`
	Filter
	History      string                    `json:"history"`
	Gaps         int                       `json:"gaps,omitempty"`
	Rounds       []Entry                   `json:"rounds"`
	LastSearch   *SearchSummary            `json:"last_search"`
	NextBefore   int64                     `json:"next_before,omitempty"`
	Jobs         []store.DownloadJobStatus `json:"jobs"`
	JobsOmitted  int                       `json:"jobs_omitted,omitempty"`
	JobsRedacted bool                      `json:"jobs_redacted,omitempty"`
}

type Entry struct {
	QueryCount     int   `json:"query_count"`
	CandidateCount int   `json:"candidate_count"`
	RoundID        int64 `json:"round_id"`
	At             int64 `json:"at"`
	Episode
	Details
}

type SearchSummary struct {
	RoundID        int64  `json:"round_id"`
	At             int64  `json:"at"`
	Outcome        string `json:"outcome"`
	Reason         string `json:"reason,omitempty"`
	Partial        bool   `json:"partial"`
	QueryCount     int    `json:"query_count"`
	CandidateCount int    `json:"candidate_count"`
}

// Read walks past unrelated episodes, including past the page boundary if
// necessary to find the most recent search. Event IDs order same-second rounds.
func Read(ctx context.Context, s *store.Store, f Filter) (Report, error) {
	r := Report{Filter: f, History: "no_history", Rounds: []Entry{}}
	if err := f.Validate(); err != nil {
		return r, err
	}
	err := s.WalkDownloadDecisions(ctx, topic(f.TMDBID, f.Season), f.Before, func(id, at int64, payload, detail []byte) bool {
		var e event
		if json.Unmarshal(payload, &e) != nil || e.TMDBID != f.TMDBID || e.Season != f.Season ||
			len(e.Episodes) == 0 || len(e.Episodes) > MaxEpisodes {
			r.Gaps++
			return true
		}
		if _, ok := e.Episodes[f.Episode]; !ok {
			if e.EpisodesOmitted > 0 {
				r.Gaps++
			}
			return true
		}
		if e.HasDetail {
			var d Details
			if len(detail) == 0 || json.Unmarshal(detail, &d) != nil {
				e.DetailExpired, e.Partial = true, true
			} else {
				e.Details = d
			}
		}
		e.clean()
		entry := e.forEpisode(f.Episode, id, at)
		if r.LastSearch == nil && (entry.QueryCount > 0 || entry.CandidateCount > 0) {
			r.LastSearch = &SearchSummary{
				RoundID: id, At: at, Outcome: entry.Outcome, Reason: entry.Reason,
				Partial:        entry.Partial || entry.Truncated,
				QueryCount:     entry.QueryCount,
				CandidateCount: entry.CandidateCount,
			}
		}
		if len(r.Rounds) == f.Limit {
			r.NextBefore = r.Rounds[len(r.Rounds)-1].RoundID
			return r.LastSearch == nil
		}
		r.Rounds = append(r.Rounds, entry)
		if entry.Partial || entry.Truncated {
			r.History = "partial"
		} else if r.History == "no_history" {
			r.History = "complete"
		}
		return true
	})
	if err != nil {
		return r, err
	}
	if r.Gaps > 0 {
		r.History = "partial"
	}
	r.Jobs, r.JobsOmitted, err = s.DownloadDecisionJobs(ctx, f.TMDBID, f.Season, f.Episode)
	if err != nil {
		return r, err
	}
	var safe Details
	for i := range r.Jobs {
		j := &r.Jobs[i]
		j.State, j.Authorization = safe.code(j.State), safe.code(j.Authorization)
		j.TargetQuality, j.MinQuality = safe.quality(j.TargetQuality), safe.quality(j.MinQuality)
		j.QualityUpgrade = safe.code(j.QualityUpgrade)
		j.WaitReason, j.ErrorClass = safe.code(j.WaitReason), safe.code(j.ErrorClass)
		for k := range j.Attempts {
			a := &j.Attempts[k]
			a.SubmissionState, a.FailureClass = safe.code(a.SubmissionState), safe.code(a.FailureClass)
			a.SelectionState, a.FileState, a.FileError = safe.code(a.SelectionState), safe.code(a.FileState), safe.code(a.FileError)
			if j.State == "canceled" && (a.FileState == registry.AttemptEpisodePlanned || a.FileState == registry.AttemptEpisodeVerified) {
				a.FileState = registry.AttemptEpisodeWithdrawn
			}
			a.MeasuredQuality = safe.quality(a.MeasuredQuality)
		}
		for k := range j.Ingests {
			j.Ingests[k].State = safe.code(j.Ingests[k].State)
		}
	}
	r.Current.Favorited, r.Current.Registered, err = s.DownloadDecisionContext(ctx, f.TMDBID, f.Season, f.Episode)
	if err != nil {
		return r, err
	}
	r.Current.Withdrawn, err = s.WithdrawalBlocks(ctx, f.TMDBID, f.Season, f.Episode)
	if err != nil {
		return r, err
	}
	exclusions, err := s.ListExclusions(ctx, f.TMDBID, false)
	if err != nil {
		return r, err
	}
	r.Current.Excluded = slices.ContainsFunc(exclusions, func(e registry.LocalSaveExclusion) bool {
		return (e.Season == nil && e.Episode == nil) ||
			(e.Season != nil && e.Episode != nil && *e.Season == f.Season && *e.Episode == f.Episode)
	})
	intents, err := s.ListSaveIntents(ctx, f.TMDBID, false)
	if err != nil {
		return r, err
	}
	if plan, ok := registry.ResolveSaveIntent(intents, "tv", f.TMDBID, f.Season, f.Episode); ok {
		r.Current.IntentID, r.Current.IntentRevision = plan.ID, plan.Revision
		r.Current.IntentScope, r.Current.IntentState = safe.code(plan.Scope), safe.code(plan.State)
		r.Current.IntentEnabled = registry.SaveIntentProtecting(&plan)
		r.Current.TargetQuality, r.Current.MinQuality = safe.quality(plan.TargetQuality), safe.quality(plan.MinQuality)
	}
	r.JobsRedacted = safe.Redacted
	r.Current.NextStep = r.nextStep()
	return r, nil
}

func (e event) forEpisode(number int, id, at int64) Entry {
	entry := Entry{RoundID: id, At: at, Episode: e.Episodes[number], Details: e.Details}
	if entry.Outcome == "not_searched" {
		entry.Sources = nil
		entry.Queries, entry.Candidates = []QueryResult{}, []Candidate{}
		entry.QueriesOmitted, entry.CandidatesOmitted = 0, 0
	}
	entry.QueryCount, entry.CandidateCount = len(entry.Queries)+entry.QueriesOmitted, len(entry.Candidates)+entry.CandidatesOmitted
	if entry.Outcome == "incomplete" || at <= 0 {
		entry.Partial = true
	}
	for i := range entry.Candidates {
		c := &entry.Candidates[i]
		if reason, ok := c.Reasons[number]; ok {
			c.Reason = reason
		} else if slices.Contains(c.Selected, number) {
			c.Reason = ""
		}
		if label, ok := c.FileQualities[number]; ok {
			c.Quality = label
		}
		c.FileQualities, c.Reasons = nil, nil
	}
	return entry
}

// JobNextStep excludes recovery evidence from other jobs and older generations.
func (r Report) JobNextStep(job store.DownloadJobStatus) string {
	current := job
	current.Attempts, current.Ingests = nil, nil
	for _, a := range job.Attempts {
		if a.ID == job.AttemptID {
			current.Attempts = []store.DownloadAttemptStatus{a}
		}
	}
	for _, i := range job.Ingests {
		if i.AttemptID == job.AttemptID {
			current.Ingests = append(current.Ingests, i)
		}
	}
	r.Jobs = []store.DownloadJobStatus{current}
	return r.nextStep()
}

func (r Report) nextStep() string {
	for _, job := range r.Jobs {
		if job.WaitReason == "registration_review" || job.WaitReason == "registration_retry" {
			return "check_registration"
		}
		for _, ingest := range job.Ingests {
			if ingest.State == string(registry.IngestPublished) && job.State == "canceled" {
				return "check_registration"
			}
		}
		for _, a := range job.Attempts {
			if a.FailureClass == "selection_pending" {
				return "check_downloader"
			}
		}
	}
	if r.Current.Withdrawn {
		return "review_withdrawal"
	}
	if r.Current.Excluded {
		return "review_exclusion"
	}
	if len(r.Jobs) > 0 {
		j := r.Jobs[0]
		if j.Authorization == "intent" && !r.Current.IntentEnabled && j.State != "completed" && j.State != "canceled" {
			return "review_plan"
		}
		switch j.WaitReason {
		case "quality_policy_changed":
			return "review_plan"
		case "episode_conflict":
			return "review_conflict"
		case registry.SubmissionReview, "manual_pause", "selection_changed", "external_conflict", "torrent_missing", "add_unknown":
			return "check_downloader"
		case registry.VerificationReview, "capacity", "capacity_candidate", "staging_filesystem", "verifier_unavailable", "file_not_ready", "quality_unknown":
			return "check_environment"
		}
		switch j.State {
		case "completed":
			if len(j.Ingests) > 0 && j.Ingests[0].ScanState == "awaiting_confirmation" {
				return "await_scan_confirmation"
			}
			return "no_action"
		case "failed":
			if j.ErrorClass == "staging_filesystem" || j.ErrorClass == "verifier_unavailable" {
				return "check_environment"
			}
			return "review_failure"
		case "waiting":
			if j.NextAttemptAt != nil {
				return "scheduled_retry"
			}
			return "review_failure"
		case "canceled":
		default:
			return "run_executor"
		}
	}
	if !r.Current.Registered {
		return "check_registration"
	}
	if r.Current.IntentID > 0 {
		if r.Current.IntentEnabled {
			return "await_plan"
		}
		return "review_plan"
	}
	return "explicit_authorization"
}
