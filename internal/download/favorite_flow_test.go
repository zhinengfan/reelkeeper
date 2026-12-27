package download

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func followedFixture(t *testing.T) (*fixture, store.FavoriteReader, registry.FavoriteVersion) {
	f := newFixture(t)
	if _, err := f.st.CancelSaveIntent(f.ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	acct := registry.FavoriteAccount{ServerID: "server", SubjectID: "viewer"}
	policy := registry.FavoritePolicy{Seasons: []int{1}, Kinds: []string{"bt"}, TargetQuality: "1080p", MinQuality: "1080p"}
	version, err := f.st.EnableFavoriteFollow(f.ctx, registry.FavoriteEnrollment{Account: acct, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	feed := registry.FavoriteSnapshot{Account: acct, Complete: true}
	read := func(context.Context) (registry.FavoriteSnapshot, error) { return feed, nil }
	if r, err := f.st.ReconcileFavorites(f.ctx, read); err != nil || r.Created != 0 {
		t.Fatalf("baseline %+v %v", r, err)
	}
	feed.Entries = []registry.FavoriteEntry{{EntryID: "added", TMDBID: 101, MediaType: "tv", Name: "Test Show"}}
	feed.Total = 1
	if r, err := f.st.ReconcileFavorites(f.ctx, read); err != nil || r.Created != 1 {
		t.Fatalf("favorite %+v %v", r, err)
	}
	return f, read, version
}

func TestFavoriteTakeoverPreviewsOnlyNewEpisodes(t *testing.T) {
	f := newFixture(t)
	account := registry.FavoriteAccount{ServerID: "server", SubjectID: "viewer"}
	policy := registry.FavoritePolicy{Seasons: []int{1}, FutureSeasons: true, Kinds: []string{"bt"}, TargetQuality: "1080p"}
	if _, err := f.st.EnableFavoriteFollow(f.ctx, registry.FavoriteEnrollment{Account: account, Policy: policy}); err != nil {
		t.Fatal(err)
	}
	feed := registry.FavoriteSnapshot{Account: account, Complete: true, Total: 1, Entries: []registry.FavoriteEntry{{EntryID: "old", TMDBID: 101, MediaType: "tv"}}}
	read := func(context.Context) (registry.FavoriteSnapshot, error) { return feed, nil }
	if result, err := f.st.ReconcileFavorites(f.ctx, read); err != nil || result.Created != 0 {
		t.Fatal(result, err)
	}
	for _, ep := range []registry.Episode{
		{TMDBID: 101, Season: 1, Episode: 2, AirDate: stringPtr("20200101")},
		{TMDBID: 101, Season: 2, Episode: 1, AirDate: stringPtr("20200101")},
		{TMDBID: 101, Season: 2, Episode: 2, AirDate: stringPtr("20200101")},
		{TMDBID: 101, Season: 2, Episode: 3},
		{TMDBID: 101, Season: 3, Episode: 1, AirDate: stringPtr("20200101")},
	} {
		if err := f.st.UpsertEpisode(f.ctx, &ep); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 2; n++ {
		intent, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: intPtr(2), Episode: &n, Mode: registry.SaveModeOn, TargetQuality: "1080p"})
		if err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			_, err = f.st.PauseSaveIntent(f.ctx, intent.ID, intent.Revision)
		} else {
			_, err = f.st.CancelSaveIntent(f.ctx, intent.ID, intent.Revision)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.st.CreateSaveOff(f.ctx, registry.SaveIntentKey{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: 3}); err != nil {
		t.Fatal(err)
	}
	feed.Entries = append(feed.Entries, registry.FavoriteEntry{EntryID: "new", TMDBID: 101, MediaType: "tv"})
	feed.Total++
	if result, err := f.st.ReconcileFavorites(f.ctx, read); err != nil || result.Created != 1 {
		t.Fatal(result, err)
	}
	p, err := f.st.PreviewFavoriteTakeover(f.ctx)
	if err != nil || len(p.UpdatedPlans) != 1 {
		t.Fatal(p, err)
	}
	f.cfg.RefreshDates = func(context.Context, int64, int) string {
		t.Fatal("preview requested dates")
		return ""
	}
	preview, err := f.runner(t).PreviewFavoriteTakeover(f.ctx, f.now, p)
	if err != nil || len(preview.Errors) != 0 || len(preview.Created) != 1 || len(f.jobs(t)) != 0 {
		t.Fatal(preview, err)
	}
	got := preview.Created[0]
	if *got.Season != 2 || *got.Episode != 2 || len(preview.Skipped) != 4 {
		t.Fatal(preview)
	}
	for _, skip := range preview.Skipped {
		want := "manual_decision"
		if skip.Season == 2 && skip.Episode == 3 {
			want = "episode_dates_missing"
		}
		if skip.Reason != want {
			t.Fatal(skip)
		}
	}
	f.cfg.RefreshDates = nil
	if before := f.plan(t); len(before.Created) != 2 || *before.Created[0].Season != 1 || *before.Created[1].Season != 1 {
		t.Fatal("preview changed the existing grants", before)
	}
	if _, err := f.st.ConfirmFavoriteTakeover(f.ctx, p, read); err != nil {
		t.Fatal(err)
	}
	if again, err := f.runner(t).PreviewFavoriteTakeover(f.ctx, f.now, p); err != nil || len(again.Errors) != 0 || len(again.Created) != 0 {
		t.Fatal("counted a season already covered by the grant", again, err)
	}
	after := f.plan(t)
	if len(after.Errors) != 0 || len(after.Created) != 1 || *after.Created[0].Season != *got.Season || *after.Created[0].Episode != *got.Episode || after.Created[0].Route != got.Route {
		t.Fatal("confirmed jobs differ from the preview", after)
	}
}

func TestFavoriteToRegisteredFile(t *testing.T) {
	f, read, version := followedFixture(t)
	link := f.addStrm(t)
	if r := f.plan(t); len(r.Created) != 1 {
		t.Fatalf("plan %+v", r)
	}
	f.runUntil(t, f.runner(t), registry.JobCompleted, 12)
	rows, err := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("registration %+v %v", rows, err)
	}
	if got, err := os.ReadFile(f.strmPath); err != nil || string(got) != string(link) {
		t.Fatal("streaming link changed")
	}
	if result, err := f.st.ReconcileFavorites(f.ctx, read); err != nil || result.Created != 0 {
		t.Fatalf("replay %+v %v", result, err)
	}
	if r := f.plan(t); len(r.Created) != 0 {
		t.Fatalf("duplicate %+v", r)
	}
	if err := f.st.DisableFavoriteFollow(f.ctx, version.Generation); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.FavoriteRetention(f.ctx, rows[0].ID); err != nil {
		t.Fatal("lost saved file protection", err)
	}
	if search, submit, _, _, _, _, _ := f.adapter.counts(); search != 1 || submit != 1 {
		t.Fatalf("search=%d submit=%d", search, submit)
	}
}

type revokeAt struct {
	boundary string
	revoke   func()
}

func (h revokeAt) Boundary(_ context.Context, boundary string, _ map[string]any) error {
	if h.boundary == boundary {
		h.revoke()
	}
	return nil
}

func TestFavoriteRevokedBeforeAction(t *testing.T) {
	for _, boundary := range []string{"submitted_before", "prepared"} {
		t.Run(boundary, func(t *testing.T) {
			f, _, version := followedFixture(t)
			called := false
			f.cfg.Hooks = revokeAt{boundary, func() {
				if !called {
					called = true
					if err := f.st.DisableFavoriteFollow(f.ctx, version.Generation); err != nil {
						t.Fatal(err)
					}
				}
			}}
			if r := f.plan(t); len(r.Created) != 1 {
				t.Fatalf("plan %+v", r)
			}
			runner := f.runner(t)
			for n := 0; n < 12; n++ {
				if _, err := runner.RunDue(f.ctx, 1); err != nil {
					t.Fatal(err)
				}
				if f.jobs(t)[0].State.ClosesCoordinate() {
					break
				}
			}
			if !called {
				t.Fatal("did not reach boundary")
			}
			if _, submit, _, _, _, _, _ := f.adapter.counts(); boundary == "submitted_before" && submit != 0 {
				t.Fatal("submit after revocation")
			}
			if _, err := os.Stat(f.finalPath); !os.IsNotExist(err) {
				t.Fatal("publication after revocation")
			}
			rows, err := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101, Kind: "mp4"})
			if err != nil || len(rows) != 0 {
				t.Fatalf("registered after revocation %+v %v", rows, err)
			}
		})
	}
}

func TestUnverifiedFavoriteFreezesAndRecovers(t *testing.T) {
	f, read, _ := followedFixture(t)
	now := f.now
	f.cfg.Now = func() time.Time { return now }
	fail := func() {
		_, err := f.st.ReconcileFavorites(f.ctx, func(context.Context) (registry.FavoriteSnapshot, error) {
			return registry.FavoriteSnapshot{}, store.ErrFavoriteUnavailable
		})
		if !errors.Is(err, store.ErrFavoriteUnavailable) {
			t.Fatal(err)
		}
	}
	fail()
	if r := f.plan(t); len(r.Created) != 0 {
		t.Fatal("untrusted feed created jobs")
	}
	if _, err := f.st.ReconcileFavorites(f.ctx, read); err != nil {
		t.Fatal(err)
	}
	if r := f.plan(t); len(r.Created) != 1 {
		t.Fatalf("plan %+v", r)
	}
	fail()
	runner := f.runner(t)
	for i := 0; i < 2; i++ {
		if r, err := runner.RunDue(f.ctx, 1); err != nil || len(r.Errors) > 0 {
			t.Fatalf("freeze %+v %v", r, err)
		}
		job := f.jobs(t)[0]
		if job.State != registry.JobWaiting || job.WaitReason == nil || *job.WaitReason != store.FavoriteSyncRequired {
			t.Fatalf("job %+v", job)
		}
		now = now.Add(2 * time.Minute)
	}
	if n, submit, _, _, _, _, _ := f.adapter.counts(); n+submit != 0 {
		t.Fatal("untrusted login started I/O")
	}
	if _, err := f.st.ReconcileFavorites(f.ctx, read); err != nil {
		t.Fatal(err)
	}
	f.runUntil(t, runner, registry.JobCompleted, 13)
}
