package decision_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func registry(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func record(t *testing.T, s *store.Store, round decision.Round) {
	t.Helper()
	if err := decision.Record(context.Background(), s, round); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, s *store.Store, episode, limit int, before int64) decision.Report {
	t.Helper()
	r, err := decision.Read(context.Background(), s, decision.Filter{
		TMDBID: 123, Season: 1, Episode: episode, Limit: limit, Before: before,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRoundSharedAcrossEpisodes(t *testing.T) {
	s := registry(t)
	round := decision.Round{
		TMDBID: 123, Season: 1,
		Episodes: []decision.Episode{
			{Episode: 12, JobID: 42, Authorization: "intent", TargetQuality: "1080p", Outcome: "selected"},
			{Episode: 13, JobID: 43, Authorization: "manual", TargetQuality: "720p", Outcome: "no_eligible"},
			{Episode: 14, Outcome: "not_searched", Reason: "local_present"},
		},
		Queries: []decision.Query{{Source: "索引", Text: "星河 S01", Status: "ok", Returned: 3}},
		Candidates: []decision.Candidate{
			{ID: "A", Title: "唯一的标题", Confirmed: []int{11, 12}, Selected: []int{12},
				Reason: "episode_absent_from_manifest"},
			{ID: "B", Title: "另一个候选", Reason: "below_target_quality",
				Reasons: map[int]string{12: "covered_by_other_candidate", 13: "future_policy_v3"}},
			{ID: "C", Reasons: map[int]string{12: "wrong_year", 13: "wrong_year", 14: "wrong_year"}},
		},
	}
	record(t, s, round)
	rows, err := s.EventsSince(context.Background(), 0, 0)
	if err != nil || len(rows) != 1 || strings.Contains(*rows[0].Payload, "唯一的标题") || !strings.Contains(*rows[0].Payload, `"has_detail":true`) {
		t.Fatalf("expected one event referring to a shared candidate list, got %v, %v", rows, err)
	}
	a := read(t, s, 12, 3, 0).Rounds[0]
	b := read(t, s, 13, 3, 0).Rounds[0]
	if a.JobID != 42 || a.Outcome != "selected" || a.Candidates[0].Reason != "" ||
		!slices.Equal(a.Candidates[0].Selected, []int{12}) || a.Candidates[1].Reason != "covered_by_other_candidate" ||
		a.Candidates[1].Confirmed != nil || a.Candidates[1].Reasons != nil {
		t.Errorf("wrong selection for 12: %+v", a)
	}
	if b.JobID != 43 || b.Outcome != "no_eligible" || b.Candidates[0].Reason != "episode_absent_from_manifest" ||
		b.Candidates[1].Reason != "future_policy_v3" || b.Candidates[2].Reason != "wrong_year" || b.TargetQuality != "720p" {
		t.Errorf("wrong reasons for 13: %+v", b)
	}
	if r := read(t, s, 14, 3, 0); r.LastSearch != nil || len(r.Rounds[0].Queries)+len(r.Rounds[0].Candidates) != 0 {
		t.Errorf("another episode's search was assigned to a skipped episode: %+v", r)
	}
	if r := read(t, s, 11, 3, 0); r.History != "no_history" || len(r.Rounds) != 0 {
		t.Errorf("coverage is not a decision: %+v", r)
	}
}

func TestPagePastPlansToRealSearch(t *testing.T) {
	ctx := context.Background()
	s := registry(t)
	wait := decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 12, Outcome: "waiting", Reason: "capacity"}}}
	other := decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 112, Outcome: "not_searched", Reason: "local_present"}}}
	search := decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 12, Outcome: "no_eligible"}},
		Queries: []decision.Query{{Status: "ok", Returned: 1}}, Candidates: []decision.Candidate{{Title: "昨天", Reason: "wrong_year"}}}
	record(t, s, wait)
	record(t, s, search)
	record(t, s, search)
	search.Candidates[0].Title = "今天"
	record(t, s, search)
	for i := 0; i < 5; i++ {
		record(t, s, wait)
		record(t, s, other)
	}
	wait.Episodes[0].Reason = "active_job"
	record(t, s, wait)
	for i := 0; i < 250; i++ {
		if err := s.AppendEvent(ctx, "download.job.transition", map[string]any{"episode": 12, "error": "raw"}); err != nil {
			t.Fatal(err)
		}
	}
	record(t, s, decision.Round{TMDBID: 123, Season: 2, Episodes: wait.Episodes})
	record(t, s, decision.Round{TMDBID: 1234, Season: 1, Episodes: wait.Episodes})
	r := read(t, s, 12, 1, 0)
	if len(r.Rounds) != 1 || r.Rounds[0].Reason != "active_job" || r.NextBefore == 0 ||
		r.LastSearch == nil || r.LastSearch.Outcome != "no_eligible" || r.LastSearch.QueryCount != 1 || r.LastSearch.CandidateCount != 1 {
		t.Fatalf("missing most recent search: %+v", r)
	}
	page := read(t, s, 12, 2, r.NextBefore)
	if len(page.Rounds) != 2 || page.Rounds[0].Reason != "capacity" || page.Rounds[1].RoundID != r.LastSearch.RoundID ||
		page.Rounds[1].Candidates[0].Title != "今天" || page.NextBefore == 0 {
		t.Fatalf("wrong middle page: %+v", page)
	}
	last := read(t, s, 12, 3, page.NextBefore)
	if len(last.Rounds) != 3 || last.Rounds[0].Candidates[0].Title != "昨天" || last.Rounds[1].Candidates[0].Title != "昨天" ||
		last.Rounds[2].Reason != "capacity" || last.NextBefore != 0 {
		t.Fatalf("wrong last page: %+v", last)
	}
	if r := read(t, s, 112, 10, 0); len(r.Rounds) != 1 {
		t.Errorf("repeated plans stored for unrelated episode: %+v", r)
	}
}

func TestEmptySearchNeedsEvidence(t *testing.T) {
	s := registry(t)
	q := decision.Query{Text: "星河小站", Status: "ok"}
	for _, tt := range []struct {
		queries []decision.Query
		partial bool
		outcome string
	}{
		{nil, false, "incomplete"},
		{[]decision.Query{q}, false, "no_results"},
		{[]decision.Query{q}, true, "incomplete"},
		{[]decision.Query{{Status: "ok", Returned: 7}}, false, "incomplete"},
		{[]decision.Query{q, {Status: "timeout"}}, false, "incomplete"},
	} {
		record(t, s, decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 12, Outcome: "no_results"}},
			Queries: tt.queries, Partial: tt.partial})
		r := read(t, s, 12, 1, 0)
		if r.Rounds[0].Outcome != tt.outcome || (r.History == "complete") != (tt.outcome == "no_results") {
			t.Fatalf("unsafe zero results for %+v: %+v", tt, r)
		}
	}
	queries := read(t, s, 12, 1, 0).Rounds[0].Queries
	if queries[0].Returned == nil || *queries[0].Returned != 0 || queries[1].Returned != nil {
		t.Fatalf("timeout was conflated with zero: %+v", queries)
	}
}

func TestRedactBeforeAppendAndAgainOnRead(t *testing.T) {
	s := registry(t)
	ctx := context.Background()
	const canary = "doNotDisclose"
	round := decision.Round{
		TMDBID: 123, Season: 1,
		Episodes: []decision.Episode{{Episode: 12, Authorization: "Bearer " + canary, LocalQuality: "/" + canary,
			QualityUpgrade: "magnet:" + canary, Outcome: "failed", Reason: "private error " + canary}},
		Queries: []decision.Query{{Source: "https://" + canary + ".example", Text: "星河\n" + canary, Status: "token=" + canary}},
		Candidates: []decision.Candidate{{ID: canary, Title: "magnet:?xt=urn:btih:" + canary, Indexer: `C:\` + canary,
			Quality: canary, FileQualities: map[int]string{12: canary, 55: canary}, Reason: "APIkey " + canary, Reasons: map[int]string{12: "passkey=" + canary}}},
	}
	record(t, s, round)
	rows, err := s.EventsSince(ctx, 0, 0)
	if err != nil || len(rows) != 1 || strings.Contains(*rows[0].Payload, canary) {
		t.Fatalf("stored private data: %+v, %v", rows, err)
	}
	if !strings.Contains(round.Candidates[0].Reasons[12], canary) || round.Candidates[0].ID != canary || round.Candidates[0].FileQualities[12] != canary || len(round.Candidates[0].FileQualities) != 2 {
		t.Fatal("recording modified the runner's input")
	}
	if err := s.AppendEvent(ctx, *rows[0].Topic, map[string]any{
		"tmdb_id": 123, "season": 1, "episodes": map[string]any{"12": map[string]any{"outcome": "selected", "reason": "https://" + canary}},
		"queries":    []any{map[string]any{"text": "api_key=" + canary, "source": "//" + canary, "status": "ok", "returned": 1}},
		"candidates": []any{map[string]any{"title": "https%3A%2F%2F" + canary, "id": canary, "indexer": "abc\u202e" + canary, "payload": canary}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(ctx, *rows[0].Topic, canary); err != nil {
		t.Fatal(err)
	}
	r := read(t, s, 12, 3, 0)
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), canary) || len(r.Rounds) != 2 || !r.Rounds[0].Redacted || r.Gaps != 1 || r.History != "partial" {
		t.Fatalf("unsafe or missing output: %s, %v", data, err)
	}
}

func TestBoundDetailsAndKeepSelection(t *testing.T) {
	s := registry(t)
	round := decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 12, Outcome: "selected"}}}
	for i := 0; i < 100; i++ {
		round.Queries = append(round.Queries, decision.Query{Text: strings.Repeat("星", 500), Status: "ok", Returned: 1})
		round.Candidates = append(round.Candidates, decision.Candidate{ID: fmt.Sprintf("A%d", i)})
	}
	round.Candidates[99].Selected = []int{12}
	record(t, s, round)
	r := read(t, s, 12, 3, 0)
	e := r.Rounds[0]
	if r.History != "partial" || !e.Truncated || e.QueriesOmitted <= 0 || e.CandidatesOmitted <= 0 ||
		len(e.Queries)+e.QueriesOmitted != 100 || len(e.Candidates)+e.CandidatesOmitted != 100 ||
		!utf8.ValidString(e.Queries[0].Text) || utf8.RuneCountInString(e.Queries[0].Text) >= 500 ||
		!slices.ContainsFunc(e.Candidates, func(c decision.Candidate) bool { return c.ID == "A99" && slices.Contains(c.Selected, 12) }) {
		t.Fatalf("lost counts or selection: %+v", e)
	}
}

func TestLongManifestStillShowsRequestedEpisode(t *testing.T) {
	s := registry(t)
	var numbers []int
	for n := 1; n <= 250; n++ {
		numbers = append(numbers, n)
	}
	record(t, s, decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 250, Outcome: "selected"}},
		Candidates: []decision.Candidate{
			{ID: "C2", Title: "星河 1–250", Confirmed: numbers, Selected: numbers},
			{ID: "C2", Title: "Authorization Basic abcdef"},
			{ID: "external-id", Title: strings.Repeat("X", 500)},
		}})
	e := read(t, s, 250, 3, 0).Rounds[0]
	c := e.Candidates[0]
	if !e.Truncated || e.CoverageOmitted != 500-len(c.Confirmed)-len(c.Selected) || e.CoverageOmitted == 0 ||
		!slices.Contains(c.Confirmed, 250) || !slices.Contains(c.Selected, 250) || c.Title == "" {
		t.Fatalf("truncation hid the selection: %+v", e)
	}
	if c.ID == e.Candidates[1].ID || e.Candidates[1].ID == e.Candidates[2].ID || e.Candidates[1].Title != "" || e.Candidates[2].Title != "" {
		t.Fatalf("unsafe labels or ambiguous candidate IDs: %+v", e.Candidates)
	}
}

func TestExpiredDetailKeepsRoundAndOmittedCounts(t *testing.T) {
	s := registry(t)
	first := decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 12, Outcome: "selected", JobID: 31}}, Queries: []decision.Query{{Text: "星河 S01", Status: "ok", Returned: 1}}, Candidates: []decision.Candidate{{Title: "早期候选", Selected: []int{12}}}}
	record(t, s, first)
	first.Season = 2
	for i := 0; i < 512; i++ {
		record(t, s, first)
	}
	old := read(t, s, 12, 1, 0)
	if old.History != "partial" || len(old.Rounds) != 1 || !old.Rounds[0].DetailExpired || old.Rounds[0].Outcome != "selected" || old.Rounds[0].JobID != 31 || len(old.Rounds[0].Candidates) != 0 || old.LastSearch == nil || old.LastSearch.QueryCount != 1 || old.LastSearch.CandidateCount != 1 {
		t.Fatalf("expired search was lost or treated as no results: %+v", old)
	}
}
