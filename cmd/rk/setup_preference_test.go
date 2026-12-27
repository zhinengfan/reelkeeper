package main

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
)

func TestFollowPreferenceKeepsEnrollment(t *testing.T) {
	for _, entry := range []string{"agent", "panel"} {
		t.Run(entry, func(t *testing.T) {
			ctx := context.Background()
			app, st, _, reads := estimateFixture(t, nil)
			path := filepath.Join(app.dir, rules.SourcesFile)
			currentRef := func() string {
				t.Helper()
				s, err := config.LoadSources(path)
				if err != nil {
					t.Fatal(err)
				}
				return s.Automation.FavoriteRef
			}
			ref := currentRef()
			applySetup(t, app, changeSetup(t, app, "adopt", setup.Draft{Takeover: adminStatus(t, app).Favorites.Takeover}))
			if _, err := st.ReconcileFavorites(ctx, estimateFeed); err != nil {
				t.Fatal(err)
			}
			plans := func(id int64) registry.LocalSaveIntent {
				t.Helper()
				rows, err := st.ListSaveIntents(ctx, id, true)
				if err != nil || len(rows) != 1 || rows[0].State != registry.SaveIntentActive {
					t.Fatalf("title=%d active intent missing, count=%d err=%v", id, len(rows), err)
				}
				return rows[0]
			}
			plan := func() []registry.DownloadJob {
				t.Helper()
				policy, err := rules.Load(app.dir)
				if err != nil {
					t.Fatal(err)
				}
				r, _, err := buildDownloadRunner(downloadWiringDeps{Policy: policy, Store: st, DataDir: app.dir, SourcesPath: path})
				if err != nil {
					t.Fatal(err)
				}
				report, err := r.Plan(ctx, time.Now())
				if err != nil || len(report.Errors) != 0 {
					t.Fatalf("planning %v %v", err, report.Errors)
				}
				return report.Created
			}
			first := plans(52)
			jobs := plan()
			if len(jobs) != 3 || jobs[0].TargetQuality != "2160p" {
				t.Fatalf("initial jobs=%d", len(jobs))
			}
			calls := reads.Load()
			switch entry {
			case "agent":
				c := agentChange(t, app, "prefer", panel.AgentDraft{Action: panel.ActionPreference, Preferred: "1080p"})
				if _, err := app.AgentPreview(ctx, c); err != nil {
					t.Fatal(err)
				}
				if r, err := app.AgentApply(ctx, c); err != nil || r.Reason != "" {
					t.Fatalf("preference: %v %s", err, r.Reason)
				}
			case "panel":
				s := adminStatus(t, app).Draft.Saving
				s.Preferred = "1080p"
				c := changeSetup(t, app, "prefer", setup.Draft{Saving: s})
				raw, err := app.AdminPreview(ctx, c)
				if err != nil {
					t.Fatal(err)
				}
				preview := raw.(setupReport)
				applied := applySetup(t, app, c)
				if preview.FollowChange != setup.FollowPreference || !slices.Equal(preview.Changes, []string{rules.RulesFile}) || !slices.Equal(preview.Changes, applied.Changes) {
					t.Fatalf("unexpected document changes %v → %v", preview.Changes, applied.Changes)
				}
			}
			if ref == "" || currentRef() != ref || reads.Load() != calls {
				t.Fatal("changing preference replaced or reauthorized the account")
			}
			live := plans(52)
			if live.FavoriteGeneration == nil || *live.FavoriteGeneration != *first.FavoriteGeneration || live.ID != first.ID || live.Revision != first.Revision ||
				live.MinQuality != "1080p" || live.TargetQuality != "1080p" {
				t.Fatal("preference failed to update in place")
			}
			if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 52, Season: 2, Episode: 4, AirDate: strPtr("20200101")}); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateTitle(ctx, &registry.Title{TMDBID: 53, MediaType: "tv", State: registry.StateWatching}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 53, Season: 2, Episode: 1, AirDate: strPtr("20200101")}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.ReconcileFavorites(ctx, func(ctx context.Context) (registry.FavoriteSnapshot, error) {
				f, _ := estimateFeed(ctx)
				f.Total++
				f.Entries = append(f.Entries, registry.FavoriteEntry{EntryID: "added", MediaType: "tv", TMDBID: 53})
				return f, nil
			}); err != nil {
				t.Fatal(err)
			}
			if next := plans(53); next.TargetQuality != "1080p" || next.MinQuality != "1080p" {
				t.Fatal("new favorite inherited the old preference")
			}
			next := plan()
			if len(next) != 2 || next[0].TargetQuality != "1080p" || next[1].TargetQuality != "1080p" {
				t.Fatalf("new episodes ignored preference, got %d jobs", len(next))
			}
			for _, job := range jobs {
				prior, err := st.GetJob(ctx, job.ID)
				if err != nil || prior.TargetQuality != "2160p" || prior.MinQuality != "1080p" || prior.Version != job.Version {
					t.Fatal("changed a job snapshot", err)
				}
				if d, err := st.CheckJobSaveGrant(ctx, prior, "bt"); err != nil || d.Reason != "" {
					t.Fatal("existing job lost its grant", err, d.Reason)
				}
			}
		})
	}
}

func TestFollowScopePreviewAndRevoke(t *testing.T) {
	app, _, _, reads := estimateFixture(t, nil)
	s := adminStatus(t, app).Draft.Saving
	s.Seasons = []int{1, 2}
	c := changeSetup(t, app, "scope", setup.Draft{Saving: s})
	raw, err := app.AdminPreview(context.Background(), c)
	if err != nil || reads.Load() != 1 {
		t.Fatal("preview contacted the library", err)
	}
	preview := raw.(setupReport)
	if preview.FollowChange != setup.FollowReset || !slices.Contains(preview.Changes, rules.SourcesFile) {
		t.Error("missing change to follow reference")
	}
	applied := applySetup(t, app, c)
	if !slices.Equal(applied.Changes, preview.Changes) {
		t.Fatal("applied different documents from the preview")
	}
	applySetup(t, app, changeSetup(t, app, "revoke", setup.Draft{Library: &setup.Library{Key: setup.Key{Revoke: true}}}))
	if adminStatus(t, app).Draft.Saving.Follow {
		t.Fatal("revoked library still shown as following")
	}
}
