package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func (f *v3Run) library(t *testing.T, files map[string]string, registered int) []registry.Artifact {
	t.Helper()
	seen := make(map[string]string)
	err := filepath.WalkDir(f.media, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() || path != filepath.Join(f.media, "tv", "Harbor Lights (2024)", d.Name()) {
			t.Fatalf("unexpected media path for %q", d.Name())
		}
		body, err := os.ReadFile(path)
		seen[d.Name()] = string(body)
		return err
	})
	if err != nil || !maps.Equal(seen, files) {
		t.Fatalf("library files differ (got %d, want %d, read failed=%t)", len(seen), len(files), err != nil)
	}
	rows, err := f.stack.store.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{})
	if err != nil || len(rows) != registered {
		t.Fatalf("registrations=%d, want %d: %v", len(rows), registered, err)
	}
	jobs := f.jobs(t)
	for _, row := range rows {
		if row.TMDBID == nil || *row.TMDBID != v3Title || row.Season == nil || *row.Season != 2 || row.Episode == nil || row.Path == nil {
			t.Fatalf("artifact %d has the wrong title or episode", row.ID)
		}
		name := filepath.Base(*row.Path)
		prefix := fmt.Sprintf("Harbor Lights S02E%02d.", *row.Episode)
		if !strings.HasPrefix(name, prefix) || *row.Path != filepath.Join(f.media, "tv", "Harbor Lights (2024)", name) ||
			seen[name] == "" || "."+derefString(row.Kind) != filepath.Ext(name) {
			t.Fatalf("artifact %d does not match the published episode %d", row.ID, *row.Episode)
		}
		if derefString(row.Kind) == "mp4" && *row.Episode > 1 {
			if row.TaskID == nil || *row.TaskID != jobs[*row.Episode].ID || row.VerifiedAt == nil ||
				row.Bytes == nil || *row.Bytes != int64(len(seen[name])) || row.Scanned == nil || *row.Scanned {
				t.Fatalf("missing verification, byte count or pending scan for artifact %d", row.ID)
			}
		}
	}
	t.Logf("library files=%d registrations=%d", len(seen), len(rows))
	return rows
}

func (f *v3Run) seedLibrary(t *testing.T) map[string]string {
	t.Helper()
	dir := filepath.Join(f.media, "tv", "Harbor Lights (2024)")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files := make(map[string]string)
	for ep, kind := range []string{"mp4", "strm", "strm"} {
		name := fmt.Sprintf("Harbor Lights S02E%02d.%s", ep+1, kind)
		body := fmt.Sprintf("https://play.example/s2/e%d\n", ep+1)
		if kind == "mp4" {
			body = "S02E01 1080p original\n"
		}
		files[name] = body
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		a := &registry.Artifact{
			TMDBID: int64PtrCLI(v3Title), Season: intPtrCLI(2), Episode: intPtrCLI(ep + 1), Path: &path, Kind: &kind,
		}
		if err := f.stack.store.WriteArtifact(f.ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func (f *v3Run) noSecrets(t *testing.T) {
	t.Helper()
	events, err := f.stack.store.EventsSince(f.ctx, 0, 1000)
	if err != nil || len(events) == 0 || !strings.Contains(f.log.String(), "download.job_transition") {
		t.Fatalf("missing event or log evidence: %v", err)
	}
	check := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		if containsSecret(s) || strings.Contains(s, v3Token) || strings.Contains(s, "private-guid-") ||
			strings.Contains(s, "fixture-salt") || strings.Contains(s, "fixture-key") {
			t.Fatal("credentials or private release identifier leaked into a diagnostic")
		}
	}
	check(f.log.String())
	check(events)
	for ep, j := range f.jobs(t) {
		check([]any{j, j.Route})
		attempts, err := f.stack.store.ListAttempts(f.ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		check(attempts)
		for _, a := range attempts {
			ledger, err := f.stack.store.ListAttemptEpisodes(f.ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			check(ledger)
		}
		report, err := decision.Read(f.ctx, f.stack.store, decision.Filter{TMDBID: v3Title, Season: 2, Episode: ep, Limit: 10})
		if err != nil || len(report.Jobs) != 1 {
			t.Fatalf("missing E%d diagnostic: %v", ep, err)
		}
		check(report)
	}
}

func (f *v3Run) planMissingEpisodes(t *testing.T) map[string]string {
	t.Helper()
	for _, ep := range []int{1, 2, 3, 5} {
		f.episode(t, ep, strPtr("20240101"))
	}
	f.episode(t, 4, strPtr("29990101"))
	f.episode(t, 6, nil)
	if err := f.stack.store.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: v3Title, Season: 1, Episode: 1, AirDate: strPtr("20230101")}); err != nil {
		t.Fatal(err)
	}
	original := f.seedLibrary(t)
	_, created, err := f.stack.store.AddExclusion(f.ctx, registry.LocalSaveExclusion{
		TMDBID: v3Title, MediaType: "tv", Season: intPtrCLI(2), Episode: intPtrCLI(5), Reason: "skip finale",
	})
	if err != nil || !created {
		t.Fatal("exclude episode 5", err)
	}

	f.sync(t)
	f.plan(t)
	f.enable(t)
	for range 2 {
		f.open(t, "a")
		if s := f.sync(t).Favorites; s == nil || s.Created != 0 || s.Count != 1 || s.Reason != "" {
			t.Fatalf("baseline changed across restart: %+v", s)
		}
		f.plan(t)
	}
	f.feed(v3OldFavorite, v3Favorite)
	if s := f.sync(t).Favorites; s == nil || s.Created != 1 || s.Count != 2 || s.Reason != "" {
		t.Fatalf("new favorite: %+v", s)
	}
	if s := f.sync(t).Favorites; s == nil || s.Created != 0 {
		t.Fatalf("replayed favorite: %+v", s)
	}
	intents, err := f.stack.store.ListSaveIntents(f.ctx, 0, true)
	if err != nil || len(intents) != 1 || intents[0].Mode != registry.SaveModeFollowFavorite ||
		intents[0].TMDBID != v3Title || !slices.Equal(intents[0].AllowedSeasons, []int{2}) {
		t.Fatalf("wrong consent for new favorite: %+v %v", intents, err)
	}
	f.rules(t, strings.Replace(v3Rules("bt, pan", "1080p"), "routing:\n", "routing:\n  - {when: {origin: US}, prefer: [cms]}\n", 1))
	if denied := f.plan(t); !slices.ContainsFunc(denied.Skipped, func(s download.PlanSkip) bool {
		return s.Season == 2 && s.Episode == 2 && s.Reason == "route_permission"
	}) {
		t.Fatalf("missing route denial: %v", denied.Skipped)
	}
	f.rules(t, v3Rules("bt, pan", "1080p"))
	plan := f.plan(t, 2, 3)
	reasons := map[int]string{}
	for _, skip := range plan.Skipped {
		if skip.Season == 2 {
			reasons[skip.Episode] = skip.Reason
		}
	}
	if !maps.Equal(reasons, map[int]string{1: "local_present", 4: "episode_unaired", 5: "exclusion", 6: "episode_dates_missing"}) {
		t.Fatalf("unexpected skips %v", reasons)
	}
	if len(f.a.counts())+len(f.b.counts())+len(f.index.counts()) != 0 {
		t.Fatal("planning contacted an external download service")
	}
	return original
}

func (f *v3Run) checkSearch(t *testing.T) {
	t.Helper()
	search, err := decision.Read(f.ctx, f.stack.store, decision.Filter{TMDBID: v3Title, Season: 2, Episode: 2, Limit: 10})
	if err != nil || search.LastSearch == nil || !search.LastSearch.Partial || f.index.counts()["/api/v1/search/1"] == 0 || f.index.counts()["/api/v1/search/2"] == 0 {
		t.Fatalf("missing timeout or healthy source evidence: %v %v", search.LastSearch, err)
	}
	var timeout, healthy bool
	disabled := map[int]bool{}
	for _, round := range search.Rounds {
		for _, src := range round.Sources {
			switch src.IndexerID {
			case 1:
				timeout = timeout || src.Reason == "timeout"
			case 2:
				healthy = healthy || src.Status == "ok" && src.Returned > 0
			case 3, 4, 5, 6:
				disabled[src.IndexerID] = src.Status == "disabled"
			}
		}
	}
	if !timeout || !healthy || !maps.Equal(disabled, map[int]bool{3: true, 4: true, 5: true, 6: true}) {
		t.Fatalf("indexer diagnostics: timeout=%t healthy=%t disabled=%v", timeout, healthy, disabled)
	}
}

func (f *v3Run) checkPanBlocked(t *testing.T, episodes ...int) {
	t.Helper()
	runner := f.stack.downloadRunner.(*download.Runner)
	for _, ep := range episodes {
		batch, err := runner.PlanEpisodes(f.ctx, time.Now(), download.ManualRequest{TMDBID: v3Title, Season: 2, Episodes: []int{ep}, Source: "pan"})
		if !errors.Is(err, download.ErrAuthorization) || len(batch.Plans) != 1 || batch.Plans[0].SkipReason != "active_job" {
			t.Fatalf("E%d manual delivery was not blocked: %v", ep, err)
		}
	}
}

func (f *v3Run) stopFollowing(t *testing.T, done map[int]registry.DownloadJob, want map[string]string) {
	t.Helper()
	f.feed()
	if s := f.sync(t).Favorites; s == nil || s.Ended != 1 || s.Count != 0 || s.Reason != "" {
		t.Fatalf("trusted removal: %+v", s)
	}
	f.plan(t)
	rows := f.library(t, want, len(want))
	for _, j := range done {
		_, l := f.attempt(t, j)
		if l.ArtifactID == nil {
			t.Fatal("missing registration")
		}
		if _, err := f.stack.store.FavoriteRetention(f.ctx, *l.ArtifactID); err != nil {
			t.Fatalf("E%d lost retention after unfollow: %v", *j.Episode, err)
		}
	}
	err := f.stack.store.WithUnprotectedSaveCoordinate(f.ctx, v3Title, 0, 0, func() error {
		return errors.New("whole-title cleanup was allowed")
	})
	if !errors.Is(err, store.ErrSaveIntentProtected) {
		t.Fatal("unfollow did not block whole-title cleanup", err)
	}
	for _, row := range rows {
		if row.TaskID == nil {
			continue
		}
		if removed, err := f.stack.store.DeleteUnprotectedArtifactChecked(f.ctx, row); removed || !errors.Is(err, store.ErrSaveIntentProtected) {
			t.Fatalf("cleanup of retained artifact %d removed=%t err=%v", row.ID, removed, err)
		}
	}
	f.library(t, want, len(want))
}

func TestV3AcceptanceFavoriteToLibrary(t *testing.T) {
	v3Tools(t)
	testFavoriteBTSwitch(t, "", "")
}

func testFavoriteBTSwitch(t *testing.T, uhd, hd string) {
	t.Helper()
	pack := v3TorrentWithVideo("1080p", hd, 5, 3, 2, 1)
	single := v3TorrentWithVideo("2160p", uhd, 2)
	next := v3TorrentWithVideo("2160p", uhd, 4)
	f := v3Services(t, true, pack, single, next)
	original := f.planMissingEpisodes(t)
	f.a.loseReceipt.Store(true)
	waiting := f.until(t, map[int]registry.JobState{2: registry.JobWaiting, 3: registry.JobWaiting})
	ids := map[int]int64{}
	for ep, job := range waiting {
		a, _ := f.attempt(t, job)
		if derefString(job.WaitReason) != "add_unknown" || job.NextAttemptAt == nil || a.SubmissionState != registry.SubmissionUnknown ||
			a.DownloaderInstanceID != "a" || a.SubmitCount != 1 || a.SubmittedAt == nil {
			t.Fatalf("E%d missing original submission evidence: state=%s reason=%s", ep, a.SubmissionState, derefString(job.WaitReason))
		}
		ids[ep] = a.ID
		t.Logf("S02E%02d job=%d attempt=%d instance=%s receipt=%s", ep, job.ID, a.ID, a.DownloaderInstanceID, a.SubmissionState)
	}
	if f.a.counts()["torrents/add"] != 2 || len(f.b.counts()) != 0 {
		t.Fatalf("lost replies A=%v B=%v", f.a.counts(), f.b.counts())
	}
	f.checkSearch(t)
	searches := f.index.counts()
	for drive := range f.drives {
		f.deliver(t, drive, 2, "2160p", "2160p")
		f.deliver(t, drive, 3, "2160p", "2160p")
	}
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	f.plan(t)
	f.checkPanBlocked(t, 2, 3)
	polls := f.a.counts()["torrents/info"]
	f.until(t, map[int]registry.JobState{2: registry.JobQueued, 3: registry.JobQueued})
	unresolved := f.until(t, map[int]registry.JobState{2: registry.JobWaiting, 3: registry.JobWaiting})
	for ep, j := range unresolved {
		a, _ := f.attempt(t, j)
		if derefString(j.WaitReason) != "add_unknown" || a.ID != ids[ep] || a.SubmitCount != 1 || j.NextAttemptAt == nil {
			t.Fatalf("E%d lost reconciliation state after restart", ep)
		}
	}
	if f.a.counts()["torrents/info"] < polls+2 || f.a.counts()["torrents/add"] != 2 || len(f.b.counts()) != 0 {
		t.Fatalf("missing receipt check on original device: A=%v B=%v", f.a.counts(), f.b.counts())
	}
	f.a.loseReceipt.Store(false)
	f.until(t, map[int]registry.JobState{2: registry.JobDownloading, 3: registry.JobDownloading})
	f.a.finish(t, single, 0)
	f.a.checkStart(t, pack, 1)
	f.a.finish(t, pack, 1)
	f.untilIngest(t, 2, registry.IngestPublished)
	want := maps.Clone(original)
	want["Harbor Lights S02E02.4K.mp4"] = single.contents[0]
	want["Harbor Lights S02E03.1080p.mp4"] = pack.contents[1]
	f.library(t, want, len(original))
	before := f.a.counts()
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	f.recover(t)
	f.plan(t)
	f.advance(t)
	f.library(t, want, len(want))
	done := f.jobs(t)
	for ep, j := range done {
		a, l := f.attempt(t, j)
		rel, i, w, h, quality := single, 0, 3840, 2160, "2160p"
		if ep == 3 {
			rel, i, w, h, quality = pack, 1, 1920, 1080, "1080p"
		}
		if j.ID != waiting[ep].ID || a.ID != ids[ep] || j.State != registry.JobCompleted ||
			a.DownloaderInstanceID != "a" || a.SubmissionState != registry.SubmissionConfirmed || a.SubmitCount != 1 || derefString(a.ExternalID) != rel.hash {
			t.Fatalf("E%d lost original job, submission or instance", ep)
		}
		if l.SourceFileIndex == nil || *l.SourceFileIndex != i || l.MeasuredWidth != w || l.MeasuredHeight != h || l.MeasuredQuality != quality ||
			derefString(l.SHA256) != fmt.Sprintf("%x", sha256.Sum256([]byte(rel.contents[i]))) || l.ArtifactID == nil {
			t.Fatalf("E%d wrong file, probe, digest or registration", ep)
		}
		t.Logf("S02E%02d job=%d attempt=%d file=%d measured=%dx%d artifact=%d", ep, j.ID, a.ID, *l.SourceFileIndex, l.MeasuredWidth, l.MeasuredHeight, *l.ArtifactID)
	}
	if len(done) != 2 || before["torrents/add"] != 2 || !maps.Equal(before, f.a.counts()) || len(f.b.counts()) != 0 || !maps.Equal(searches, f.index.counts()) {
		t.Fatalf("duplicate work on recovery: index=%v A=%v B=%v", f.index.counts(), f.a.counts(), f.b.counts())
	}
	t.Logf("first two episodes: index=%v A=%v B=%v", searches, before, f.b.counts())

	f.episode(t, 4, strPtr("20240201"))
	f.plan(t, 4)
	f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted, 4: registry.JobDownloading})
	f.b.finish(t, next, 0)
	done = f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted, 4: registry.JobCompleted})
	a, _ := f.attempt(t, done[4])
	if a.DownloaderInstanceID != "b" || derefString(a.ExternalID) != next.hash || f.b.counts()["torrents/add"] != 1 || !maps.Equal(before, f.a.counts()) {
		t.Fatalf("new episode went to wrong device: A=%v B=%v", f.a.counts(), f.b.counts())
	}
	t.Logf("S02E04 job=%d attempt=%d instance=%s B=%v", done[4].ID, a.ID, a.DownloaderInstanceID, f.b.counts())
	want["Harbor Lights S02E04.4K.mp4"] = next.contents[0]
	f.stopFollowing(t, done, want)
	f.noSecrets(t)
}
