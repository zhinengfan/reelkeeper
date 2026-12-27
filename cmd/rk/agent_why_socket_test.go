//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestRestrictedAgentWhyLostReceiptSocket(t *testing.T) {
	bin := buildAgentCLI(t)
	release := v3Torrent("2160p", 2)
	f := newV3Run(t, false, release)
	f.follow(t, 2)
	f.plan(t, 2)
	f.a.loseReceipt.Store(true)
	job := f.until(t, map[int]registry.JobState{2: registry.JobWaiting})[2]
	attempt, _ := f.attempt(t, job)
	if derefString(job.WaitReason) != "add_unknown" || job.NextAttemptAt == nil ||
		attempt.SubmissionState != registry.SubmissionUnknown || attempt.LastSeenAt == nil {
		t.Fatal("expected the send marker and an unsuccessful receipt check")
	}
	f.open(t, "b")
	app, err := newSetupApplication(newSaveController(&globalOptions{config: f.dir}, &serveOptions{}))
	if err != nil {
		t.Fatal(err)
	}
	cli, _ := startAgentSocket(t, bin, app)
	query := func(flags ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
		defer cancel()
		args := []string{"agent", "preview", "--action", "why", "--tmdb", fmt.Sprint(v3Title), "--season", "2", "--episode", "2"}
		cmd := exec.CommandContext(ctx, cli.bin, append(args, flags...)...)
		cmd.Dir = cli.dir
		cmd.Env = []string{"RK_CONFIG=" + cli.dir, "HOME=" + cli.dir}
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err)
		}
		raw := string(output)
		checkAgentOutput(t, raw)
		if strings.Contains(raw, release.hash) || strings.Contains(raw, "rk-tv") || strings.Contains(raw, "rk-attempt-") {
			t.Fatal("why exposed private download evidence")
		}
		return raw
	}
	beforeA, beforeB, beforeIndex := f.a.counts(), f.b.counts(), f.index.counts()
	previous, err := app.previousDownloader(f.ctx, "a")
	if err != nil || previous.Count != 1 || !reflect.DeepEqual(previous.JobIDs, []int64{job.ID}) {
		t.Fatal("the original device is still needed until its missing receipt is resolved", err)
	}
	other, err := app.previousDownloader(f.ctx, "b")
	if err != nil || other.Count != 0 {
		t.Fatal("the new default must not inherit a missing receipt", err)
	}
	event, err := f.stack.store.LatestEventID(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Default string         `json:"default_downloader_id"`
		JobID   int64          `json:"job_id"`
		Version int64          `json:"version"`
		State   string         `json:"state"`
		Reason  string         `json:"reason"`
		Why     map[string]any `json:"why"`
	}
	if err := json.Unmarshal([]byte(query("--json")), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"reason": "add_unknown", "next_step": "check_downloader", "attempt_id": float64(attempt.ID),
		"channel": "bt", "instance_id": "a", "submission_state": "unknown", "next_check_at": float64(*job.NextAttemptAt),
	}
	if got.Default != "b" || got.JobID != job.ID || got.Version != job.Version || got.State != "waiting" ||
		got.Reason != "check_downloader" || !reflect.DeepEqual(got.Why, want) {
		t.Fatal("why did not distinguish the original submission from the new default or claimed an unproven observation")
	}
	text := query()
	for _, field := range []string{"Default downloader  b", "Original instance  a", "Submission  unknown", "add_unknown",
		fmt.Sprintf("Attempt  %d", attempt.ID), "Next check  " + formatUnix(*job.NextAttemptAt), "Check the original"} {
		if !strings.Contains(text, field) || strings.Contains(text, "Last seen") {
			t.Fatalf("incorrect text report for %q", field)
		}
	}
	after, err := f.stack.store.GetJob(f.ctx, job.ID)
	if err != nil || !reflect.DeepEqual(after, job) {
		t.Fatal("why changed the job", err)
	}
	current, _ := f.attempt(t, after)
	last, err := f.stack.store.LatestEventID(f.ctx)
	if err != nil || last != event || !reflect.DeepEqual(current, attempt) || beforeA["torrents/add"] != 1 ||
		len(beforeB) != 0 || !maps.Equal(f.a.counts(), beforeA) || !maps.Equal(f.b.counts(), beforeB) || !maps.Equal(f.index.counts(), beforeIndex) {
		t.Fatal("why changed the attempt, recorded an event or contacted a service", err)
	}

	f.a.loseReceipt.Store(false)
	f.sync(t)
	resumed := f.until(t, map[int]registry.JobState{2: registry.JobDownloading})[2]
	confirmed, _ := f.attempt(t, resumed)
	beforeA = f.a.counts()
	report := cli.call(t, nil, "", "preview", "--action", "why", "--tmdb", fmt.Sprint(v3Title), "--season", "2", "--episode", "2")
	if report.Why == nil || confirmed.LastSeenAt == nil || report.Why.LastSeenAt != *confirmed.LastSeenAt ||
		report.Why.SubmissionState != "confirmed" || report.Why.InstanceID != "a" || report.Why.AttemptID != attempt.ID ||
		report.Why.NextCheckAt != 0 || !strings.Contains(query(), "Last seen  "+formatUnix(*confirmed.LastSeenAt)) ||
		beforeA["torrents/add"] != 1 || !maps.Equal(f.a.counts(), beforeA) || len(f.b.counts()) != 0 {
		t.Fatal("why lost the confirmed observation or issued another request")
	}
}
