package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func (f *withdrawFixture) addWork(t *testing.T, id int64) string {
	t.Helper()
	f.env.addTitle(t, id, fmt.Sprintf("作品 & %d", id))
	f.env.addEpisode(t, id, 1, 1, store.EpisodeStateMaterialized)
	title, err := f.env.st.GetTitle(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	other := *f
	other.title = title
	return other.seedStable(t, 1, 1)
}

func (f *withdrawFixture) withdraw(t *testing.T, args ...string) (string, error) {
	t.Helper()
	base := []string{"--config", f.dir, "library", "withdraw"}
	out, _, err := runRK(t, append(base, args...)...)
	return out, err
}

func (f *withdrawFixture) checkUntouched(t *testing.T, paths ...string) {
	t.Helper()
	if rows, err := f.env.st.ListWithdrawals(context.Background(), 0); err != nil || len(rows) != 0 {
		t.Fatalf("unexpected markers: %+v (%v)", rows, err)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("file %s: %v", path, err)
		}
		if rows, err := f.env.st.ListArtifactsByPath(context.Background(), path); err != nil || len(rows) != 1 {
			t.Fatalf("registrations for %s: %d (%v)", path, len(rows), err)
		}
	}
}

func TestWithdrawBatchPlanAndReplay(t *testing.T) {
	f := newWithdrawFixture(t)
	first, second := f.seedStable(t, 1, 1), f.addWork(t, 12345)
	path := filepath.Join(f.dir, "batch.json")
	args := []string{"--media-root", f.mediaRoot, "--tmdb-ids", "72896, 12345,072896", "--plan-out", path, "--note", "已看完"}
	out, err := f.withdraw(t, args...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	if !strings.Contains(out, "S01E01") || !strings.Contains(out, " B)") || !strings.Contains(out, "Trusted .strm matches its record") ||
		strings.Count(out, "summary:") != 1 || !strings.Contains(out, "planned_items=2") || !strings.Contains(out, "Preview only. Apply deletes approved .strm") || !strings.HasSuffix(out, "protected=0\n") {
		t.Fatalf("incomplete preview: %s", out)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("plan permissions: %v, %v", info, err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var plans []withdrawPlan
	if err := json.Unmarshal(body, &plans); err != nil || len(plans) != 2 ||
		plans[0].TMDBID != 72896 || plans[1].TMDBID != 12345 ||
		plans[0].IntentID == "" || plans[1].IntentID == "" || plans[0].IntentID == plans[1].IntentID {
		t.Fatalf("expected two ordered plans with distinct intents: %v\n%s", err, body)
	}
	if _, err := f.withdraw(t, args...); err == nil {
		t.Fatal("overwrote the saved batch")
	}
	out, err = f.withdraw(t, "--plan", path, "--json")
	if err != nil {
		t.Fatalf("check plan: %v\n%s", err, out)
	}
	check := decodeWithdrawRun(t, out)
	if check.Mode != withdrawCheck || len(check.Results) != 2 {
		t.Fatalf("plan inspection: %s", out)
	}
	f.checkUntouched(t, first, second)
	apply := []string{"--apply", "--plan", path, "--json"}
	for attempt, wantDeleted := range []int{2, 0} {
		out, err := f.withdraw(t, apply...)
		if err != nil {
			t.Fatalf("apply %d: %v\n%s", attempt, err, out)
		}
		var result withdrawRun
		if err := json.Unmarshal([]byte(out), &result); err != nil || len(result.Results) != 2 ||
			result.Summary.Requested != 2 || result.Summary.Succeeded == nil || *result.Summary.Succeeded != wantDeleted || result.Summary.Unchanged != 2-wantDeleted || result.Summary.Deleted != wantDeleted {
			t.Fatalf("apply %d: %v\n%s", attempt, err, out)
		}
		markers, err := f.env.st.ListWithdrawals(context.Background(), 0)
		if err != nil || len(markers) != 2 {
			t.Fatalf("markers: %+v (%v)", markers, err)
		}
		for i, marker := range markers {
			expected, actual := check.Results[i].Items, result.Results[i].Items
			if len(expected) == 0 || len(actual) != len(expected) {
				t.Fatalf("item count for target %d: %s", i, out)
			}
			for j, item := range actual {
				if item.ItemID == "" || item.ItemID != expected[j].ItemID || item.Path != expected[j].Path {
					t.Fatalf("plan and execution differ for target %d item %d: %s", i, j, out)
				}
			}
			if marker.TMDBID != plans[i].TMDBID || marker.IntentID == nil || *marker.IntentID != plans[i].IntentID ||
				marker.Note == nil || *marker.Note != "已看完" || marker.Scope != registry.WithdrawalScopeTitle {
				t.Fatalf("unexpected marker: %+v", marker)
			}
			if attempt == 1 && withdrawStatuses(result.Results[i])[withdrawStatusAlreadyGone] != 1 {
				t.Fatalf("replay: %s", out)
			}
		}
	}
	for _, file := range []string{first, second} {
		if _, err := os.Stat(filepath.Dir(file)); !os.IsNotExist(err) {
			t.Fatalf("title directory remains: %s (%v)", file, err)
		}
	}
}

func TestWithdrawBatchRejectsRestoredIntentBeforeFirstMarker(t *testing.T) {
	f := newWithdrawFixture(t)
	first := f.seedStable(t, 1, 1)
	second, third := f.addWork(t, 12345), f.addWork(t, 23456)
	path := filepath.Join(f.dir, "batch.json")
	if _, err := f.withdraw(t, "--tmdb-ids=72896,12345,23456", "--media-root", f.mediaRoot, "--plan-out", path); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	marker := registry.Withdrawal{TMDBID: 12345, Scope: registry.WithdrawalScopeTitle, CreatedAt: 1, UpdatedAt: 1}
	id, _, err := f.env.st.AddWithdrawal(ctx, marker)
	if err != nil {
		t.Fatal(err)
	}
	marker.ID = id
	if ok, err := f.env.st.RestoreWithdrawalChecked(ctx, marker, 2); err != nil || !ok {
		t.Fatalf("restore second work: %v, %v", ok, err)
	}
	out, err := f.withdraw(t, "--apply", "--plan", path, "--json")
	if !errors.Is(err, store.ErrWithdrawalRestored) {
		t.Fatalf("expected restored intent: %v\n%s", err, out)
	}
	requireWithdrawExit(t, out, err, 2, "rejected")
	run := decodeWithdrawRun(t, out)
	if len(run.Errors) != 0 || len(run.Results) != 3 || run.Summary.NotRun != 3 ||
		run.Summary.Deleted != 0 || run.Summary.RowsRemoved != 0 ||
		run.Results[1].ReasonCode != withdrawStatusIntentRestored || run.Results[1].NextAction != "repreview" ||
		run.Results[0].ReasonCode != "batch_rejected" || run.Results[2].ReasonCode != "batch_rejected" {
		t.Fatalf("stale batch: %s", out)
	}
	f.checkUntouched(t, first, second, third)
}

func TestWithdrawBatchRejectsInvalidPlanBeforeFirstMarker(t *testing.T) {
	f := newWithdrawFixture(t)
	first, second := f.seedStable(t, 1, 1), f.addWork(t, 12345)
	path := filepath.Join(f.dir, "batch.json")
	if _, err := f.withdraw(t, "--tmdb-ids=72896,12345", "--media-root", f.mediaRoot, "--plan-out", path); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	apply := []string{"--apply", "--plan", path}
	for _, args := range [][]string{{"--title=72896"}, {"--tmdb-ids=72896,12345"}, {"--season=1", "--episode=1"}, {"--media-type=tv"}} {
		if out, err := f.withdraw(t, append(apply, args...)...); err == nil {
			t.Fatalf("batch accepted extra selectors %v: %s", args, out)
		}
	}
	var original []withdrawPlan
	if err := json.Unmarshal(body, &original); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*withdrawPlan){
		"shared intent":     func(p *withdrawPlan) { p.IntentID = original[0].IntentID },
		"negative artifact": func(p *withdrawPlan) { p.Entries[0].ArtifactID = -1 },
		"unknown":           func(p *withdrawPlan) { p.TMDBID, p.Entries = 9001, nil },
		"duplicate":         func(p *withdrawPlan) { p.TMDBID, p.Entries = 72896, nil },
		"intent":            func(p *withdrawPlan) { p.IntentID = "" },
		"version":           func(p *withdrawPlan) { p.Version++ },
		"media":             func(p *withdrawPlan) { p.MediaType = "movie" },
		"episode":           func(p *withdrawPlan) { p.Scope, p.Season, p.Episode = "episode", 1, 1 },
		"scope":             func(p *withdrawPlan) { p.Season = 1 },
		"root":              func(p *withdrawPlan) { p.MediaRoot = f.dir },
		"entry":             func(p *withdrawPlan) { p.Entries[0].TMDBID = 72896 },
	} {
		t.Run(name, func(t *testing.T) {
			var plans []withdrawPlan
			if err := json.Unmarshal(body, &plans); err != nil {
				t.Fatal(err)
			}
			change(&plans[1])
			edited, err := json.Marshal(plans)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, edited, 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := f.withdraw(t, apply...); err == nil {
				t.Fatalf("invalid plan accepted: %s", out)
			}
			f.checkUntouched(t, first, second)
		})
	}
}

func TestWithdraw27TitlesPreviewAndApply(t *testing.T) {
	f := newWithdrawFixture(t)
	config := fmt.Sprintf("fntv:\n  media_root: %q\n", f.mediaRoot)
	if err := os.WriteFile(filepath.Join(f.dir, "sources.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	ids := []string{"72896"}
	files := []string{f.seedStable(t, 1, 1)}
	for id := int64(12345); len(ids) < 27; id++ {
		ids = append(ids, fmt.Sprint(id))
		files = append(files, f.addWork(t, id))
	}
	args := []string{"--tmdb-ids", strings.Join(ids, ",") + ",72896,12345", "--json"}
	out, err := f.withdraw(t, args...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	var preview withdrawRun
	if err := json.Unmarshal([]byte(out), &preview); err != nil || preview.Mode != withdrawPreview || len(preview.Results) != 27 ||
		*preview.Summary.Planned != 27 || preview.Summary.PlannedItems != 27 || preview.Summary.PlannedBytes == 0 || preview.Summary.Bytes != 0 {
		t.Fatalf("expected a read-only preview for all titles: %v, %+v", err, preview.Summary)
	}
	f.checkUntouched(t, files...)

	out, err = f.withdraw(t, append(args, "--apply")...)
	if err != nil {
		t.Fatalf("immediate withdrawal: %v\n%s", err, out)
	}
	var run withdrawRun
	if err := json.Unmarshal([]byte(out), &run); err != nil || run.Mode != withdrawApply || len(run.Results) != 27 || run.Status != "success" ||
		run.Summary.Requested != 27 || *run.Summary.Succeeded != 27 || run.Summary.PlannedItems != 27 || run.Summary.Deleted != 27 ||
		run.Summary.RowsRemoved != 27 || run.Summary.DirRemoved != 27 || run.Summary.Bytes != preview.Summary.PlannedBytes {
		t.Fatalf("expected a single batch result: %v, %+v", err, run.Summary)
	}
	if strings.Contains(out, "http://rk.test") {
		t.Fatal("report exposed approved strm content")
	}
	if plans, err := filepath.Glob(filepath.Join(f.dir, "*.json")); err != nil || len(plans) != 0 {
		t.Fatalf("--apply left plan files: %v (%v)", plans, err)
	}
	out, err = f.withdraw(t, "--list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var list withdrawalList
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Results) != 27 || list.Summary.TitleMarkers != 27 {
		t.Fatalf("expected 27 markers: %s", out)
	}
	for i, path := range files {
		before, after := preview.Results[i], run.Results[i]
		if fmt.Sprint(*before.TMDBID) != ids[i] || *before.TMDBID != *after.TMDBID || *before.TMDBID != list.Results[i].TMDBID ||
			len(before.Items) != 2 || before.Items[0].Path != path || before.Items[0].Season != 1 || before.Items[0].Episode != 1 ||
			before.Items[0].Bytes == 0 || before.Items[0].Reason == "" || after.Deleted != 1 || after.Items[0].Path != path || after.Items[0].Reason == "" {
			t.Fatalf("wrong scope, order or file detail at %d: %+v, %+v", i, before, after)
		}
		if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
			t.Fatalf("title directory remains: %s (%v)", path, err)
		}
		if rows, err := f.env.st.ListArtifactsByPath(context.Background(), path); err != nil || len(rows) != 0 {
			t.Fatalf("registration remains: %s (%v)", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(f.mediaRoot, "tv")); err != nil {
		t.Fatalf("top-level tv directory: %v", err)
	}
}

func TestWithdrawDirectApplyUsesOnlyPreviewedFilesAndBytes(t *testing.T) {
	f := newWithdrawFixture(t)
	first := f.seedStable(t, 1, 1)
	f.seedForeignAddress(t, 1, 3)
	missing := f.seedStable(t, 1, 2)
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	second := f.addWork(t, 12345)
	reappeared := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=2\n"
	changed := "http://other.test:7570/hls?tmdb=12345&type=tv&season=1&ep=1\n"
	original := withdrawBeforeEntry
	t.Cleanup(func() { withdrawBeforeEntry = original })
	withdrawBeforeEntry = func() {
		withdrawBeforeEntry = original
		if err := os.WriteFile(missing, []byte(reappeared), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(second, []byte(changed), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := f.withdraw(t, "--media-root", f.mediaRoot, "--tmdb-ids=72896,12345", "--apply", "--json")
	requireWithdrawExit(t, out, err, 1, "partial")
	run := decodeWithdrawRun(t, out)
	if len(run.Results) != 2 || run.Summary.Failed != 2 || run.Summary.Deleted != 1 || run.Summary.RowsRemoved != 1 ||
		run.Results[0].Protected != 2 || run.Summary.FailedItems != 2 ||
		withdrawStatuses(run.Results[0])[withdrawStatusFileReappeared] != 1 || withdrawStatuses(run.Results[1])[withdrawStatusContentChange] != 1 {
		t.Fatalf("immediate mode did not recheck the original plan: %v\n%s", err, out)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("approved file remains: %v", err)
	}
	for path, want := range map[string]string{missing: reappeared, second: changed} {
		if content, err := os.ReadFile(path); err != nil || string(content) != want {
			t.Fatalf("changed file %s: %q (%v)", path, content, err)
		}
		if rows, err := f.env.st.ListArtifactsByPath(context.Background(), path); err != nil || len(rows) != 1 {
			t.Fatalf("registration for %s: %d (%v)", path, len(rows), err)
		}
	}
}

func TestWithdrawDirectApplyEpisodeAndSummary(t *testing.T) {
	f := newWithdrawFixture(t)
	selected, kept := f.seedStable(t, 1, 1), f.seedStable(t, 1, 2)
	out, err := f.withdraw(t, "--media-root", f.mediaRoot, "--title=我家的熊孩子", "--season=1", "--episode=1", "--apply")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	summary := lines[len(lines)-1]
	if strings.Count(out, "summary:") != 1 || !strings.HasPrefix(summary, "summary:") ||
		!strings.Contains(summary, "planned_items=1") || !strings.Contains(summary, "deleted=1") || !strings.Contains(summary, "requested=1 succeeded=1") ||
		strings.Count(out, selected) != 1 || !strings.Contains(out, "mode=apply") || !strings.Contains(out, "Trusted .strm matches its record") ||
		!strings.Contains(out, "S01E01") || strings.Contains(out, "S01E02") {
		t.Fatalf("expected one copy of each file and one final summary:\n%s", out)
	}
	if rows := f.markers(t); len(rows) != 1 || rows[0].Scope != registry.WithdrawalScopeEpisode {
		t.Fatalf("wrong markers: %+v", rows)
	}
	if _, err := os.Stat(selected); !os.IsNotExist(err) {
		t.Fatalf("selected file remains: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("unselected episode: %v", err)
	}
}

func TestWithdrawInvalidTargetsNeverStart(t *testing.T) {
	f := newWithdrawFixture(t)
	first, second := f.seedStable(t, 1, 1), f.addWork(t, 12345)
	base := []string{"--media-root", f.mediaRoot, "--apply"}
	path := filepath.Join(f.dir, "rejected.json")
	for _, ids := range []string{
		"", " ", "72896,", ",72896", "72896,,12345", "72896,0", "72896,-1", "72896,+12345",
		"72896,12x", "72896,作品 & 12345", "72896,9223372036854775808", "72896,99999",
	} {
		if out, err := f.withdraw(t, append(base, "--tmdb-ids", ids)...); err == nil {
			t.Fatalf("accepted invalid IDs %q: %s", ids, out)
		}
	}
	for _, args := range [][]string{
		{"--title=72896", "--tmdb-ids=12345"},
		{"--title=12345", "--title=72896"},
		{"--tmdb-ids=99999", "--tmdb-ids=72896"},
		{"--title=72896", "--season=0", "--season=1", "--episode=1"},
		{"--tmdb-ids=72896", "--season=1", "--episode=1"},
		{"--tmdb-ids=72896", "--media-type=tv"},
		{"--title=72896", "--season=0", "--episode=0"},
		{"--title=72896", "--media-type=movie"},
		{"--title=72896", "--list"},
		{"--title=72896", "--list", "--list=false"},
		{"--title=72896", "--apply"},
		{"--title=72896", "--yes"},
		{"--title=72896", "--plan-out", path},
		{"--tmdb-ids=72896", "12345"},
		{"--title=99999"},
	} {
		if out, err := f.withdraw(t, append(base, args...)...); err == nil {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
	if _, err := f.withdraw(t, "--media-root", f.mediaRoot, "--tmdb-ids=72896,99999", "--plan-out", path); err == nil ||
		!strings.Contains(err.Error(), "99999") {
		t.Fatalf("missing ID not reported: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("left a partial plan: %v", err)
	}
	out, err := f.withdraw(t, "--media-root", f.mediaRoot, "--tmdb-ids=72896,99999", "--apply", "--json")
	requireWithdrawExit(t, out, err, 2, "rejected")
	rejected := decodeWithdrawRun(t, out)
	if len(rejected.Errors) != 0 || len(rejected.Results) != 2 || rejected.Summary.NotRun != 2 ||
		rejected.Results[0].ReasonCode != "batch_rejected" || len(rejected.Results[0].Items) != 0 ||
		*rejected.Results[1].TMDBID != 99999 || rejected.Results[1].ReasonCode != "title_not_found" {
		t.Fatalf("expected a preflight failure without execution: %v\\n%s", err, out)
	}
	f.checkUntouched(t, first, second)
}
