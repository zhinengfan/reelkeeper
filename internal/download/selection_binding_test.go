package download

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestSelectionKeepsOriginalBTWhenSpareDriveIsRemoved(t *testing.T) {
	f, a, b, hash := twoBTDevices(t)
	f.cfg.Drives = []Drive{{ID: "spare", Provider: "baidu", Root: t.TempDir(), Identity: "spare-account"}}
	f.policy.cfg.Kinds = []string{"bt", "pan"}
	route := f.policy.decisions[101]
	route.DownloadKinds = f.policy.cfg.Kinds
	f.policy.decisions[101] = route
	ids := packJobs(t, f, 2)
	packStep(t, f, ids, 0)
	if j := packStep(t, f, ids, 0); j.State != registry.JobDownloading {
		t.Fatal(j.State)
	}
	f.cfg.Adapter, f.cfg.Drives = b, nil
	a.fileMap[hash][1].Progress = 1
	f.verifier.verification.Width, f.verifier.verification.Height = 3840, 2160
	r := f.reopen(t)
	if report, err := r.Recover(f.ctx); err != nil || len(report.Errors) != 0 {
		t.Fatal(report, err)
	}
	if j := f.jobs(t)[0]; j.State == registry.JobWaiting {
		t.Fatalf("original BT selection stalled: %s", strValue(j.WaitReason))
	}
	job := driveRun(t, f, registry.JobCompleted)
	if job.ID != ids[0] || a.submit != 1 || a.starts != 1 || b.inspect != 0 || b.submit != 0 {
		t.Fatalf("job=%d A adds=%d starts=%d B checks=%d adds=%d", job.ID, a.submit, a.starts, b.inspect, b.submit)
	}
}

func TestSelectionWithdrawalChecksOriginalDevice(t *testing.T) {
	f, a, b, hash := twoBTDevices(t)
	ids := packJobs(t, f, 2)
	packStep(t, f, ids, 0)
	job := packStep(t, f, ids, 0)
	a.hide = true
	if _, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); !errors.Is(err, ErrSelectionPending) {
		t.Fatal(err)
	}
	a.hide = false
	f.cfg.Adapter = b
	original := f.cfg.Instances[a.InstanceID()]
	changed := original
	changed.Identity = "replacement"
	f.cfg.Instances[a.InstanceID()] = changed
	writes := a.writes
	if _, err := f.reopen(t).Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	if a.stops != 0 || a.writes != writes || !slices.Equal(a.selected(hash), []int{2}) || b.inspect != 0 {
		t.Fatal("modified a different device during withdrawal")
	}
	f.cfg.Instances[a.InstanceID()] = original
	if report, err := f.reopen(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
		t.Fatal(report, err)
	}
	if a.stops != 1 || len(a.selected(hash)) != 0 || a.submit != 1 || b.inspect != 0 {
		t.Fatal("pending withdrawal did not resume on the original device")
	}
}

func startPackBeforeRemoval(t *testing.T, f *fixture, a *selectAdapter, scenario string) registry.DownloadJob {
	t.Helper()
	eps := []int{2}
	if scenario != "alone" && scenario != "old tag reappears" {
		eps = append(eps, 3)
	}
	ids := packJobs(t, f, eps...)
	if scenario == "unsent sibling" {
		// E03 reserves a later attempt ID, but only E02 actually sends.
		_, first := interruptBTAdd(t, f, ids)
		before := registry.DownloadAttempt{ID: first.ID, SubmissionState: registry.SubmissionPending}
		if err := f.st.RevertUnsentDownloadSubmission(f.ctx, before); err != nil {
			t.Fatal(err)
		}
		sibling := f.jobs(t)[1]
		peer, err := f.runner(t).latestAttempt(f.ctx, sibling.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.MarkAttemptSubmitted(f.ctx, peer.ID, "reserved"); err != nil {
			t.Fatal(err)
		}
		canceled, err := f.runner(t).Cancel(f.ctx, sibling.ID, sibling.Version)
		if !errors.Is(err, ErrSelectionPending) {
			t.Fatal(err)
		}
		if err := f.st.ResolveSubmission(f.ctx, peer.ID, canceled.Version, "not_sent"); err != nil {
			t.Fatal(err)
		}
		return packStep(t, f, ids, 0)
	}
	a.hide = scenario == "released sibling"
	packStep(t, f, ids, 0)
	j := packStep(t, f, ids, 0)
	if !a.hide {
		return j
	}
	a.hide = false
	if j.NextAttemptAt == nil {
		t.Fatal("missing receipt retry")
	}
	now := time.Unix(*j.NextAttemptAt, 0)
	f.cfg.Now = func() time.Time { return now }
	sibling := f.jobs(t)[1]
	canceled, err := f.runner(t).Cancel(f.ctx, sibling.ID, sibling.Version)
	if !errors.Is(err, ErrSelectionPending) || canceled.State != registry.JobCanceled || a.writes != 0 || a.starts != 0 {
		t.Fatalf("cancel while shared add is unresolved: state=%s writes=%d starts=%d err=%v", canceled.State, a.writes, a.starts, err)
	}
	packStep(t, f, ids, 0)
	active := packStep(t, f, ids, 0)
	peer, err := f.runner(t).latestAttempt(f.ctx, sibling.ID)
	if err != nil || peer.FailureClass != nil || peer.SubmittedAt != nil || !slices.Equal(a.selected(strValue(peer.ExternalID)), []int{2}) {
		t.Fatalf("sibling still bound after the original add was confirmed: %s err=%v", strValue(peer.FailureClass), err)
	}
	return active
}

func TestSelectionEndedPackNeedsNewGrantAndNoOtherHolder(t *testing.T) {
	for _, tc := range []string{"alone", "released sibling", "unsent sibling", "active sibling", "pending withdrawal", "old tag reappears"} {
		t.Run(tc, func(t *testing.T) {
			f, a := packFixture(t)
			hash := a.addPack(t, f, "season", 1, 3)
			j := startPackBeforeRemoval(t, f, a, tc)
			old, err := f.runner(t).latestAttempt(f.ctx, j.ID)
			if err != nil || j.State != registry.JobDownloading || old.Tags == nil {
				t.Fatal("initial selection", j.State, err)
			}
			original := a.states[hash]
			delete(a.states, hash)
			cancel := func(job registry.DownloadJob) registry.DownloadJob {
				t.Helper()
				canceled, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version)
				if !errors.Is(err, ErrSelectionPending) || canceled.State != registry.JobCanceled {
					t.Fatalf("cancel=%s err=%v", canceled.State, err)
				}
				return canceled
			}
			canceled := cancel(j)
			if tc == "pending withdrawal" {
				cancel(f.jobs(t)[1])
			}
			if err := f.st.ResolveSubmission(f.ctx, old.ID, canceled.Version, "ended"); err != nil {
				t.Fatal(err)
			}
			resolved, err := f.st.GetAttempt(f.ctx, old.ID)
			if err != nil || strValue(resolved.FailureClass) != "operator_ended" || strValue(resolved.Tags) != *old.Tags || resolved.SubmitCount != 1 {
				t.Fatal("original receipt missing", err)
			}
			ledger, err := f.st.ListAttemptEpisodes(f.ctx, old.ID)
			if err != nil || len(ledger) != 1 {
				t.Fatal("original ledger missing", err)
			}
			f.reopen(t)
			if tc == "old tag reappears" {
				a.states[hash] = original
			} else {
				for i := range a.fileMap[hash] {
					a.fileMap[hash][i].Priority = 1
				}
			}
			writes := a.writes
			next := packJobs(t, f, 2)
			packStep(t, f, next, 0)
			created := packStep(t, f, next, 0)
			if tc == "alone" || tc == "released sibling" || tc == "unsent sibling" {
				fresh, err := f.runner(t).latestAttempt(f.ctx, created.ID)
				if err != nil || created.State != registry.JobDownloading || created.ID == j.ID || fresh.ID == old.ID || fresh.Tags == nil || *fresh.Tags == *old.Tags ||
					a.submit != 2 || a.starts != 2 || !slices.Equal(a.selected(hash), []int{2}) {
					t.Fatalf("replacement=%s wait=%s adds=%d starts=%d selected=%v err=%v", created.State, strValue(created.WaitReason), a.submit, a.starts, a.selected(hash), err)
				}
				if count, err := f.st.CountEventsByTopic(f.ctx, "download.torrent.reopened"); err != nil || count != 1 {
					t.Fatalf("reopened events=%d err=%v", count, err)
				}
				if _, err := f.st.UpdateDownloadObservation(f.ctx, old.ID, old.ExternalState, old.SavePath, old.Category, f.now.Unix(), nil, 1); !errors.Is(err, store.ErrInvalidTransition) {
					t.Errorf("late progress after resolution: %v", err)
				}
				if _, err := f.st.ConfirmDownloadSubmission(f.ctx, old.ID, registry.TorrentOwnershipManaged, old.ExternalState, old.SavePath, old.Category, f.now.Unix()); !errors.Is(err, store.ErrInvalidTransition) {
					t.Errorf("late confirmation after resolution: %v", err)
				}
			} else if created.State == registry.JobDownloading || a.submit != 1 || a.starts != 1 || a.stops != 0 || a.writes != writes {
				t.Fatalf("changed a held or foreign pack: state=%s adds=%d starts=%d writes=%d", created.State, a.submit, a.starts, a.writes)
			}
			if got, err := f.st.GetAttempt(f.ctx, old.ID); err != nil || !reflect.DeepEqual(got, resolved) {
				t.Fatal("replacement changed the resolved attempt", err)
			}
			if got, err := f.st.ListAttemptEpisodes(f.ctx, old.ID); err != nil || !reflect.DeepEqual(got, ledger) {
				t.Fatal("replacement changed the resolved ledger", err)
			}
			wantEvents := 1
			if tc == "unsent sibling" {
				wantEvents = 2
			}
			if count, err := f.st.CountEventsByTopic(f.ctx, "download.attempt.resolved"); err != nil || count != wantEvents {
				t.Fatalf("resolution events=%d err=%v", count, err)
			}
		})
	}
}

func mixedSelection(t *testing.T) (*fixture, *selectAdapter, string, []int64, store.FavoriteReader) {
	t.Helper()
	f, a := packFixture(t)
	f.policy.cfg.AllowPack = rules.PackAuto
	hash := a.addPack(t, f, "mixed", 1, 3)
	account := registry.FavoriteAccount{ServerID: "library", SubjectID: "viewer"}
	policy := registry.FavoritePolicy{Seasons: []int{1}, Kinds: []string{"bt"}, TargetQuality: "1080p", MinQuality: "1080p", AllowPack: true}
	if _, err := f.st.EnableFavoriteFollow(f.ctx, registry.FavoriteEnrollment{Account: account, Policy: policy}); err != nil {
		t.Fatal(err)
	}
	feed := registry.FavoriteSnapshot{Account: account, Complete: true}
	read := func(context.Context) (registry.FavoriteSnapshot, error) { return feed, nil }
	if _, err := f.st.ReconcileFavorites(f.ctx, read); err != nil {
		t.Fatal(err)
	}
	feed.Entries = []registry.FavoriteEntry{{EntryID: "added", TMDBID: 101, MediaType: "tv", Name: "Test Show"}}
	feed.Total = 1
	if _, err := f.st.ReconcileFavorites(f.ctx, read); err != nil {
		t.Fatal(err)
	}
	plan, err := f.runner(t).PlanSelection(f.ctx, f.now, registry.EpisodeKey{MediaType: "tv", TMDBID: 101, Season: 1, Episode: 2}, false)
	if err != nil || len(plan.Created) != 1 {
		t.Fatal("missing follow job", plan.Skipped, err)
	}
	ids := append([]int64{plan.Created[0].ID}, packJobs(t, f, 3)...)
	return f, a, hash, ids, read
}

func TestSelectionManualStartsWhileFavoriteIsUnavailable(t *testing.T) {
	f, a, hash, ids, read := mixedSelection(t)
	a.hide = true
	packStep(t, f, ids, 0)
	follow := packStep(t, f, ids, 0)
	receipt, err := f.runner(t).latestAttempt(f.ctx, follow.ID)
	if err != nil || receipt.SubmissionState != registry.SubmissionUnknown || follow.NextAttemptAt == nil || a.stoppedAdds != 1 || a.starts != 0 {
		t.Fatal("expected a lost receipt for the stopped add", err)
	}
	a.hide = false
	f.reopen(t)
	_, err = f.st.ReconcileFavorites(f.ctx, func(context.Context) (registry.FavoriteSnapshot, error) {
		return registry.FavoriteSnapshot{}, store.ErrFavoriteUnavailable
	})
	if !errors.Is(err, store.ErrFavoriteUnavailable) {
		t.Fatal(err)
	}
	now := time.Unix(*follow.NextAttemptAt, 0)
	f.cfg.Now = func() time.Time { return now }
	manual := packStep(t, f, ids, 1)
	if manual.State != registry.JobDownloading || !slices.Equal(a.selected(hash), []int{3}) || a.starts != 1 || a.stops != 0 || a.submit != 1 {
		t.Fatalf("manual=%s wait=%s selected=%v starts=%d adds=%d", manual.State, strValue(manual.WaitReason), a.selected(hash), a.starts, a.submit)
	}
	if got, err := f.st.GetJob(f.ctx, follow.ID); err != nil || !reflect.DeepEqual(got, follow) {
		t.Fatal("manual selection rewrote the follow job", err)
	}
	if got, err := f.st.GetAttempt(f.ctx, receipt.ID); err != nil || got.SubmitCount != 1 || strValue(got.Tags) != strValue(receipt.Tags) || got.SubmissionState == registry.SubmissionFailed {
		t.Fatal("lost the original submission", err)
	}
	follow = packStep(t, f, ids, 0)
	if strValue(follow.WaitReason) != store.FavoriteSyncRequired || follow.NextAttemptAt == nil || a.starts != 1 || a.stops != 0 {
		t.Fatalf("follow=%s wait=%s", follow.State, strValue(follow.WaitReason))
	}
	if _, err := f.st.ReconcileFavorites(f.ctx, read); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(*follow.NextAttemptAt, 0)
	packStep(t, f, ids, 0)
	resumed := packStep(t, f, ids, 0)
	if resumed.State != registry.JobDownloading || a.submit != 1 || a.starts != 2 || a.stops != 1 || !slices.Equal(a.selected(hash), []int{2, 3}) {
		t.Fatalf("resumed=%s selected=%v starts=%d adds=%d", resumed.State, a.selected(hash), a.starts, a.submit)
	}
	if got, err := f.st.GetAttempt(f.ctx, receipt.ID); err != nil || got.SubmissionState != registry.SubmissionConfirmed || got.SubmitCount != 1 {
		t.Fatal("original submission not confirmed", err)
	}
}

func TestSelectionRunningFavoriteIsNotWithdrawnDuringOutage(t *testing.T) {
	f, a, hash, ids, _ := mixedSelection(t)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	writes := a.writes
	f.reopen(t)
	more := packJobs(t, f, 1)
	packStep(t, f, more, 0)
	packStep(t, f, more, 0)
	if a.starts != 1 || a.stops != 0 || a.writes != writes || !slices.Equal(a.selected(hash), []int{2, 3}) {
		t.Fatalf("modified running selection without a fresh sync: selected=%v starts=%d stops=%d", a.selected(hash), a.starts, a.stops)
	}
}

func TestSelectionEndedLostAddDoesNotAuthorizeQueuedSibling(t *testing.T) {
	f, a := packFixture(t)
	hash := a.addPack(t, f, "removed", 1, 3)
	ids := packJobs(t, f, 2, 3)
	a.hide = true
	packStep(t, f, ids, 0)
	owner := packStep(t, f, ids, 0)
	old, err := f.runner(t).latestAttempt(f.ctx, owner.ID)
	if err != nil || old.SubmissionState != registry.SubmissionUnknown || owner.NextAttemptAt == nil {
		t.Fatal("missing unknown add", err)
	}
	now := time.Unix(*owner.NextAttemptAt, 0)
	f.cfg.Now = func() time.Time { return now }
	delete(a.states, hash)
	a.hide = false
	canceled, err := f.runner(t).Cancel(f.ctx, owner.ID, owner.Version)
	if !errors.Is(err, ErrSelectionPending) {
		t.Fatal(err)
	}
	if err := f.st.ResolveSubmission(f.ctx, old.ID, canceled.Version, "ended"); err != nil {
		t.Fatal(err)
	}
	peer, err := f.runner(t).latestAttempt(f.ctx, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.MarkAttemptSubmitted(f.ctx, peer.ID, "late-send"); !errors.Is(err, store.ErrExists) {
		t.Fatalf("old queue entry could still send: %v", err)
	}
	sibling := packStep(t, f, ids, 1)
	next := packJobs(t, f, 2)
	packStep(t, f, next, 0)
	waiting := packStep(t, f, next, 0)
	if waiting.NextAttemptAt == nil || a.submit != 1 || a.starts != 0 {
		t.Fatalf("recreated while held: state=%s adds=%d starts=%d", waiting.State, a.submit, a.starts)
	}
	if _, err := f.runner(t).Cancel(f.ctx, sibling.ID, sibling.Version); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(*waiting.NextAttemptAt, 0)
	packStep(t, f, next, 0)
	replacement := packStep(t, f, next, 0)
	if replacement.State != registry.JobDownloading || a.submit != 2 || a.starts != 1 || !slices.Equal(a.selected(hash), []int{2}) {
		t.Fatalf("after release: state=%s adds=%d starts=%d selected=%v", replacement.State, a.submit, a.starts, a.selected(hash))
	}
}
