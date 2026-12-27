//go:build linux || darwin

package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func TestRestrictedAgentRetryRevokedIntent(t *testing.T) {
	ctx := context.Background()
	bin := buildAgentCLI(t)
	a, st, _ := agentFixture(t)
	cli, _ := startAgentSocket(t, bin, a)
	rev := cli.call(t, nil, "", "status").Revision
	job := cli.change(t, nil, "apply", rev, "queue", `{"action":"submit","tmdb":51,"season":2,"episode":2}`)
	pause := fmt.Sprintf(`{"action":"pause","job_id":%d,"if_version":%d}`, job.JobID, job.Version)
	paused := cli.change(t, nil, "apply", rev, "hold", pause)
	row, err := st.GetJob(ctx, job.JobID)
	if err != nil || !row.Paused() || row.Version != paused.Version || row.IntentID == nil || row.IntentRevision == nil {
		t.Fatal("missing paused job with a bound intent", err)
	}
	if _, err = st.CancelSaveIntent(ctx, *row.IntentID, *row.IntentRevision); err != nil {
		t.Fatal(err)
	}
	retry := fmt.Sprintf(`{"action":"retry","job_id":%d,"if_version":%d}`, row.ID, row.Version)
	for _, op := range []string{"preview", "apply"} {
		cli.change(t, panel.ErrDenied, op, rev, "resume", retry)
	}
	current, err := st.GetJob(ctx, row.ID)
	if err != nil || !current.Paused() || current.Version != row.Version {
		t.Errorf("retry after cancellation changed job to %s at version %d: %v", current.State, current.Version, err)
	}
}
