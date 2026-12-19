package download

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type tracedSearch struct{ *fakeAdapter }

func (a tracedSearch) Search(ctx context.Context, q SearchQuery) ([]Candidate, error) {
	c, err := a.fakeAdapter.Search(ctx, q)
	if q.Observe != nil {
		q.Observe("测试剧 S01E01", len(c), nil)
		q.Observe("another title", 0, context.DeadlineExceeded)
	}
	return c, err
}

func TestWhyRecordsOriginalSearchWithoutRepeatingIt(t *testing.T) {
	f := newFixture(t)
	f.cfg.Adapter = tracedSearch{f.adapter}
	f.adapter.candidates[0].Quality = "720p"
	f.adapter.candidates[0].GUID = "PRIVATE"
	f.adapter.candidates[0].Attributes = map[string]string{"magnet_url": "PRIVATE"}
	r := f.runner(t)
	job := manualPlan(t, f).Job
	f.runUntil(t, r, registry.JobWaiting, 5)
	f.adapter.candidates = nil
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 1, Limit: 3})
	if err != nil || len(q.Rounds) == 0 {
		t.Fatalf("missing history: %+v %v", q, err)
	}
	round := q.Rounds[0]
	data, _ := json.Marshal(q)
	if !round.Partial || len(round.Queries) != 2 || round.Queries[1].Returned != nil || round.JobID != job.ID || len(round.Candidates) != 1 || round.Candidates[0].Reason != "below_target_quality" || strings.Contains(string(data), "PRIVATE") || f.adapter.search != 1 {
		t.Fatalf("wrong evidence or queried network again %s", data)
	}
}

func TestWhyPlannerExplainsPreJobSkip(t *testing.T) {
	f := newFixture(t)
	f.policy.cfg.Auto = false
	f.plan(t)
	f.plan(t)
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 1, Limit: 5})
	if err != nil || len(q.Rounds) != 1 || q.Rounds[0].Outcome != "not_searched" || q.Rounds[0].Reason != "route_permission" || len(q.Jobs) != 0 || f.adapter.search != 0 {
		t.Fatalf("missing or repeated skipped round: %+v %v", q, err)
	}
}

func TestWhySeparatesHistoricalPermissionFromCurrentPlan(t *testing.T) {
	f := newFixture(t)
	f.cfg.Adapter = tracedSearch{f.adapter}
	f.adapter.candidates[0].Quality = "720p"
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobWaiting, 4)
	plan, err := f.st.GetSaveIntent(f.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := f.st.PauseSaveIntent(f.ctx, plan.ID, plan.Revision)
	if err != nil {
		t.Fatal(err)
	}
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 1, Limit: 1})
	if err != nil || len(q.Rounds) != 1 || q.Rounds[0].IntentRevision == nil || *q.Rounds[0].IntentRevision != plan.Revision || q.Rounds[0].MaxEpisodeBytes <= 0 || q.Current.IntentRevision != paused.Revision || q.Current.IntentEnabled || q.Current.NextStep != "review_plan" {
		t.Fatalf("wrong saved or current permission: %+v %v", q, err)
	}
}

func TestWhyFavoriteAloneCanOnlyDescribeToday(t *testing.T) {
	f := newFixture(t)
	plan, err := f.st.GetSaveIntent(f.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.CancelSaveIntent(f.ctx, plan.ID, plan.Revision); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.root, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.ExecContext(f.ctx, `INSERT INTO user_state (tmdb_id,favorited) VALUES(101,1)`); err != nil {
		t.Fatal(err)
	}
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 1, Limit: 1})
	if err != nil || q.History != "no_history" || q.LastSearch != nil || q.Current.Favorited == nil || !*q.Current.Favorited || q.Current.IntentID != 0 || q.Current.NextStep != "explicit_authorization" {
		t.Fatalf("inferred search or authorization from a favorite: %+v %v", q, err)
	}
}

func TestConflictingLegacyQualitiesDoNotBlockOtherEpisodes(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 12, 14)
	ids := packJobs(t, f, 12, 13)
	db, err := sql.Open("sqlite", filepath.Join(f.root, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(f.ctx, `INSERT INTO download_job (media_type,tmdb_id,season,episode,target_quality,state,created_at,updated_at,authorization)
	VALUES ('tv',101,1,12,'720p','requested',1,1,'manual')`); err != nil {
		t.Fatal(err)
	}
	r := f.runner(t)
	if _, err = r.PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 12); err == nil || !strings.Contains(err.Error(), "episode_conflict") {
		t.Errorf("unsafe preview: %v", err)
	}
	for i := 0; i < 7; i++ {
		report, err := r.RunDue(f.ctx, 1)
		if err != nil || len(report.Errors) > 0 {
			t.Fatalf("shared reservation: %+v %v", report, err)
		}
	}
	all := f.jobs(t)
	if len(all) != 3 || all[1].State != registry.JobDownloading || a.submit != 1 || len(a.selected(h)) != 1 || a.selected(h)[0] != 13 {
		t.Fatalf("other episode stranded or double claimed: jobs=%d submitted=%d selected=%v", len(all), a.submit, a.selected(h))
	}
	for _, i := range []int{0, 2} {
		j := all[i]
		if j.State != registry.JobWaiting || j.WaitReason == nil || *j.WaitReason != "episode_conflict" || j.AttemptNo != 0 {
			t.Fatalf("E12 conflict: %+v", j)
		}
	}
	if _, err = r.Cancel(f.ctx, all[2].ID, all[2].Version); err != nil {
		t.Fatal(err)
	}
	f.cfg.Now = func() time.Time { return time.Unix(*all[0].NextAttemptAt, 0) }
	packStep(t, f, ids, 0)
	if j := packStep(t, f, ids, 0); j.State != registry.JobDownloading || a.submit != 1 || len(a.selected(h)) != 2 {
		t.Fatalf("not resumed: %s selected=%v", j.State, a.selected(h))
	}
}
