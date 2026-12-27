//go:build linux || darwin

package panel_test

import (
	"context"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

type whyAgent struct {
	application
	replies chan panel.AgentWhy
}

func (a *whyAgent) AgentPreview(context.Context, panel.Change[panel.AgentDraft]) (panel.AgentReport, error) {
	why := <-a.replies
	return panel.AgentReport{Revision: "v1", State: "waiting", JobID: 23, Version: 4, Why: &why}, nil
}

func TestAgentWhySocketRejectsUntrustedFields(t *testing.T) {
	opts := options(t)
	a := &whyAgent{replies: make(chan panel.AgentWhy, 1)}
	s, err := panel.Start(opts, new(application), a)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const body = `{"draft":{"action":"why","tmdb":123,"season":2,"episode":3}}`
	a.replies <- panel.AgentWhy{Reason: "transfer_unknown", NextStep: "check_drive", Channel: "pan",
		InstanceID: "office", SubmissionState: "unknown", AttemptID: 31, NextCheckAt: 1700000000}
	raw := socketCall(t, opts.DataDir, "agent", "/agent/preview", body, 200)
	if !strings.Contains(raw, `"instance_id":"office"`) || !strings.Contains(raw, `"next_check_at":1700000000`) {
		t.Fatal("missing typed explanation on the wire")
	}
	for _, w := range []panel.AgentWhy{
		{Reason: "private_code"},
		{NextStep: "read_private_file"},
		{Channel: "private_channel", AttemptID: 31},
		{SubmissionState: "private_state", AttemptID: 31},
		{Channel: "bt", InstanceID: "https://storage.example/private"},
		{Channel: "bt", InstanceID: strings.Repeat("f", 40)},
		{Channel: "bt", InstanceID: "storage.example"},
		{Channel: "pan", InstanceID: "access_token"},
		{Channel: "pan", AttemptID: 31, SubmissionState: "unknown", LastSeenAt: 1700000000},
	} {
		a.replies <- w
		if raw := socketCall(t, opts.DataDir, "agent", "/agent/preview", body, 503); strings.Contains(raw, "private") || strings.Contains(raw, "why") {
			t.Fatal("socket returned a rejected diagnostic")
		}
	}
}
