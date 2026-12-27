package panel

import (
	"context"
	"io"
	"net/http"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type AgentAction string

const (
	ActionStatus     AgentAction = "status"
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

// AgentReport carries identifiers and reason codes, never setup forms or raw diagnostics.
type AgentReport struct {
	BusinessHealth      *health.Report `json:"business_health,omitempty"`
	Revision            string         `json:"revision"`
	RunningRevision     string         `json:"running_revision,omitempty"`
	DefaultDownloaderID string         `json:"default_downloader_id,omitempty"`
	Downloaders         []string       `json:"downloaders,omitempty"`
	RestartRequired     bool           `json:"restart_required,omitempty"`
	Reason              string         `json:"reason,omitempty"`
	State               string         `json:"state,omitempty"`
	JobID               int64          `json:"job_id,omitempty"`
	Version             int64          `json:"version,omitempty"`
	Count               int            `json:"count,omitempty"`
}

func (r AgentReport) safe() bool {
	if !r.BusinessHealth.Safe() {
		return false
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
	if d.Action == ActionStatus || d.Action == ActionWhy {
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
	case ActionStatus:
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
		if _, ok := rules.QualityRank(d.Preferred); !ok || !config.ValidServiceID(d.Preferred) {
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
		if err == nil && !report.safe() {
			err = ErrUnavailable
		}
		respond(w, report, err)
	}
}
