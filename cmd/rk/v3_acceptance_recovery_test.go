package main

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestV3AcceptanceManualPackCancelOne(t *testing.T) {
	pack := v3Torrent("1080p", 3, 1, 2)
	f := newV3Run(t, false, pack)
	f.sources, _, _ = strings.Cut(f.sources, "indexers:")
	f.open(t, "a")
	for _, ep := range []int{1, 2, 3} {
		f.episode(t, ep, strPtr("20240101"))
	}
	files := f.seedLibrary(t)
	runner := f.stack.downloadRunner.(*download.Runner)
	req := download.ManualRequest{
		TMDBID: v3Title, Season: 2, Episodes: []int{2, 3}, Source: "bt",
		Torrent: []byte("magnet:?xt=urn:btih:" + pack.hash), AcceptUnknownSeeders: true,
	}
	if _, err := runner.PlanEpisodes(f.ctx, time.Now(), req); err == nil || len(f.jobs(t)) != 0 || len(f.a.counts()) != 0 {
		t.Fatal("magnet without manifest was accepted")
	}
	req.Torrent, req.DryRun, req.AcceptUnknownSeeders = pack.torrent, true, false
	preview, err := runner.PlanEpisodes(f.ctx, time.Now(), req)
	if err != nil || len(preview.Files) != 3 ||
		!preview.Files[0].Selected || preview.Files[1].Selected || !preview.Files[2].Selected ||
		len(f.jobs(t)) != 0 || f.a.counts()["torrents/add"] != 0 {
		t.Fatalf("incorrect pack preview: files=%v err=%v", preview.Files, err)
	}
	req.DryRun, req.AcceptUnknownSeeders = false, true
	f.a.oldAPI.Store(true)
	if _, err := runner.PlanEpisodes(f.ctx, time.Now(), req); err == nil || len(f.jobs(t)) != 0 || f.a.counts()["torrents/add"] != 0 {
		t.Fatal("started a pack without file selection support")
	}
	f.a.oldAPI.Store(false)
	batch, err := runner.PlanEpisodes(f.ctx, time.Now(), req)
	if err != nil || len(batch.Plans) != 2 || !batch.Plans[0].Created || !batch.Plans[1].Created {
		t.Fatal("manual selection did not create both episodes", err)
	}
	f.open(t, "b")
	f.recover(t)
	jobs := f.until(t, map[int]registry.JobState{2: registry.JobDownloading, 3: registry.JobDownloading})
	f.a.checkStart(t, pack, 0, 2)
	f.open(t, "b")
	f.recover(t)
	j := f.jobs(t)[2]
	canceled, err := f.stack.downloadRunner.Cancel(f.ctx, j.ID, j.Version)
	if err != nil || canceled.State != registry.JobCanceled {
		t.Fatalf("cancel E02: %s %v", canceled.State, err)
	}
	counts := f.a.counts()
	if _, err := f.stack.downloadRunner.Cancel(f.ctx, canceled.ID, canceled.Version); err != nil || !maps.Equal(counts, f.a.counts()) {
		t.Fatal("second cancellation repeated the external withdrawal", err)
	}
	f.a.finish(t, pack, 0)
	done := f.until(t, map[int]registry.JobState{2: registry.JobCanceled, 3: registry.JobCompleted})
	f.open(t, "b")
	f.recover(t)
	if jobs[3].ID != done[3].ID || f.a.counts()["torrents/add"] != 1 || len(f.b.counts())+len(f.index.counts()) != 0 {
		t.Fatalf("manual import crossed devices, searched, or submitted twice: A=%v B=%v index=%v", f.a.counts(), f.b.counts(), f.index.counts())
	}
	files["Harbor Lights S02E03.1080p.mp4"] = pack.contents[0]
	f.library(t, files, len(files))
	f.noSecrets(t)
}

func TestV3AcceptanceCanceledUnknownKeepsEpisode(t *testing.T) {
	single := v3Torrent("2160p", 2)
	f := newV3Run(t, false, single)
	f.follow(t, 2)
	f.plan(t, 2)
	f.a.loseReceipt.Store(true)
	j := f.until(t, map[int]registry.JobState{2: registry.JobWaiting})[2]
	if derefString(j.WaitReason) != "add_unknown" {
		t.Fatal("expected a lost receipt")
	}
	canceled, err := f.stack.downloadRunner.Cancel(f.ctx, j.ID, j.Version)
	if err != nil || canceled.State != registry.JobCanceled {
		t.Fatalf("cancel unknown: %s %v", canceled.State, err)
	}
	f.deliver(t, "quark", 2, "1080p", "1080p")
	f.open(t, "b")
	f.sync(t)
	before := f.a.counts()["torrents/info"]
	f.recover(t)
	f.plan(t)
	f.checkPanBlocked(t, 2)
	f.advance(t)
	a, _ := f.attempt(t, f.jobs(t)[2])
	if a.SubmissionState != registry.SubmissionUnknown || a.DownloaderInstanceID != "a" ||
		f.a.counts()["torrents/info"] <= before || f.a.counts()["torrents/add"] != 1 || len(f.b.counts()) != 0 {
		t.Fatalf("canceled submission was replayed or forgotten: state=%s A=%v B=%v", a.SubmissionState, f.a.counts(), f.b.counts())
	}
	f.library(t, nil, 0)
}

func TestV3AcceptanceConflictBlocksReplay(t *testing.T) {
	pack := v3Torrent("1080p", 1, 2)
	f := newV3Run(t, false, pack)
	f.follow(t, 2)
	f.plan(t, 2)
	f.until(t, map[int]registry.JobState{2: registry.JobDownloading})
	before := f.a.counts()
	original := f.sources
	f.sources = strings.Replace(f.sources, f.a.root, t.TempDir(), 1)
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	if j := f.jobs(t)[2]; j.State != registry.JobWaiting || derefString(j.WaitReason) != "external_conflict" {
		t.Fatalf("original path changed: state=%s reason=%s", j.State, derefString(j.WaitReason))
	}
	f.a.mu.Lock()
	f.a.transfers[pack.hash].state = "stoppedDL"
	f.a.mu.Unlock()
	f.sources = original
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	f.plan(t)
	f.until(t, map[int]registry.JobState{2: registry.JobDownloading})
	j := f.until(t, map[int]registry.JobState{2: registry.JobWaiting})[2]
	if derefString(j.WaitReason) != "manual_pause" {
		t.Fatalf("paused task: reason=%s", derefString(j.WaitReason))
	}
	f.a.mu.Lock()
	tr := f.a.transfers[pack.hash]
	tr.state = "downloading"
	tr.files[0].Priority = 1
	f.a.mu.Unlock()
	f.until(t, map[int]registry.JobState{2: registry.JobDownloading})
	j = f.until(t, map[int]registry.JobState{2: registry.JobWaiting})[2]
	if derefString(j.WaitReason) != "selection_changed" {
		t.Fatalf("user changed file priorities: reason=%s", derefString(j.WaitReason))
	}
	after := f.a.counts()
	for _, op := range []string{"torrents/add", "torrents/start", "torrents/stop", "torrents/filePrio"} {
		if before[op] != after[op] {
			t.Fatalf("changed user selection: %v -> %v", before, after)
		}
	}
	if after["torrents/info"] <= before["torrents/info"] || len(f.b.counts()) != 0 {
		t.Fatalf("did not check original device only: A=%v B=%v", after, f.b.counts())
	}
	f.library(t, nil, 0)
}

func TestV3AcceptanceTakeoverNeedsTrustedFavorites(t *testing.T) {
	f := newV3Run(t, false)
	f.episode(t, 2, strPtr("20240101"))
	f.feed(v3Favorite)
	f.enable(t)
	st := f.stack.store
	p, err := st.PreviewFavoriteTakeover(f.ctx)
	if err != nil || len(p.Plans) != 1 || p.Plans[0].TMDBID != v3Title || !slices.Equal(p.Plans[0].Seasons, []int{2}) {
		t.Fatalf("preview=%v %v", p.Plans, err)
	}
	f.plan(t)
	result, err := st.ConfirmFavoriteTakeover(f.ctx, p, f.stack.librarySync.client.FetchFavoriteSnapshot)
	if err != nil || result.Created != len(p.Plans) {
		t.Fatalf("takeover=%v %v", result, err)
	}
	for _, tc := range []struct {
		body   string
		reason error
	}{
		{"", store.ErrFavoriteUnavailable},
		{`{"code":0,"data":{"server_id":"library","subject_id":"viewer","total":2,"list":[]}}`, store.ErrFavoriteIncomplete},
		{`{"code":0,"data":{"server_id":"library","subject_id":"other","total":0,"list":[]}}`, store.ErrFavoriteIdentity},
	} {
		f.favorites.Store(tc.body)
		s := f.sync(t)
		if s.Favorites == nil || s.Favorites.Reason != tc.reason.Error() || s.Favorites.Ended != 0 || s.UserStates != 1 {
			t.Fatalf("favorite proof or playback: reason=%v favorite=%v playback=%d", tc.reason, s.Favorites, s.UserStates)
		}
		if yes, err := st.IsFavorited(f.ctx, v3Title); err != nil || !yes {
			t.Fatal("lost previous trusted favorite", err)
		}
		f.plan(t)
	}
	f.feed(v3Favorite)
	f.open(t, "b")
	f.plan(t)
	f.sync(t)
	f.plan(t, 2)
	if len(f.a.counts())+len(f.b.counts()) != 0 {
		t.Fatal("favorite sync submitted a task")
	}
}

func TestV3AcceptanceUnsafeRedirect(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed an indexer redirect to another loopback service")
	}))
	t.Cleanup(sink.Close)
	single := v3Torrent("2160p", 2)
	f := newV3Run(t, false, single)
	f.rules(t, v3Rules("bt", "1080p"))
	f.index.mu.Lock()
	f.index.redirect = sink.URL
	f.index.mu.Unlock()
	f.follow(t, 2)
	f.plan(t, 2)
	j := f.until(t, map[int]registry.JobState{2: registry.JobWaiting})[2]
	if f.index.counts()["/torrent/"+single.hash] == 0 || f.a.counts()["torrents/add"] != 0 || len(f.b.counts()) != 0 {
		t.Fatalf("missing or unsafe failed download: index=%v A=%v B=%v", f.index.counts(), f.a.counts(), f.b.counts())
	}
	if attempts, err := f.stack.store.ListAttempts(f.ctx, j.ID); err != nil || len(attempts) != 0 {
		t.Fatalf("unverified import produced %d attempts: %v", len(attempts), err)
	}
	f.library(t, nil, 0)
	f.noSecrets(t)
}

func TestV3AcceptanceManualOverrideAfterRefollow(t *testing.T) {
	f := newV3Run(t, false)
	f.rules(t, v3Rules("pan", "1080p"))
	f.follow(t, 2, 3)
	off, err := f.stack.store.CreateSaveOff(f.ctx, registry.SaveIntentKey{
		TMDBID: v3Title, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: 2, Episode: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.feed()
	if s := f.sync(t).Favorites; s == nil || s.Ended != 1 {
		t.Fatalf("trusted removal: %+v", s)
	}
	f.open(t, "b")
	f.feed(v3Favorite)
	if s := f.sync(t).Favorites; s == nil || s.Created != 1 {
		t.Fatalf("refollow: %+v", s)
	}
	saved, err := f.stack.store.GetSaveIntent(f.ctx, off.ID)
	if err != nil || saved.Mode != registry.SaveModeOff || saved.Revision != off.Revision || saved.State != off.State {
		t.Fatal("refollow changed a manual decision", err)
	}
	f.plan(t, 3)
	f.deliver(t, "quark", 2, "2160p", "2160p")
	want := map[string]string{"Harbor Lights S02E03.1080p.mp4": f.deliver(t, "quark", 3, "1080p", "1080p")}
	f.until(t, map[int]registry.JobState{3: registry.JobCompleted})
	f.library(t, want, 1)
}
