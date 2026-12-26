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
