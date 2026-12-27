package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func agentFixture(t *testing.T) (*setupApplication, *store.Store, *wiringEnv) {
	t.Helper()
	a := fixtureSetup(t)
	e := newWiringEnv(t)
	data := setup.Draft{
		MediaRoot: e.mediaRoot, DefaultDownloaderID: "library",
		Downloaders: []setup.Downloader{{ID: "library", Driver: "qbittorrent", Name: "Home", URL: e.qb.URL, SavePath: e.savePath, Category: "rk", Username: wiringQBUser, Password: wiringQBPass}},
		Indexers:    []setup.Indexer{{ID: "catalog", URL: e.prowlarr.URL, Driver: "prowlarr", Key: setup.Key{APIKey: wiringProwlarrKey}}},
		Saving:      &setup.Saving{Manual: true, Intent: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p"},
		Schedule:    &setup.Schedule{Enabled: true, TimeZone: "UTC"},
	}
	applySetup(t, a, changeSetup(t, a, "init", data))
	st, err := store.Open(filepath.Join(a.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	name, day := "Example", "20200101"
	ctx := context.Background()
	for _, id := range []int64{51, 52} {
		if err = st.CreateTitle(ctx, &registry.Title{TMDBID: id, NameEN: &name, MediaType: "tv", State: registry.StateWatching}); err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{1, 2, 3} {
			if err = st.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: 2, Episode: n, AirDate: &day, State: episodeRowStatePtr(store.EpisodeStateDiscovered)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err = st.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 51, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: intPtrCLI(2), Mode: registry.SaveModeOn, TargetQuality: "1080p"}); err != nil {
		t.Fatal(err)
	}
	return a, st, e
}

func agentChange(t *testing.T, a *setupApplication, id string, d panel.AgentDraft) panel.Change[panel.AgentDraft] {
	t.Helper()
	s, err := a.AgentStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return panel.Change[panel.AgentDraft]{RequestID: id, BaseRevision: s.Revision, Draft: &d}
}

func TestRestrictedAgentQueuePreviewApplyPause(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	a, st, e := agentFixture(t)
	pc, qc := e.counts()
	for _, id := range []int64{51, 52} {
		d := panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: id, Season: 2, Episode: 2}
		c := agentChange(t, a, fmt.Sprintf("episode-%d", id), d)
		v, err := a.AgentPreview(ctx, c)
		if err != nil || v.Count != 1 {
			t.Fatalf("preview=%+v %v", v, err)
		}
		if jobs, err := st.ListJobs(ctx, store.JobFilter{TMDBID: id}); err != nil || len(jobs) != 0 {
			t.Fatalf("preview wrote jobs %+v", jobs)
		}
		r, err := a.AgentApply(ctx, c)
		if err != nil || r.Count != 1 || r.JobID <= 0 || r.Version <= 0 {
			t.Fatalf("apply=%+v %v", r, err)
		}
		if repeated, err := a.AgentApply(ctx, c); err != nil || !reflect.DeepEqual(repeated, r) {
			t.Fatalf("replay=%+v %v", repeated, err)
		}
		jobs, err := st.ListJobs(ctx, store.JobFilter{TMDBID: id})
		if err != nil || len(jobs) != 1 || *jobs[0].Episode != 2 || (id == 51) != (jobs[0].Authorization == registry.JobAuthorizationIntent) {
			t.Fatalf("wrong scope %+v", jobs)
		}
		pause := panel.AgentDraft{Action: panel.ActionPause, JobID: r.JobID, IfVersion: r.Version}
		waiting, err := a.AgentApply(ctx, agentChange(t, a, fmt.Sprintf("pause-%d", id), pause))
		if err != nil || waiting.State != "waiting" {
			t.Fatalf("pause=%+v %v", waiting, err)
		}
		if _, err = a.AgentApply(ctx, agentChange(t, a, fmt.Sprintf("stale-%d", id), pause)); !errors.Is(err, panel.ErrConflict) {
			t.Fatalf("stale version %v", err)
		}
		d.Action = panel.ActionWhy
		why, err := a.AgentPreview(ctx, panel.Change[panel.AgentDraft]{Draft: &d})
		if err != nil || why.Reason != registry.PausedByAgent || why.Version != waiting.Version {
			t.Fatalf("why=%+v %v", why, err)
		}
		retry := panel.AgentDraft{Action: panel.ActionRetry, JobID: r.JobID, IfVersion: why.Version}
		got, err := a.AgentApply(ctx, agentChange(t, a, fmt.Sprintf("retry-%d", id), retry))
		if err != nil || got.State != "requested" {
			t.Fatalf("retry=%+v %v", got, err)
		}
	}
	if p, q := e.counts(); p != pc || !reflect.DeepEqual(q, qc) {
		t.Fatal("local queue operations reached a service")
	}
}

func TestRestrictedAgentPreferenceAndVerifiedTargetsOnly(t *testing.T) {
	a, _, _ := agentFixture(t)
	ctx := context.Background()
	for _, d := range []panel.AgentDraft{
		{DefaultDownloaderID: "missing"},
		{Action: panel.ActionPreference, Preferred: "720p"},
		{Action: panel.ActionSubmit, TMDBID: 52, Season: 2, Episode: 1, InboxID: "../file"},
		{Action: panel.ActionSubmit, TMDBID: 52, Season: 2, Episode: 1, AcceptUnknownSeeders: true},
	} {
		if _, err := a.AgentApply(ctx, agentChange(t, a, "denied", d)); err == nil {
			t.Fatalf("allowed %+v", d)
		}
	}
	v, err := a.AgentApply(ctx, agentChange(t, a, "preference", panel.AgentDraft{Action: panel.ActionPreference, Preferred: "1080p"}))
	if err != nil || v.Revision == "" {
		t.Fatal(err)
	}
	view := adminStatus(t, a)
	if view.Draft.Saving.Preferred != "1080p" || view.Draft.Saving.Minimum != "1080p" || view.Draft.Saving.Follow {
		t.Fatal("changed more than preferred quality")
	}
	doc, err := config.LoadSources(filepath.Join(a.dir, rules.SourcesFile))
	if err != nil {
		t.Fatal(err)
	}
	d := doc.Downloaders[0]
	if err := setup.RecordVerification(d, config.Credentials{DataDir: a.dir}, true); err != nil {
		t.Fatal(err)
	}
	ok, err := a.AgentApply(ctx, agentChange(t, a, "same", panel.AgentDraft{DefaultDownloaderID: d.ID}))
	if err != nil || ok.DefaultDownloaderID != d.ID {
		t.Fatalf("verified change %+v %v", ok, err)
	}
}

func TestInboxIDBindsRegularFileContent(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "inbox")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	content := []byte("example")
	id := fmt.Sprintf("%x", sha256.Sum256(content))
	path := filepath.Join(root, id+".torrent")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inboxTorrent(dir, id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inboxTorrent(dir, id); err == nil {
		t.Fatal("accepted changed file")
	}
	outside := filepath.Join(dir, "another")
	if err := os.WriteFile(outside, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Skip(err)
	}
	if _, err := inboxTorrent(dir, id); err == nil {
		t.Fatal("accepted symlink")
	}
}

func TestRestrictedAgentRetryNeedsCurrentRoute(t *testing.T) {
	ctx := context.Background()
	a, st, services := agentFixture(t)
	submitted, err := a.AgentApply(ctx, agentChange(t, a, "one-episode", panel.AgentDraft{
		Action: panel.ActionSubmit, TMDBID: 52, Season: 2, Episode: 1,
	}))
	if err != nil || submitted.JobID <= 0 {
		t.Fatal(submitted, err)
	}
	job, err := st.TransitionJob(ctx, submitted.JobID, submitted.Version, registry.JobFailed, registry.JobTransition{ErrorClass: "no_candidate"})
	if err != nil {
		t.Fatal(err)
	}
	retry := panel.AgentDraft{Action: panel.ActionRetry, JobID: job.ID, IfVersion: job.Version}
	initial := agentChange(t, a, "first-retry", retry)
	if r, err := a.AgentPreview(ctx, initial); err != nil || r.State != "requested" {
		t.Fatal(r, err)
	}
	applySetup(t, a, changeSetup(t, a, "remove-manual", setup.Draft{
		ConfirmRoutes: true,
		Saving:        &setup.Saving{Intent: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p"},
	}))
	beforeSearch, beforeDevice := services.counts()
	if _, err := a.AgentApply(ctx, initial); !errors.Is(err, panel.ErrConflict) {
		t.Fatalf("stale setup revision: %v", err)
	}
	current := agentChange(t, a, "repeat-retry", retry)
	if _, err := a.AgentPreview(ctx, current); !errors.Is(err, panel.ErrDenied) {
		t.Errorf("manual route revoked before preview: %v", err)
	}
	if _, err := a.AgentApply(ctx, current); !errors.Is(err, panel.ErrDenied) {
		t.Errorf("manual route revoked before retry: %v", err)
	}
	if after, err := st.GetJob(ctx, job.ID); err != nil || after.Version != job.Version || after.State != job.State {
		t.Errorf("denied retry changed job: %+v, %v", after, err)
	}
	if n, d := services.counts(); n != beforeSearch || !reflect.DeepEqual(d, beforeDevice) {
		t.Error("retry contacted external services")
	}
}

func TestRestrictedAgentSubmitResolvesEachEpisode(t *testing.T) {
	ctx := context.Background()
	for _, whole := range []bool{false, true} {
		t.Run(fmt.Sprintf("season=%t", whole), func(t *testing.T) {
			a, st, services := agentFixture(t)
			day := "20200101"
			for ep := 1; ep <= 4; ep++ {
				if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 51, Season: 1, Episode: ep, AirDate: &day, State: episodeRowStatePtr(store.EpisodeStateDiscovered)}); err != nil {
					t.Fatal(err)
				}
			}
			if whole {
				for _, ep := range []int{2, 3} {
					i, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{
						TMDBID: 51, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: intPtrCLI(1),
						Episode: intPtrCLI(ep), Mode: registry.SaveModeOn, TargetQuality: "1080p",
					})
					if err != nil {
						t.Fatal(err)
					}
					if ep == 3 {
						if _, err = st.PauseSaveIntent(ctx, i.ID, i.Revision); err != nil {
							t.Fatal(err)
						}
					}
				}
				if _, err := st.CreateSaveOff(ctx, registry.SaveIntentKey{TMDBID: 51, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: 1, Episode: 4}); err != nil {
					t.Fatal(err)
				}
			}
			want := map[int]registry.JobAuthorization{1: registry.JobAuthorizationManual}
			d := panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 51, Season: 1, Episode: 1}
			if whole {
				d.Episode = 0
				want[2] = registry.JobAuthorizationIntent
			}
			c := agentChange(t, a, "first-season", d)
			pc, qc := services.counts()
			preview, err := a.AgentPreview(ctx, c)
			if err != nil || preview.Count != len(want) || preview.Reason != "" {
				t.Fatalf("preview count=%d reason=%s error=%v", preview.Count, preview.Reason, err)
			}
			if p, q := services.counts(); p != pc || !reflect.DeepEqual(q, qc) {
				t.Fatal("preview contacted a service")
			}
			if jobs, err := st.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
				t.Fatal("preview changed queue", err)
			}
			applied, err := a.AgentApply(ctx, c)
			if err != nil || applied.Count != preview.Count || applied.JobID <= 0 || applied.Reason != "" {
				t.Fatalf("applied count=%d reason=%s error=%v", applied.Count, applied.Reason, err)
			}
			if again, err := a.AgentApply(ctx, c); err != nil || !reflect.DeepEqual(again, applied) {
				t.Fatal("submission replay changed the result", err)
			}
			jobs, err := st.ListJobs(ctx, store.JobFilter{})
			if err != nil || len(jobs) != len(want) {
				t.Fatal("wrong number of submitted jobs", len(jobs), err)
			}
			for _, job := range jobs {
				if job.Season == nil || *job.Season != 1 || job.Episode == nil || want[*job.Episode] != job.Authorization {
					t.Fatal("wrong episode or authorization", job.ID)
				}
				delete(want, *job.Episode)
			}
		})
	}
}

func TestRestrictedAgentRequiresManualConsentOutsidePlan(t *testing.T) {
	ctx := context.Background()
	a, st, _ := agentFixture(t)
	applySetup(t, a, changeSetup(t, a, "intent-only", setup.Draft{
		Saving: &setup.Saving{Intent: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p"},
	}))
	day := "20200101"
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 51, Season: 1, Episode: 1, AirDate: &day, State: episodeRowStatePtr(store.EpisodeStateDiscovered)}); err != nil {
		t.Fatal(err)
	}
	c := agentChange(t, a, "unplanned", panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 51, Season: 1, Episode: 1})
	if _, err := a.AgentPreview(ctx, c); !errors.Is(err, panel.ErrDenied) {
		t.Fatal("preview accepted an unauthorized episode", err)
	}
	if _, err := a.AgentApply(ctx, c); !errors.Is(err, panel.ErrDenied) {
		t.Fatal("apply accepted an unauthorized episode", err)
	}
	if jobs, err := st.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatal("unauthorized episode changed queue", err)
	}
}

func TestAgentPreferencePreviewWithoutDownloader(t *testing.T) {
	a := fixtureSetup(t)
	applySetup(t, a, changeSetup(t, a, "save", setup.Draft{
		MediaRoot: t.TempDir(),
		Saving:    &setup.Saving{Manual: true, Intent: true, Kinds: []string{"pan"}, Preferred: "2160p", Minimum: "1080p"},
	}))
	ctx := context.Background()
	change := agentChange(t, a, "prefer", panel.AgentDraft{Action: panel.ActionPreference, Preferred: "1080p"})
	want := &panel.PreferenceChange{Previous: []string{"2160p"}, Preferred: "1080p", NewJobsOnly: true}
	preview, err := a.AgentPreview(ctx, change)
	if err != nil || !preview.Safe() || !reflect.DeepEqual(preview.Preference, want) || preview.Revision != change.BaseRevision {
		t.Fatalf("missing preference change in preview: %v %v", preview.Preference, err)
	}
	if got := adminStatus(t, a).Draft.Saving.Preferred; got != "2160p" {
		t.Fatalf("preview applied %q", got)
	}
	for range 2 {
		applied, err := a.AgentApply(ctx, change)
		if err != nil || !applied.Safe() || applied.Revision == change.BaseRevision || !reflect.DeepEqual(applied.Preference, want) {
			t.Fatalf("preference receipt lost original values: %v %v", applied.Preference, err)
		}
	}
	if got := adminStatus(t, a).Draft.Saving; got.Preferred != "1080p" || got.Minimum != "1080p" {
		t.Fatal("wrong saved preference or minimum")
	}
}
