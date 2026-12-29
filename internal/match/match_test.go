package match

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

const matchTestRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`

const emptyCorrections = "corrections: []\n"

// tmdbStub is an httptest TMDB that counts every request. Counting is what
// proves corrections/aliases never touch the network.
type tmdbStub struct {
	server *httptest.Server
	calls  int32
}

func newTMDBStub(t *testing.T, body string) *tmdbStub {
	t.Helper()
	stub := &tmdbStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&stub.calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *tmdbStub) callCount() int { return int(atomic.LoadInt32(&s.calls)) }

func (s *tmdbStub) reset() { atomic.StoreInt32(&s.calls, 0) }

type pipeline struct {
	matcher *Matcher
	store   *store.Store
	stub    *tmdbStub
	dir     string
}

func newPipeline(t *testing.T, corrections, responseBody string) *pipeline {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, rules.RulesFile), []byte(matchTestRules), 0o644); err != nil {
		t.Fatalf("write rules: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, rules.CorrectionsFile), []byte(corrections), 0o644); err != nil {
		t.Fatalf("write corrections: %v", err)
	}
	engine, err := rules.Load(dir)
	if err != nil {
		t.Fatalf("load rules: %v", err)
	}
	registryStore, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { registryStore.Close() })

	stub := newTMDBStub(t, responseBody)
	client := tmdb.New(tmdb.Config{APIKey: "test-key", BaseURL: stub.server.URL})
	return &pipeline{
		matcher: New(engine, client, registryStore),
		store:   registryStore,
		stub:    stub,
		dir:     dir,
	}
}

// TestCorrectionBypassesTMDBAndCountsHits: a correction answers with zero TMDB calls.
func TestCorrectionBypassesTMDBAndCountsHits(t *testing.T) {
	p := newPipeline(t, `corrections:
  - pattern: "^信号$"
    year: 2016
    tmdb_id: 65432
    media_type: tv
    note: "韩剧"
    added_by: ai
    added_at: "2026-10-23"
`, `{"results":[]}`)

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		outcome, err := p.matcher.Run(ctx, "信号", 2016)
		if err != nil {
			t.Fatalf("Run #%d: %v", i+1, err)
		}
		if outcome.Source != SourceCorrection || outcome.TmdbID != 65432 {
			t.Fatalf("Run #%d outcome = %+v", i+1, outcome)
		}
	}
	if calls := p.stub.callCount(); calls != 0 {
		t.Fatalf("TMDB calls = %d, want 0: a correction hit must be zero-network", calls)
	}

	hits, err := p.store.CorrectionHitCount(ctx, "^信号$")
	if err != nil {
		t.Fatalf("CorrectionHitCount: %v", err)
	}
	if hits != 2 {
		t.Fatalf("hit_count = %d, want 2", hits)
	}

	title, err := p.store.GetTitle(ctx, 65432)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if title.State != registry.StateMatched {
		t.Errorf("state = %s, want Matched", title.State)
	}
	if tmdbID, found, err := p.store.GetAlias(ctx, "信号"); err != nil || !found || tmdbID != 65432 {
		t.Errorf("alias = %d found=%v err=%v", tmdbID, found, err)
	}
}

// TestAliasBypassesTMDB: a seeded alias answers with zero TMDB calls.
func TestAliasBypassesTMDB(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[]}`)
	ctx := context.Background()
	if err := p.store.PutAlias(ctx, "信号", 65432, "seeded"); err != nil {
		t.Fatalf("PutAlias: %v", err)
	}

	outcome, err := p.matcher.Run(ctx, "信号", 2016)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Source != SourceAlias || outcome.TmdbID != 65432 {
		t.Fatalf("outcome = %+v, want alias 65432", outcome)
	}
	if calls := p.stub.callCount(); calls != 0 {
		t.Fatalf("TMDB calls = %d, want 0: an alias hit must be zero-network", calls)
	}
}

func TestRunAliasIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, media string
		id          int64
		year        int
	}{
		{"remake", "tv", 10, 2015},
		{"other medium", "movie", 10, 2016},
		{"temporary alias", "tv", -10, 2016},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, emptyCorrections, `{"results":[]}`)
			ctx := context.Background()
			name := "Signal"
			if err := p.store.CreateTitle(ctx, &registry.Title{TMDBID: tc.id, NameZH: &name, MediaType: tc.media, Year: &tc.year, State: registry.StateDiscovered}); err != nil {
				t.Fatal(err)
			}
			if err := p.store.PutAlias(ctx, name, tc.id, "seeded"); err != nil {
				t.Fatal(err)
			}
			got, err := p.matcher.Run(ctx, name, 2016)
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != KindNoMatch || got.Transitioned {
				t.Fatalf("alias accepted: source=%s id=%d transitioned=%v", got.Source, got.TmdbID, got.Transitioned)
			}
		})
	}
}

func TestRunRekeysDiscoveryIdentity(t *testing.T) {
	for _, raw := range []string{"Signal", "信号"} {
		t.Run(raw, func(t *testing.T) {
			ctx := context.Background()
			p := newPipeline(t, emptyCorrections, `{"results":[{"id":42,"name":"信号","original_name":"Signal","first_air_date":"2016-01-01"}]}`)
			for id, year := range map[int64]int{-2: 2015, -1: 2016} {
				if err := p.store.CreateTitle(ctx, &registry.Title{TMDBID: id, NameZH: &raw, MediaType: "tv", Year: &year, State: registry.StateDiscovered}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := p.matcher.Run(ctx, raw, 2016)
			if err != nil || got.TmdbID != 42 || !got.Transitioned {
				t.Fatalf("match = %+v, error = %v", got, err)
			}
			if _, err := p.store.GetTitle(ctx, -1); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("2016 temporary row lookup = %v, want not found", err)
			}
			if _, err := p.store.GetTitle(ctx, -2); err != nil {
				t.Errorf("2015 temporary row lookup = %v, want preserved", err)
			}
		})
	}
}

func TestRunRequiresUsableTitleAndID(t *testing.T) {
	for _, tc := range []struct {
		name, raw, response string
	}{
		{"year alone", "!!!", `{"results":[{"id":42,"name":"Signal","first_air_date":"2016-01-01"}]}`},
		{"missing id", "Signal", `{"results":[{"name":"Signal","first_air_date":"2016-01-01"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, emptyCorrections, tc.response)
			got, err := p.matcher.Run(context.Background(), tc.raw, 2016)
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != KindNoMatch || got.QueueID == 0 {
				t.Fatalf("source=%s id=%d score=%g, want no_match", got.Source, got.TmdbID, got.Score)
			}
		})
	}
}

func TestConfirmDecisionKindAndName(t *testing.T) {
	for _, tc := range []struct {
		kind, field string
		wantMatch   bool
	}{
		{KindMatchAmbiguous, "name", true},
		{registry.KindNoSource, "raw_title", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			p := newPipeline(t, emptyCorrections, `{"results":[]}`)
			ctx := context.Background()
			name, year := "Signal", 2016
			if err := p.store.CreateTitle(ctx, &registry.Title{TMDBID: -1, NameZH: &name, Year: &year, MediaType: "tv", State: registry.StateDiscovered}); err != nil {
				t.Fatal(err)
			}
			id, err := p.store.PushDecision(ctx, tc.kind, map[string]any{tc.field: name, "media_type": "tv", "tmdb_id": -1})
			if err != nil {
				t.Fatal(err)
			}
			got, err := p.matcher.Confirm(ctx, ConfirmOptions{QueueID: id, TMDBID: 42})
			if tc.wantMatch {
				if err != nil || got.RawTitle != "Signal" {
					t.Fatalf("confirm = %+v, error = %v", got, err)
				}
				if _, err := p.store.GetTitle(ctx, -1); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("confirmed temporary row lookup = %v, want not found", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("resolved unrelated %s decision as title %d", tc.kind, got.TmdbID)
			}
			row, err := p.store.GetDecision(ctx, id)
			if err != nil || row.ResolvedAt != nil || len(storedTransitions(t, p)) != 0 {
				t.Fatalf("unrelated decision changed: row=%+v error=%v", row, err)
			}
		})
	}
}

func TestTMDBExactMatchAutoAccepts(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[
	  {"id":94796,"name":"爱的迫降","original_name":"사랑의 불시착","first_air_date":"2019-12-14","origin_country":["KR"],"popularity":88.5,"overview":"韩国财阀继承女和朝鲜军官的爱情故事"}
	]}`)
	ctx := context.Background()

	outcome, err := p.matcher.Run(ctx, "爱的迫降 (2019)", 2019)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Source != SourceTMDB || outcome.TmdbID != 94796 {
		t.Fatalf("outcome = %+v, want tmdb_auto 94796", outcome)
	}
	if outcome.Score < 0.85 {
		t.Errorf("score = %v, want >= 0.85", outcome.Score)
	}
	if p.stub.callCount() != 1 {
		t.Errorf("TMDB calls = %d, want 1", p.stub.callCount())
	}
	if tmdbID, found, err := p.store.GetAlias(ctx, "爱的迫降 (2019)"); err != nil || !found || tmdbID != 94796 {
		t.Errorf("alias = %d found=%v err=%v", tmdbID, found, err)
	}
	aliases, err := p.store.ListAliasesByTitle(ctx, 94796)
	if err != nil || len(aliases) != 2 || aliases[0].Kind != store.AliasKindAccepted || aliases[1].Kind != store.AliasKindAccepted {
		t.Errorf("automatic aliases = %+v, err = %v, want accepted", aliases, err)
	}
	if id, found, err := p.store.GetAlias(ctx, "사랑의 불시착"); err != nil || !found || id != 94796 {
		t.Errorf("original title alias = %d found=%v err=%v", id, found, err)
	}
}

func TestOriginalNameDoesNotOverrideConfirmedAlias(t *testing.T) {
	ctx := context.Background()
	p := newPipeline(t, emptyCorrections, `{"results":[{"id":301,"name":"示例剧","original_name":"Sample Show","first_air_date":"2024-01-12"}]}`)
	if err := p.store.PutAlias(ctx, "Sample Show", 101, "confirmed"); err != nil {
		t.Fatal(err)
	}
	outcome, err := p.matcher.Run(ctx, "示例剧", 2024)
	if err != nil || outcome.Source != SourceTMDB || outcome.TmdbID != 301 {
		t.Fatalf("match=%+v err=%v", outcome, err)
	}
	if id, found, err := p.store.GetAlias(ctx, "Sample Show"); err != nil || !found || id != 101 {
		t.Errorf("old alias = %d found=%v err=%v", id, found, err)
	}
}

func TestConfirmKeepsOnlyChosenOriginalName(t *testing.T) {
	ctx := context.Background()
	p := newPipeline(t, emptyCorrections, `{"results":[]}`)
	id, err := p.store.PushDecision(ctx, KindMatchAmbiguous, QueuePayload{
		RawTitle: "示例剧", MediaType: "tv", Year: 2024,
		Candidates: []QueueCandidate{{ID: 101, OriginalName: "Other Show"}, {ID: 102, OriginalName: "Test Show"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.matcher.Confirm(ctx, ConfirmOptions{QueueID: id, TMDBID: 102}); err != nil {
		t.Fatal(err)
	}
	if id, found, err := p.store.GetAlias(ctx, "Test Show"); err != nil || !found || id != 102 {
		t.Errorf("chosen alias = %d found=%v err=%v", id, found, err)
	}
	if _, found, err := p.store.GetAlias(ctx, "Other Show"); err != nil || found {
		t.Errorf("unconfirmed alias found=%v err=%v", found, err)
	}
}

func TestRunRejectsCanonicalTypeCollision(t *testing.T) {
	ctx := context.Background()
	p := newPipeline(t, emptyCorrections, `{"results":[{"id":42,"name":"Signal"}]}`)
	if err := p.store.CreateTitle(ctx, &registry.Title{TMDBID: 42, MediaType: "movie", State: registry.StateDiscovered}); err != nil {
		t.Fatal(err)
	}
	if got, err := p.matcher.Run(ctx, "Signal", 0); err == nil {
		t.Fatalf("TV search changed movie: source=%s id=%d transitioned=%v", got.Source, got.TmdbID, got.Transitioned)
	}
	if events := storedTransitions(t, p); len(events) != 0 {
		t.Fatalf("type collision wrote events: %+v", events)
	}
}

// TestYearMismatchQueues covers 's negative half end to end.
func TestYearMismatchQueues(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[
	  {"id":111,"name":"信号","original_name":"Signal","first_air_date":"2015-01-01","origin_country":["KR"],"popularity":1}
	]}`)
	ctx := context.Background()

	outcome, err := p.matcher.Run(ctx, "信号", 2016)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Source != SourceQueued || outcome.Kind != KindMatchAmbiguous || outcome.QueueID == 0 {
		t.Fatalf("outcome = %+v, want queued match_ambiguous", outcome)
	}
	if outcome.Score >= 0.85 {
		t.Errorf("score = %v, want below threshold", outcome.Score)
	}

	decisions, err := p.store.PullDecisions(ctx, "", 0)
	if err != nil {
		t.Fatalf("PullDecisions: %v", err)
	}
	if len(decisions) != 1 {
		t.Fatalf("decisions = %d, want 1", len(decisions))
	}
	if decisions[0].Kind == nil || *decisions[0].Kind != KindMatchAmbiguous {
		t.Errorf("kind = %v", decisions[0].Kind)
	}
	payload, err := DecodeQueuePayload(decisions[0].Payload)
	if err != nil {
		t.Fatalf("DecodeQueuePayload: %v", err)
	}
	if payload.RawTitle != "信号" || payload.Year != 2016 || len(payload.Candidates) != 1 {
		t.Errorf("payload = %+v", payload)
	}
}

// TestNoResultsQueuesNoMatch: no result queues a no_match decision.
func TestNoResultsQueuesNoMatch(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[]}`)
	ctx := context.Background()

	outcome, err := p.matcher.Run(ctx, "不存在的剧", 2020)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Source != SourceQueued || outcome.Kind != KindNoMatch || outcome.QueueID == 0 {
		t.Fatalf("outcome = %+v, want queued no_match", outcome)
	}
	decisions, err := p.store.PullDecisions(ctx, KindNoMatch, 0)
	if err != nil {
		t.Fatalf("PullDecisions: %v", err)
	}
	if len(decisions) != 1 {
		t.Fatalf("no_match decisions = %d, want 1", len(decisions))
	}
}

// TestConfirmClosesLoop: the "next run is
// zero-network" proof that the loop actually closes.
func TestConfirmClosesLoop(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[]}`)
	ctx := context.Background()

	queued, err := p.matcher.Run(ctx, "信号", 2016)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if queued.QueueID == 0 {
		t.Fatalf("Run did not queue: %+v", queued)
	}

	confirmed, err := p.matcher.Confirm(ctx, ConfirmOptions{
		QueueID: queued.QueueID,
		TMDBID:  94796,
		Note:    "确认是韩剧 tvN",
		AddedBy: rules.AddedByAI,
	})
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if !confirmed.TitleCreated || confirmed.TitleState != string(registry.StateMatched) {
		t.Errorf("title outcome = %+v", confirmed)
	}
	if !confirmed.AliasWritten || !confirmed.CorrectionAdded {
		t.Errorf("confirm did not do all three actions: %+v", confirmed)
	}

	title, err := p.store.GetTitle(ctx, 94796)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if title.State != registry.StateMatched || title.NameZH == nil || *title.NameZH != "信号" {
		t.Errorf("title = %+v", title)
	}
	if tmdbID, found, err := p.store.GetAlias(ctx, "信号"); err != nil || !found || tmdbID != 94796 {
		t.Errorf("alias = %d found=%v err=%v", tmdbID, found, err)
	}

	doc, err := rules.LoadCorrectionsFile(filepath.Join(p.dir, rules.CorrectionsFile))
	if err != nil {
		t.Fatalf("LoadCorrectionsFile: %v", err)
	}
	if len(doc.Corrections) != 1 {
		t.Fatalf("corrections = %d, want 1: %+v", len(doc.Corrections), doc.Corrections)
	}
	added := doc.Corrections[0]
	if added.Pattern != "^信号$" || added.TMDBID != 94796 || added.Year != 2016 {
		t.Errorf("appended correction = %+v", added)
	}
	if added.AddedBy != rules.AddedByAI || added.AddedAt == "" || added.MediaType != rules.MediaTypeTV {
		t.Errorf("appended metadata = %+v", added)
	}
	if added.Note != "确认是韩剧 tvN" {
		t.Errorf("note = %q", added.Note)
	}

	decision, err := p.store.GetDecision(ctx, queued.QueueID)
	if err != nil {
		t.Fatalf("GetDecision: %v", err)
	}
	if decision.ResolvedAt == nil || decision.Resolution == nil {
		t.Error("decision was not resolved")
	}

	// The whole point: the same raw title now hits the freshly written rule
	// and never calls TMDB again.
	p.stub.reset()
	again, err := p.matcher.Run(ctx, "信号", 2016)
	if err != nil {
		t.Fatalf("Run after confirm: %v", err)
	}
	if again.Source != SourceCorrection || again.TmdbID != 94796 {
		t.Errorf("second run = %+v, want correction 94796", again)
	}
	if calls := p.stub.callCount(); calls != 0 {
		t.Errorf("TMDB calls after confirm = %d, want 0", calls)
	}
	if hits, err := p.store.CorrectionHitCount(ctx, "^信号$"); err != nil || hits != 1 {
		t.Errorf("hit_count = %d err=%v, want 1", hits, err)
	}
}

func TestConfirmRejectsResolvedDecision(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[]}`)
	ctx := context.Background()
	queued, err := p.matcher.Run(ctx, "信号", 2016)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := p.matcher.Confirm(ctx, ConfirmOptions{QueueID: queued.QueueID, TMDBID: 94796}); err != nil {
		t.Fatalf("first Confirm: %v", err)
	}
	if _, err := p.matcher.Confirm(ctx, ConfirmOptions{QueueID: queued.QueueID, TMDBID: 94796}); err == nil {
		t.Fatal("second Confirm succeeded; a resolved decision must be rejected")
	}
}

func TestDecodeQueuePayloadRejectsJunk(t *testing.T) {
	empty := ""
	if _, err := DecodeQueuePayload(nil); err == nil {
		t.Error("nil payload accepted")
	}
	if _, err := DecodeQueuePayload(&empty); err == nil {
		t.Error("empty payload accepted")
	}
	bad := "{not json"
	if _, err := DecodeQueuePayload(&bad); err == nil {
		t.Error("invalid JSON accepted")
	}
	noTitle, _ := json.Marshal(map[string]any{"year": 2016})
	text := string(noTitle)
	if _, err := DecodeQueuePayload(&text); err == nil {
		t.Error("payload without raw_title accepted")
	}
}

func TestRunRejectsEmptyTitle(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[]}`)
	if _, err := p.matcher.Run(context.Background(), "   ", 0); err == nil {
		t.Fatal("empty title accepted")
	}
}

func TestGetTitleMissingAfterQueue(t *testing.T) {
	p := newPipeline(t, emptyCorrections, `{"results":[]}`)
	ctx := context.Background()
	if _, err := p.matcher.Run(ctx, "不存在的剧", 2020); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := p.store.GetTitle(ctx, 1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetTitle err = %v, want ErrNotFound", err)
	}
	_ = strings.TrimSpace // keep the import list stable if assertions change
}
