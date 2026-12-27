package download

import (
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestBTRejectedFileResumesOriginalRoute(t *testing.T) {
	f, cloud := btFirstFixture(t)
	f.policy.cfg.MaxAttempts = 2
	f.adapter.candidates[0].Title = "Test Show S01E01 2160p"
	f.adapter.candidates[0].Quality = "2160p"
	j := rejectLowDriveFile(t, f)
	if f.adapter.submit != 1 || cloud.sent != 0 || j.AttemptNo != 1 || strValue(j.ResumeState) != "searching" {
		t.Fatalf("rejected state=%s reason=%s attempt=%d adds=%d transfers=%d", j.State, strValue(j.WaitReason), j.AttemptNo, f.adapter.submit, cloud.sent)
	}
	f.reopen(t)
	resumeDrive(t, f, j)
	done := driveRun(t, f, registry.JobCompleted)
	attempts, err := f.st.ListAttempts(f.ctx, j.ID)
	if err != nil || len(attempts) != 2 || attempts[1].Channel() != "bt" || attempts[0].Channel() != "pan" || done.AttemptNo != 2 || done.ID != j.ID || f.adapter.submit != 1 || cloud.sent != 1 || cloud.fetches != 1 || f.scan.count() != 1 {
		t.Fatalf("attempt=%d adds=%d transfers=%d fetches=%d registrations=%d err=%v", done.AttemptNo, f.adapter.submit, cloud.sent, cloud.fetches, f.scan.count(), err)
	}
}

func TestBTRejectedFileRechecksGrant(t *testing.T) {
	for _, mode := range []string{"unchanged", "revoke_drive", "replace_path", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f, cloud := btFirstFixture(t)
			f.policy.cfg.MaxAttempts = 2
			j := rejectLowDriveFile(t, f)
			switch mode {
			case "revoke_drive":
				route := f.policy.decisions[101]
				route.DownloadKinds = []string{"bt"}
				f.policy.decisions[101] = route
			case "replace_path":
				f.cfg.Category = "other"
			case "cancel":
				if _, err := f.st.CancelSaveIntent(f.ctx, *j.IntentID, *j.IntentRevision); err != nil {
					t.Fatal(err)
				}
			}
			f.cfg.Now = func() time.Time { return f.now }
			r, _ := ForService(f.reopen(t))
			for range 16 {
				f.now = f.now.Add(time.Hour)
				if mode == "unchanged" {
					if p := f.plan(t); len(p.Created) > 0 {
						t.Fatal("replanned a rejected file")
					}
				}
				if rep, err := r.RunDue(f.ctx, 2); err != nil || len(rep.Errors) != 0 {
					t.Fatal(rep, err)
				}
			}
			want := 0
			if mode == "unchanged" {
				want = 1
			}
			if js := f.jobs(t); len(js) != 1 || js[0].ID != j.ID || f.adapter.submit != 1 || cloud.sent != want || cloud.fetches != want || f.scan.count() != want {
				t.Fatalf("jobs=%d adds=%d transfers=%d fetches=%d registrations=%d", len(js), f.adapter.submit, cloud.sent, cloud.fetches, f.scan.count())
			}
		})
	}
}
