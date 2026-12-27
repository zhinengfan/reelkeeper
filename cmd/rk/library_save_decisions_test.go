package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestLibrarySaveOffScopes(t *testing.T) {
	for _, tt := range []struct {
		name  string
		flags []string
		key   registry.SaveIntentKey
	}{
		{"title", nil, registry.SaveIntentKey{TMDBID: 123, MediaType: "tv", Scope: "title"}},
		{"season", []string{"--season", "2"}, registry.SaveIntentKey{TMDBID: 123, MediaType: "tv", Scope: "season", Season: 2}},
		{"episode", []string{"--season", "2", "--episode", "3"}, registry.SaveIntentKey{TMDBID: 123, MediaType: "tv", Scope: "episode", Season: 2, Episode: 3}},
		{"movie", []string{"--media-type", "movie"}, registry.SaveIntentKey{TMDBID: 123, MediaType: "movie", Scope: "title"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := newSaveTestDir(t)
			args := append([]string{"--config", dir, "--json", "library", "save", "off", "--tmdb", "123"}, tt.flags...)
			before := registrySnapshot(t, dir)
			out, _, err := runRK(t, args...)
			var view struct {
				saveIntentJSON
				Applied bool `json:"applied"`
			}
			if err != nil || json.Unmarshal([]byte(out), &view) != nil || view.Applied || view.ID != 0 ||
				view.Scope != tt.key.Scope || view.Mode != "off" {
				t.Fatalf("preview: %s %v", out, err)
			}
			if !maps.Equal(before, registrySnapshot(t, dir)) {
				t.Fatal("off preview changed the registry")
			}
			st, err := store.OpenExisting(context.Background(), filepath.Join(dir, "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			out, _, err = runRK(t, append(args, "--apply")...)
			if err != nil || json.Unmarshal([]byte(out), &view) != nil || !view.Applied || view.ID <= 0 ||
				view.Mode != "off" || view.State != "active" || view.Revision != 1 {
				t.Fatalf("apply: %s %v", out, err)
			}
			got, err := st.GetSaveIntent(context.Background(), view.ID)
			if err != nil || got.Key() != tt.key || got.Mode != "off" || got.FavoriteGeneration != nil {
				t.Fatalf("stored: %+v %v", got, err)
			}
		})
	}
}

func TestLibrarySaveOffPreservesManualDecisions(t *testing.T) {
	f := newV3Run(t, false)
	f.rules(t, v3Rules("pan", "1080p"))
	f.follow(t, 2, 3, 4)
	s := f.stack.store
	args := []string{"--config", f.dir, "library", "save", "off", "--tmdb", fmt.Sprint(v3Title)}
	plans, err := s.ListSaveIntents(f.ctx, v3Title, false)
	if err != nil || len(plans) != 1 {
		t.Fatal("missing active follow", err)
	}
	if out, _, err := runRK(t, args...); err != nil || !strings.Contains(out, fmt.Sprintf("ends_follow_id=%d", plans[0].ID)) {
		t.Fatalf("title preview: %s %v", out, err)
	}
	season := append(args, "--season", "2", "--apply")
	if out, _, err := runRK(t, season...); err != nil || !strings.Contains(out, "season=2") {
		t.Fatalf("season off: %s %v", out, err)
	}
	manual, err := s.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{
		TMDBID: v3Title, MediaType: "tv", Scope: "episode", Season: intPtrCLI(2), Episode: intPtrCLI(3),
		Mode: "on", TargetQuality: "1080p",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"active", "paused"} {
		if state == "paused" {
			manual, err = s.PauseSaveIntent(f.ctx, manual.ID, manual.Revision)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := runRK(t, append(season, "--episode", "3")...); !errors.Is(err, store.ErrExists) || usageFailure(err) {
			t.Fatalf("overrode %s manual decision: %v", state, err)
		}
		got, err := s.GetSaveIntent(f.ctx, manual.ID)
		if err != nil || got.State != state || got.Revision != manual.Revision || got.Mode != "on" {
			t.Fatalf("manual decision changed: %+v %v", got, err)
		}
		d, err := s.DecideEpisodeSave(f.ctx, registry.EpisodeKey{TMDBID: v3Title, MediaType: "tv", Season: 2, Episode: 3})
		if err != nil || d.Intent.ID != manual.ID || d.AllowsKind("pan") != (state == "active") {
			t.Fatalf("episode did not override season: %s %v", d.Reason, err)
		}
	}
	f.feed()
	f.sync(t)
	f.feed(v3Favorite)
	f.sync(t)
	for ep, want := range map[int]string{2: "intent_off", 3: "intent_paused", 4: "intent_off"} {
		d, err := s.DecideEpisodeSave(f.ctx, registry.EpisodeKey{TMDBID: v3Title, MediaType: "tv", Season: 2, Episode: ep})
		if err != nil || d.Reason != want {
			t.Fatalf("E%d after refollow: %s %v", ep, d.Reason, err)
		}
	}
	f.plan(t)
}

func TestLibrarySaveOffRejectsInvalidTargets(t *testing.T) {
	dir := newSaveTestDir(t)
	for _, args := range [][]string{
		{}, {"--tmdb", "0"}, {"--tmdb", "123", "--season", "0"},
		{"--tmdb", "123", "--season", "2", "--episode", "0"},
		{"--tmdb", "123", "--episode", "3"}, {"--tmdb", "123", "--scope", "season"},
		{"--tmdb", "123", "--media-type", "movie", "--season", "2"},
	} {
		_, _, err := runRK(t, append([]string{"--config", dir, "library", "save", "off", "--apply"}, args...)...)
		if !usageFailure(err) {
			t.Fatalf("off %v: %v", args, err)
		}
	}
	if _, _, err := runRK(t, "--config", dir, "library", "save", "off", "--tmdb", "123", "--mode", "follow_favorite", "--apply"); err == nil {
		t.Fatal("off accepted a mode")
	}
}

func TestLibrarySaveDecisionsRequireExistingRegistry(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"off", "--tmdb", "123"}, {"off", "--tmdb", "123", "--apply"},
		{"release", "--tmdb", "123"}, {"release", "--artifact-id", "1", "--job-id", "2", "--apply"}} {
		out, diag, err := runRK(t, append([]string{"--config", dir, "library", "save"}, args...)...)
		if err == nil || strings.Contains(out+diag+err.Error(), dir) {
			t.Fatal("missing registry was accepted or exposed the private directory")
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Fatal("created a registry in an empty directory")
		}
	}
}

func TestLibrarySaveRelease(t *testing.T) {
	f := newV3Run(t, false)
	f.rules(t, v3Rules("pan", "1080p"))
	f.follow(t, 2, 3)
	f.plan(t, 2, 3)
	files := map[string]string{
		"Harbor Lights S02E02.1080p.mp4": f.deliver(t, "quark", 2, "1080p", "1080p"),
		"Harbor Lights S02E03.1080p.mp4": f.deliver(t, "quark", 3, "1080p", "1080p"),
	}
	done := f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted})
	_, ep := f.attempt(t, done[2])
	if ep.ArtifactID == nil {
		t.Fatal("missing registered file")
	}
	id, job := *ep.ArtifactID, done[2].ID
	s := f.stack.store
	run := func(args ...string) (string, error) {
		t.Helper()
		out, diag, err := runRK(t, append([]string{"--config", f.dir, "library", "save", "release"}, args...)...)
		for _, private := range []string{f.dir, f.media, "Harbor Lights", ".mp4", v3Token} {
			if strings.Contains(out+diag+fmt.Sprint(err), private) {
				t.Fatal("release disclosed private data")
			}
		}
		return out, err
	}
	preview := func(protected bool) {
		t.Helper()
		before := registrySnapshot(t, f.dir)
		out, err := run("--tmdb", fmt.Sprint(v3Title), "--json")
		if !maps.Equal(before, registrySnapshot(t, f.dir)) {
			t.Fatal("release preview changed the registry")
		}
		var list struct {
			Released bool                 `json:"released"`
			Files    []store.RetainedFile `json:"files"`
		}
		if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Released || len(list.Files) != 2 {
			t.Fatalf("preview: %s %v", out, err)
		}
		for _, file := range list.Files {
			if file.ArtifactID == id && file.TMDBID == v3Title && file.Season == 2 && file.Episode == 2 &&
				file.JobID == job && file.Verified && file.ProtectedAfterRelease == protected {
				return
			}
		}
		t.Fatalf("missing file or wrong impact: %s", out)
	}
	preview(true)
	f.stopFollowing(t, done, files)
	preview(false)
	pair := []string{"--artifact-id", fmt.Sprint(id), "--job-id", fmt.Sprint(job)}
	out, err := run(pair...)
	if err != nil || !strings.Contains(out, "S02E02") || !strings.Contains(out, "--apply") {
		t.Fatalf("single file preview: %s %v", out, err)
	}
	for _, args := range [][]string{
		{"--apply"}, {"--tmdb", fmt.Sprint(v3Title), "--apply"},
		{"--artifact-id", fmt.Sprint(id), "--apply"}, {"--job-id", fmt.Sprint(job), "--apply"},
		{"--artifact-id", "0", "--job-id", fmt.Sprint(job), "--apply"},
	} {
		if _, err := run(args...); !usageFailure(err) {
			t.Fatalf("accepted incomplete confirmation %v: %v", args, err)
		}
	}
	if _, err := run("--artifact-id", fmt.Sprint(id), "--job-id", fmt.Sprint(done[3].ID), "--apply"); !errors.Is(err, store.ErrVersionConflict) || usageFailure(err) {
		t.Fatalf("wrong job: %v", err)
	}
	mismatch := ep
	mismatch.LibraryPath = strPtr(filepath.Join(f.media, "other.mp4"))
	if err := s.UpsertAttemptEpisode(f.ctx, mismatch); err != nil {
		t.Fatal(err)
	}
	if out, err := run(pair...); err != nil || !strings.Contains(out, "verified=false") {
		t.Fatalf("missing provenance: %s %v", out, err)
	}
	if _, err := run(append(pair, "--apply")...); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("released without registration proof: %v", err)
	}
	if err := s.UpsertAttemptEpisode(f.ctx, ep); err != nil {
		t.Fatal(err)
	}
	app := &setupApplication{dir: f.dir}
	for _, action := range []panel.AgentAction{"off", "release"} {
		change := panel.Change[panel.AgentDraft]{BaseRevision: strings.Repeat("a", 64), RequestID: "admin-only",
			Draft: &panel.AgentDraft{Action: action, TMDBID: v3Title, JobID: job}}
		if _, err := app.AgentApply(f.ctx, change); !errors.Is(err, panel.ErrInvalid) {
			t.Fatalf("restricted agent accepted %s: %v", action, err)
		}
	}
	if _, err := s.FavoriteRetention(f.ctx, id); err != nil {
		t.Fatalf("preview or rejection lost retention: %v", err)
	}
	if err := s.WithUnprotectedSaveCoordinate(f.ctx, v3Title, 2, 2, func() error {
		t.Fatal("cleanup allowed before release")
		return nil
	}); !errors.Is(err, store.ErrSaveIntentProtected) {
		t.Fatal(err)
	}
	out, err = run(append(pair, "--apply", "--json")...)
	var result struct {
		Released   bool  `json:"released"`
		ArtifactID int64 `json:"artifact_id"`
		JobID      int64 `json:"job_id"`
	}
	if err != nil || json.Unmarshal([]byte(out), &result) != nil || !result.Released || result.ArtifactID != id || result.JobID != job {
		t.Fatalf("release: %s %v", out, err)
	}
	if _, err := run(append(pair, "--apply")...); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("replayed confirmation: %v", err)
	}
	if _, err := s.FavoriteRetention(f.ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retention not released: %v", err)
	}
	for ep, want := range map[int]bool{2: false, 3: true} {
		if got, err := s.SaveProtected(f.ctx, v3Title, 2, ep); err != nil || got != want {
			t.Fatalf("E%d protected=%t %v", ep, got, err)
		}
	}
	if got, err := s.SaveProtected(f.ctx, v3Title, 0, 0); err != nil || !got {
		t.Fatal("release bypassed neighboring title protection", err)
	}
	f.library(t, files, 2)
}

func TestLibrarySaveReleaseKeepsOtherProtections(t *testing.T) {
	f := newV3Run(t, false)
	f.rules(t, v3Rules("pan", "1080p"))
	f.follow(t, 3)
	f.plan(t, 3)
	files := map[string]string{"Harbor Lights S02E03.1080p.mp4": f.deliver(t, "quark", 3, "1080p", "1080p")}
	done := f.until(t, map[int]registry.JobState{3: registry.JobCompleted})
	_, registered := f.attempt(t, done[3])
	if registered.ArtifactID == nil || registered.LibraryPath == nil {
		t.Fatal("missing registered file")
	}
	s := f.stack.store
	ingest, err := s.PrepareIngest(f.ctx, registry.LibraryIngest{
		AttemptID: 900, MediaType: "tv", TMDBID: v3Title, Season: intPtrCLI(2), Episode: intPtrCLI(3),
		StagingPath: filepath.Join(t.TempDir(), "staging"), StagedDev: 1, StagedIno: 2,
		StagedSHA256: "fixture", StagedBytes: 1000, Format: "mp4", FinalPath: *registered.LibraryPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRK(t, "--config", f.dir, "library", "save", "release",
		"--artifact-id", fmt.Sprint(*registered.ArtifactID), "--job-id", fmt.Sprint(done[3].ID), "--apply"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FavoriteRetention(f.ctx, *registered.ArtifactID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("marker still present: %v", err)
	}
	check := func(want bool) {
		t.Helper()
		for _, coord := range [][2]int{{0, 0}, {2, 3}} {
			if got, err := s.SaveProtected(f.ctx, v3Title, coord[0], coord[1]); err != nil || got != want {
				t.Fatalf("coordinate %v protected=%t want=%t %v", coord, got, want, err)
			}
		}
	}
	check(true)
	f.feed()
	if result := f.sync(t).Favorites; result == nil || result.Ended != 1 {
		t.Fatal("release ended the follow plan")
	}
	check(true)
	f.feed(v3Favorite)
	f.sync(t)
	if _, err := s.TransitionIngest(f.ctx, ingest.ID, ingest.Version, registry.IngestRolledBack, "fixture"); err != nil {
		t.Fatal(err)
	}
	check(true)
	f.feed()
	f.sync(t)
	check(false)
	f.library(t, files, 1)
}

func TestLibrarySaveHelp(t *testing.T) {
	for name, hints := range map[string][]string{
		"":        {"off by default", "only new favorites", "separate confirmation", "off", "release", "--apply"},
		"enable":  {"off by default", "only new favorites", "separate confirmation", "--mode"},
		"off":     {"title", "season", "episode", "cancel", "--apply"},
		"release": {"--artifact-id", "--job-id", "--apply", "cleanup"},
		"pause":   {"off", "pause"},
		"cancel":  {"off", "retention"},
		"list":    {"--all"},
		"status":  {"--id"},
	} {
		args := []string{"--config", t.TempDir(), "library", "save"}
		if name != "" {
			args = append(args, name)
		}
		out, diag, err := runRK(t, append(args, "--help")...)
		if err != nil || diag != "" {
			t.Fatalf("save %s help: %v %s", name, err, diag)
		}
		for _, hint := range hints {
			if !strings.Contains(out, hint) {
				t.Errorf("save %s help missing %q", name, hint)
			}
		}
		for _, obsolete := range []string{"Favorites never", "Favorites affect priority only", "Only enable authorizes", "qB"} {
			if strings.Contains(out, obsolete) {
				t.Errorf("save %s help still says %q", name, obsolete)
			}
		}
	}
}
