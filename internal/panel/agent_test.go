//go:build linux || darwin

package panel_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

type agentCall struct {
	Operation string
	Draft     panel.AgentDraft
}

type recorder struct{ calls chan agentCall }

func (a recorder) AgentStatus(context.Context) (panel.AgentReport, error) {
	a.calls <- agentCall{Operation: "status"}
	return panel.AgentReport{Revision: "v1"}, nil
}

func (a recorder) AgentPreview(_ context.Context, change panel.Change[panel.AgentDraft]) (panel.AgentReport, error) {
	a.calls <- agentCall{"preview", *change.Draft}
	return panel.AgentReport{Revision: "v1", State: "waiting", Reason: "active_job", JobID: 5, Version: 3}, nil
}

func (a recorder) AgentApply(_ context.Context, change panel.Change[panel.AgentDraft]) (panel.AgentReport, error) {
	a.calls <- agentCall{"apply", *change.Draft}
	return panel.AgentReport{Revision: "v2", Count: 1}, nil
}

func TestAgentActions(t *testing.T) {
	opts := options(t)
	agent := recorder{make(chan agentCall, 2)}
	s, err := panel.Start(opts, new(application), agent)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, tc := range []struct {
		draft string
		want  panel.AgentDraft
	}{
		{`{"action":"status"}`, panel.AgentDraft{Action: panel.ActionStatus}},
		{`{"action":"unmatched"}`, panel.AgentDraft{Action: panel.ActionUnmatched}},
		{`{"action":"check"}`, panel.AgentDraft{Action: panel.ActionCheck}},
		{`{"action":"why","tmdb":123,"season":2,"episode":3}`, panel.AgentDraft{Action: panel.ActionWhy, TMDBID: 123, Season: 2, Episode: 3}},
		{`{"action":"submit","tmdb":123,"season":2}`, panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 123, Season: 2}},
		{`{"action":"submit","tmdb":123,"season":2,"episode":3,"inbox_id":"file_4"}`, panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 123, Season: 2, Episode: 3, InboxID: "file_4"}},
		{`{"action":"pause","job_id":5,"if_version":3}`, panel.AgentDraft{Action: panel.ActionPause, JobID: 5, IfVersion: 3}},
		{`{"action":"retry","job_id":5,"if_version":3}`, panel.AgentDraft{Action: panel.ActionRetry, JobID: 5, IfVersion: 3}},
		{`{"action":"preference","preferred":"1080p"}`, panel.AgentDraft{Action: panel.ActionPreference, Preferred: "1080p"}},
		{`{"default_downloader_id":"office"}`, panel.AgentDraft{DefaultDownloaderID: "office"}},
	} {
		for _, op := range []string{"preview", "apply"} {
			metadata := `"request_id":"op-1","base_revision":"v1",`
			wantOp := op
			wantDraft := tc.want
			if tc.want.Action == panel.ActionWhy || tc.want.Action == panel.ActionStatus || tc.want.Action == panel.ActionUnmatched {
				if op == "apply" {
					socketCall(t, opts.DataDir, "agent", "/agent/apply", `{`+metadata+`"draft":`+tc.draft+`}`, 400)
					continue
				}
				metadata = ""
				if tc.want.Action == panel.ActionStatus {
					wantOp, wantDraft = "status", panel.AgentDraft{}
				}
			}
			data := socketCall(t, opts.DataDir, "agent", "/agent/"+op, `{`+metadata+`"draft":`+tc.draft+`}`, 200)
			var report panel.AgentReport
			if json.Unmarshal([]byte(data), &report) != nil ||
				wantOp == "preview" && (report.JobID != 5 || report.State != "waiting" || report.Reason != "active_job" || report.Version != 3) ||
				wantOp == "apply" && report.Count != 1 {
				t.Fatal("incomplete Agent report")
			}
			if got := <-agent.calls; got.Operation != wantOp || got.Draft != wantDraft {
				t.Fatalf("wanted %s with %+v, got %+v", wantOp, wantDraft, got)
			}
		}
	}
	if len(agent.calls) != 0 {
		t.Fatal("read-only operation sent to application for writing")
	}
}

func TestAgentRejectsMixedActions(t *testing.T) {
	opts := options(t)
	agent := recorder{make(chan agentCall, 1)}
	s, err := panel.Start(opts, new(application), agent)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, draft := range []string{
		`{"action":"open"}`,
		`{"action":"unmatched","tmdb":1}`,
		`{"action":"match","tmdb":1}`,
		`{"action":"status","job_id":1}`,
		`{"action":"why","tmdb":123,"season":1}`,
		`{"action":"why","tmdb":123,"season":1,"episode":2,"inbox_id":"item"}`,
		`{"action":"submit","tmdb":123}`,
		`{"action":"submit","tmdb":123,"season":1,"episode":-1}`,
		`{"action":"submit","tmdb":123,"season":1,"inbox_id":"../file"}`,
		`{"action":"submit","tmdb":123,"season":1,"inbox_id":"https://other.example"}`,
		`{"action":"submit","tmdb":123,"season":1,"default_downloader_id":"office"}`,
		`{"action":"pause","job_id":1}`,
		`{"action":"pause","job_id":1,"if_version":-1}`,
		`{"action":"retry","job_id":1,"if_version":3,"tmdb":123}`,
		`{"action":"preference","preferred":"1080p","if_version":1}`,
		`{"action":"preference","preferred":"UNSAFE_ENV"}`,
		`{"action":"check","job_id":5}`,
		`{"action":"check","default_downloader_id":"other"}`,
		`{"action":"preference","preferred":"1080p\n"}`,
		`{"action":"retry","job_id":1.5,"if_version":1}`,
		`{"default_downloader_id":"office","preferred":"4k"}`,
	} {
		body := fmt.Sprintf(`{"request_id":"id","base_revision":"v1","draft":%s}`, draft)
		for _, op := range []string{"preview", "apply"} {
			socketCall(t, opts.DataDir, "agent", "/agent/"+op, body, 400)
		}
	}
	for _, body := range []string{
		`{"draft":{"action":"preference","preferred":"1080p"}}`,
		`{"request_id":"id","draft":{"default_downloader_id":"office"}}`,
		`{"base_revision":"v1","draft":{"default_downloader_id":"office"}}`,
		`{"request_id":"id","base_revision":"v1","role":"admin","draft":{"default_downloader_id":"office"}}`,
	} {
		socketCall(t, opts.DataDir, "agent", "/agent/apply", body, 400)
	}
	socketCall(t, opts.DataDir, "agent", "/agent/preview", strings.Repeat(" ", 4097), 413)
	if len(agent.calls) != 0 {
		t.Fatal("invalid draft reached the application")
	}
}

type unsafeAgent struct{ application }

func (*unsafeAgent) AgentStatus(context.Context) (panel.AgentReport, error) {
	return panel.AgentReport{Reason: "private diagnostic https://other.example"}, nil
}

func TestAgentReportRejectsRawDiagnostics(t *testing.T) {
	opts := options(t)
	s, err := panel.Start(opts, new(application), new(unsafeAgent))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	socketCall(t, opts.DataDir, "agent", "/agent/status", "", 503)
}

func TestAgentPreviousDownloader(t *testing.T) {
	for _, old := range []panel.PreviousDownloader{
		{InstanceID: "https://private.example", Count: 0},
		{InstanceID: "home", Count: -1},
		{InstanceID: "home", Count: 2, JobIDs: []int64{1}},
		{InstanceID: "home", Count: 2, JobIDs: []int64{1, 1}},
		{InstanceID: "home", Count: 2, JobIDs: []int64{0, 2}},
		{InstanceID: "home", Count: 2, JobIDs: []int64{2, 1}},
	} {
		if (panel.AgentReport{DefaultDownloaderID: "office", PreviousDownloader: &old}).Safe() {
			t.Error("accepted an invalid previous downloader summary")
		}
	}
	old := &panel.PreviousDownloader{InstanceID: "home", Count: panel.MaxPreviewItems + 1}
	for id := 1; id <= panel.MaxPreviewItems; id++ {
		old.JobIDs = append(old.JobIDs, int64(id))
	}
	report := panel.AgentReport{DefaultDownloaderID: "office", PreviousDownloader: old}
	if !report.Safe() {
		t.Error("expected a bounded list with an exact total")
	}
	old.JobIDs = append(old.JobIDs, int64(old.Count))
	if report.Safe() {
		t.Error("accepted an oversized job list")
	}
}

func TestAgentUnmatchedFields(t *testing.T) {
	entry := panel.UnmatchedFavorite{Ref: "12ab34cd", MediaType: "tv", Reason: "favorite_unmatched", CanMatch: true}
	report := panel.AgentReport{State: "unmatched", Count: 1, Unmatched: []panel.UnmatchedFavorite{entry}}
	if !report.Safe() {
		t.Fatal("valid summary refused")
	}
	for _, bad := range []func(*panel.UnmatchedFavorite){
		func(u *panel.UnmatchedFavorite) { u.Ref = "private-guid" },
		func(u *panel.UnmatchedFavorite) { u.Reason = "private_diagnostic" },
		func(u *panel.UnmatchedFavorite) { u.MediaType = "private_type" },
		func(u *panel.UnmatchedFavorite) { u.TMDBID = 52 },
		func(u *panel.UnmatchedFavorite) { u.MediaType = "movie" },
	} {
		row := entry
		bad(&row)
		report.Unmatched[0] = row
		if report.Safe() {
			t.Fatal("allowed invalid fields for an unresolved favorite")
		}
	}
	report.Unmatched[0] = entry
	report.Count = 2
	if report.Safe() {
		t.Fatal("allowed an incomplete summary")
	}
}

func TestAgentPreferenceAllowsOnlyQualityLabels(t *testing.T) {
	change := &panel.PreferenceChange{Previous: []string{"2160p", "4k"}, Preferred: "1080p", NewJobsOnly: true}
	report := panel.AgentReport{Preference: change}
	if !report.Safe() {
		t.Fatal("valid change rejected")
	}
	for _, label := range []string{"", "2160p\n", "private", "8K", "https://private.example"} {
		change.Preferred = label
		if report.Safe() {
			t.Error("unrecognized preference accepted")
		}
		change.Preferred = "1080p"
		change.Previous[1] = label
		if report.Safe() {
			t.Error("unrecognized prior preference accepted")
		}
		change.Previous[1] = "4k"
	}
	change.NewJobsOnly = false
	if report.Safe() {
		t.Error("unsafe scope accepted")
	}
}
