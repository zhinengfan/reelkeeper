package discover

import (
	"context"
	"errors"
	"hash/crc32"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// fakeSource is a scripted Source for pipeline tests.
type fakeSource struct {
	name       string
	candidates []Candidate
	err        error
	calls      int
	lastOpts   Options
}

func (f *fakeSource) Name() string { return f.name }

func (f *fakeSource) Pull(_ context.Context, opts Options) ([]Candidate, error) {
	f.calls++
	f.lastOpts = opts
	if f.err != nil {
		return nil, f.err
	}
	return append([]Candidate(nil), f.candidates...), nil
}

// newPipelineStore opens a throwaway registry.
func newPipelineStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// storedTitles loads every row, since dedupe must look past Discovered.
func storedTitles(t *testing.T, st *store.Store) []registry.Title {
	t.Helper()
	var titles []registry.Title
	for _, state := range registry.LifecycleStates() {
		found, err := st.ListTitlesByState(context.Background(), state, 0)
		if err != nil {
			t.Fatalf("ListTitlesByState(%s): %v", state, err)
		}
		titles = append(titles, found...)
	}
	return titles
}

// TestPipelineDedupesByExternalID, first half: the same
// source item is recognised by its ExternalID alias even if the title changed
// spelling between pulls.
func TestPipelineDedupesByExternalID(t *testing.T) {
	st := newPipelineStore(t)
	source := &fakeSource{name: "douban", candidates: []Candidate{{
		Title: "醉梦", Year: 2020, MediaType: MediaTV,
		ExternalID: "37042229", Source: "douban",
	}}}
	pipeline := New(st, source)

	first, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if first.Pulled != 1 || first.New != 1 || first.Skipped != 0 {
		t.Fatalf("first run = pulled %d new %d skipped %d, want 1/1/0",
			first.Pulled, first.New, first.Skipped)
	}
	if first.Outcomes[0].Status != OutcomeNew || first.Outcomes[0].TMDBID >= 0 {
		t.Fatalf("first outcome = %+v, want new with a negative ID", first.Outcomes[0])
	}

	// Same ExternalID, different title spelling: the alias must win and the
	// row count must stay 1.
	source.candidates = []Candidate{{
		Title: "醉梦（2020）", Year: 2020, MediaType: MediaTV,
		ExternalID: "37042229", Source: "douban",
	}}
	second, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if second.New != 0 || second.Skipped != 1 {
		t.Fatalf("second run = new %d skipped %d, want 0/1", second.New, second.Skipped)
	}
	if second.Outcomes[0].Status != OutcomeExists {
		t.Errorf("second outcome = %q, want %q", second.Outcomes[0].Status, OutcomeExists)
	}
	if second.Outcomes[0].TMDBID != first.Outcomes[0].TMDBID {
		t.Errorf("second TMDBID = %d, want the alias target %d",
			second.Outcomes[0].TMDBID, first.Outcomes[0].TMDBID)
	}
	if got := storedTitles(t, st); len(got) != 1 {
		t.Errorf("titles = %d, want 1", len(got))
	}
}

// TestPipelineDedupesByNormalizedTitleAndYear, second
// half: different sources (no shared ExternalID) with cosmetically different
// titles and the same year are the same work.
func TestPipelineDedupesByNormalizedTitleAndYear(t *testing.T) {
	st := newPipelineStore(t)
	first := &fakeSource{name: "douban", candidates: []Candidate{{
		Title: "爱的迫降", Year: 2019, MediaType: MediaTV, Source: "douban",
	}}}
	second := &fakeSource{name: "tmdb", candidates: []Candidate{{
		// Full-width parens + different spacing/punctuation survive Normalize.
		Title: " 爱的迫降 （２０１９） ", Year: 2019, MediaType: MediaTV, Source: "tmdb",
	}}}
	pipeline := New(st, first, second)

	result, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Pulled != 2 || result.New != 1 || result.Skipped != 1 {
		t.Fatalf("result = pulled %d new %d skipped %d, want 2/1/1",
			result.Pulled, result.New, result.Skipped)
	}
	if result.Outcomes[0].Status != OutcomeNew || result.Outcomes[1].Status != OutcomeExists {
		t.Errorf("outcomes = %q,%q; want new,exists",
			result.Outcomes[0].Status, result.Outcomes[1].Status)
	}
	if got := storedTitles(t, st); len(got) != 1 {
		t.Errorf("titles = %d, want 1", len(got))
	}
}

// TestPipelineTemporaryIDIsStable: two pulls of the same
// candidate land on the same deterministic temporary ID, and that ID is the
// shared crc32 rule (not a random/time-based one).
func TestPipelineTemporaryIDIsStable(t *testing.T) {
	st := newPipelineStore(t)
	source := &fakeSource{name: "bangumi", candidates: []Candidate{{
		Title: "攻壳机动队 S.A.C. 2nd GIG", Year: 2004,
		MediaType: MediaAnime, Origin: "JP",
		ExternalID: "326", Source: "bangumi",
	}}}
	pipeline := New(st, source)

	first, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	want := TemporaryTitleID("攻壳机动队 S.A.C. 2nd GIG", 2004)
	if first.Outcomes[0].TMDBID != want {
		t.Fatalf("TMDBID = %d, want %d", first.Outcomes[0].TMDBID, want)
	}
	if want >= 0 {
		t.Fatalf("TemporaryTitleID = %d, want negative", want)
	}

	second, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if second.New != 0 || second.Skipped != 1 {
		t.Fatalf("second run = new %d skipped %d, want 0/1", second.New, second.Skipped)
	}
	if second.Outcomes[0].TMDBID != want {
		t.Errorf("second TMDBID = %d, want %d", second.Outcomes[0].TMDBID, want)
	}
	if got := storedTitles(t, st); len(got) != 1 {
		t.Errorf("titles = %d, want 1 (no new row on re-pull)", len(got))
	}
}

// TestPipelineReinsertsWhenAliasTargetIsGone covers the alias-outlives-title
// branch: a dangling alias must not report "exists" forever.
func TestPipelineReinsertsWhenAliasTargetIsGone(t *testing.T) {
	st := newPipelineStore(t)
	title := "新手上路"
	candidate := Candidate{
		Title: title, Year: 2023, MediaType: MediaTV,
		ExternalID: "37485048", Source: "douban",
	}
	// Point the alias at a row that does not exist (as if the title was purged).
	if err := st.PutAlias(context.Background(), ExternalAliasKey(candidate), -424242, "stale"); err != nil {
		t.Fatalf("PutAlias: %v", err)
	}

	result, err := New(st, &fakeSource{name: "douban", candidates: []Candidate{candidate}}).
		Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.New != 1 {
		t.Fatalf("new = %d, want 1 (dangling alias must not block re-insert)", result.New)
	}
	aliasID, found, err := st.GetAlias(context.Background(), ExternalAliasKey(candidate))
	if err != nil || !found {
		t.Fatalf("GetAlias = %d found=%v err=%v", aliasID, found, err)
	}
	if aliasID != TemporaryTitleID(title, 2023) {
		t.Errorf("alias now points at %d, want the fresh temporary ID %d",
			aliasID, TemporaryTitleID(title, 2023))
	}
}

// TestPipelineAllModeIsolatesSourceFailure: three
// sources, the middle one fails, the other two still reach the registry.
func TestPipelineAllModeIsolatesSourceFailure(t *testing.T) {
	st := newPipelineStore(t)
	firstSource := &fakeSource{name: "first", candidates: []Candidate{{
		Title: "第一部", Year: 2024, MediaType: MediaTV, Source: "first",
	}}}
	broken := &fakeSource{name: "middle", err: errors.New("upstream 503")}
	lastSource := &fakeSource{name: "last", candidates: []Candidate{{
		Title: "第三部", Year: 2025, MediaType: MediaTV, Source: "last",
	}}}
	pipeline := New(st, firstSource, broken, lastSource)

	result, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run returned an error even though two sources worked: %v", err)
	}
	if result.Pulled != 2 || result.New != 2 {
		t.Errorf("result = pulled %d new %d, want 2/2", result.Pulled, result.New)
	}
	if len(result.Failures) != 1 || result.Failures[0].Source != "middle" {
		t.Fatalf("failures = %+v, want one middle failure", result.Failures)
	}
	if !strings.Contains(result.Failures[0].Err.Error(), "503") {
		t.Errorf("failure = %v, want the upstream message", result.Failures[0].Err)
	}
	if len(result.Errors) != 1 {
		t.Errorf("Errors = %v, want one entry", result.Errors)
	}
	if lastSource.calls != 1 {
		t.Errorf("last source calls = %d, want 1 (failure must not stop it)", lastSource.calls)
	}
	if got := len(storedTitles(t, st)); got != 2 {
		t.Errorf("titles = %d, want 2", got)
	}
}

// TestPipelineAllSourcesFailReturnsError keeps the "no silent empty day"
// rule: when every source fails, Run must fail too.
func TestPipelineAllSourcesFailReturnsError(t *testing.T) {
	st := newPipelineStore(t)
	pipeline := New(st,
		&fakeSource{name: "a", err: errors.New("403")},
		&fakeSource{name: "b", err: errors.New("timeout")},
	)
	result, err := pipeline.Run(context.Background(), Options{})
	if err == nil {
		t.Fatal("Run succeeded, want an error when every source failed")
	}
	if result == nil || len(result.Failures) != 2 {
		t.Fatalf("result = %+v, want two failures recorded", result)
	}
	for _, want := range []string{"403", "timeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to mention %q", err, want)
		}
	}
}

// TestPipelineDryRunWritesNothing covers the nil-store mode used by
// --dry-run: outcomes are reported, the registry is never touched.
func TestPipelineDryRunWritesNothing(t *testing.T) {
	pipeline := New(nil, &fakeSource{name: "douban", candidates: []Candidate{{
		Title: "醉梦", Year: 0, MediaType: MediaTV, Source: "douban",
	}}})
	result, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Pulled != 1 || result.New != 0 || result.Skipped != 0 {
		t.Errorf("result = pulled %d new %d skipped %d, want 1/0/0",
			result.Pulled, result.New, result.Skipped)
	}
	if len(result.Outcomes) != 1 || result.Outcomes[0].Status != OutcomeDryRun {
		t.Errorf("outcomes = %+v, want one dry-run outcome", result.Outcomes)
	}
	if result.Outcomes[0].TMDBID != 0 {
		t.Errorf("dry-run TMDBID = %d, want 0 (nothing was written)", result.Outcomes[0].TMDBID)
	}
}

// TestPipelineSkipsEmptyTitle makes sure a source entry with no usable title
// is dropped instead of creating an empty registry row.
func TestPipelineSkipsEmptyTitle(t *testing.T) {
	st := newPipelineStore(t)
	pipeline := New(st, &fakeSource{name: "cms:test", candidates: []Candidate{
		{Title: "   ", Source: "cms:test", ExternalID: "1"},
		{Title: "有效片名", Year: 2023, Source: "cms:test", ExternalID: "2"},
	}})
	result, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.New != 1 || result.Skipped != 1 {
		t.Errorf("result = new %d skipped %d, want 1/1", result.New, result.Skipped)
	}
	if result.Outcomes[0].Status != OutcomeSkipped {
		t.Errorf("empty title outcome = %q, want %q", result.Outcomes[0].Status, OutcomeSkipped)
	}
	if got := storedTitles(t, st); len(got) != 1 {
		t.Errorf("titles = %d, want 1", len(got))
	}
}

// TestPipelinePersistsDiscoveredContract checks the registry columns the
// discovery layer promises (state, discovered_from, year, origin, popularity).
func TestPipelinePersistsDiscoveredContract(t *testing.T) {
	st := newPipelineStore(t)
	pipeline := New(st, &fakeSource{name: "tmdb", candidates: []Candidate{{
		Title: "爱的迫降", Year: 2019, MediaType: MediaTV, Origin: "KR",
		ExternalID: "94796", Source: "tmdb", Score: 120.5,
	}}})
	if _, err := pipeline.Run(context.Background(), Options{Region: "kr"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	titles := storedTitles(t, st)
	if len(titles) != 1 {
		t.Fatalf("titles = %d, want 1", len(titles))
	}
	row := titles[0]
	if row.State != registry.StateDiscovered {
		t.Errorf("state = %s, want Discovered", row.State)
	}
	if row.DiscoveredFrom == nil || *row.DiscoveredFrom != "tmdb:discover:KR" {
		t.Errorf("discovered_from = %v, want tmdb:discover:KR", row.DiscoveredFrom)
	}
	if row.Year == nil || *row.Year != 2019 {
		t.Errorf("year = %v, want 2019", row.Year)
	}
	if row.Origin == nil || *row.Origin != "KR" {
		t.Errorf("origin = %v, want KR", row.Origin)
	}
	if row.Popularity == nil || *row.Popularity != 120.5 {
		t.Errorf("popularity = %v, want 120.5", row.Popularity)
	}
}

// TestPipelineRunRecordsOptions checks the options reach every source, so a
// CLI flag cannot be silently dropped by the pipeline.
func TestPipelineRunRecordsOptions(t *testing.T) {
	source := &fakeSource{name: "bangumi"}
	pipeline := New(nil, source)
	opts := Options{Limit: 7, Region: "KR", Tag: "calendar", Class: "韩剧"}
	if _, err := pipeline.Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if source.lastOpts != opts {
		t.Errorf("source saw %+v, want %+v", source.lastOpts, opts)
	}
}

// optionsSource is a fakeSource that carries its own Pull options, like one
// row of sources.yaml discover:.
type optionsSource struct {
	fakeSource
	options Options
}

// PullOptions implements PullOptionser.
func (s *optionsSource) PullOptions() Options { return s.options }

// TestPipelineUsesPerSourcePullOptions: each configured row
// reaches its own Pull with its own Options, and the discovered_from label names
// the row that produced the candidate (two tmdb rows must not leak into each
// other).
func TestPipelineUsesPerSourcePullOptions(t *testing.T) {
	st := newPipelineStore(t)
	korean := &optionsSource{
		fakeSource: fakeSource{name: "tmdb", candidates: []Candidate{{
			Title: "地域测试甲", Year: 2024, MediaType: MediaTV, Origin: "KR",
			ExternalID: "1", Source: "tmdb",
		}}},
		options: Options{Limit: 1, Region: "KR"},
	}
	trending := &optionsSource{
		fakeSource: fakeSource{name: "tmdb", candidates: []Candidate{{
			Title: "地域测试乙", Year: 2023, MediaType: MediaTV, Origin: "US",
			ExternalID: "2", Source: "tmdb",
		}}},
		options: Options{Limit: 1},
	}

	result, err := New(st, korean, trending).Run(context.Background(), Options{Limit: 99, Region: "JP"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if korean.lastOpts != korean.options {
		t.Errorf("first source saw %+v, want its own %+v", korean.lastOpts, korean.options)
	}
	if trending.lastOpts != trending.options {
		t.Errorf("second source saw %+v, want its own %+v", trending.lastOpts, trending.options)
	}
	if result.New != 2 {
		t.Errorf("new = %d, want 2", result.New)
	}

	labels := make(map[string]string, 2)
	for _, row := range storedTitles(t, st) {
		if row.NameZH == nil || row.DiscoveredFrom == nil {
			t.Fatalf("row %d has an empty name/discovered_from", row.TMDBID)
		}
		labels[*row.NameZH] = *row.DiscoveredFrom
	}
	if labels["地域测试甲"] != "tmdb:discover:KR" {
		t.Errorf("discovered_from[地域测试甲] = %q, want tmdb:discover:KR", labels["地域测试甲"])
	}
	if labels["地域测试乙"] != "tmdb:trending" {
		t.Errorf("discovered_from[地域测试乙] = %q, want tmdb:trending", labels["地域测试乙"])
	}
}

// TestPipelinePerSourceOptionsKeepFailureIsolation: a
// broken row (fake base URL / HTTP 500) must not swallow a healthy row's data,
// must land in Failures, and must not make Run return an error.
func TestPipelinePerSourceOptionsKeepFailureIsolation(t *testing.T) {
	st := newPipelineStore(t)
	broken := &optionsSource{
		fakeSource: fakeSource{name: "tmdb", err: errors.New("tmdb discover/KR: HTTP 500")},
		options:    Options{Limit: 2, Region: "KR"},
	}
	healthy := &optionsSource{
		fakeSource: fakeSource{name: "cms:good", candidates: []Candidate{{
			Title: "隔离测试剧", Year: 2022, MediaType: MediaTV, Origin: "KR",
			ExternalID: "7747", Source: "cms:good",
		}}},
		options: Options{Limit: 2, Class: "韩剧"},
	}

	result, err := New(st, broken, healthy).Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run returned an error even though one row worked: %v", err)
	}
	if result.Pulled != 1 || result.New != 1 {
		t.Errorf("result = pulled %d new %d, want 1/1", result.Pulled, result.New)
	}
	if len(result.Failures) != 1 || result.Failures[0].Source != "tmdb" {
		t.Fatalf("failures = %+v, want one tmdb failure", result.Failures)
	}
	if healthy.lastOpts != healthy.options {
		t.Errorf("healthy source saw %+v, want %+v", healthy.lastOpts, healthy.options)
	}
	if got := len(storedTitles(t, st)); got != 1 {
		t.Errorf("titles = %d, want 1 (the healthy row)", got)
	}
}

// TestPipelineNoSourcesIsAnError guards against a silent no-op run.
func TestPipelineNoSourcesIsAnError(t *testing.T) {
	if _, err := New(nil).Run(context.Background(), Options{}); err == nil {
		t.Fatal("Run with no sources succeeded, want an error")
	}
	if _, err := New(nil, nil).Run(context.Background(), Options{}); err == nil {
		t.Fatal("Run with only nil sources succeeded, want an error")
	}
}

// TestTitleKeyUsesMatchNormalize pins the shared-normalization contract:
// the key must follow match.Normalize, including season suffix stripping.
func TestTitleKeyUsesMatchNormalize(t *testing.T) {
	cases := []struct {
		title string
		year  int
		want  string
	}{
		{"爱的迫降", 2019, "爱的迫降|2019"},
		{"  爱的迫降 （２０１９） ", 2019, "爱的迫降|2019"},
		{"青之箱 Season 2", 2024, "青之箱|2024"},
		{"黑执事 第四季", 2024, "黑执事|2024"},
		{"！！！", 0, ""},
	}
	for _, tc := range cases {
		if got := TitleKey(tc.title, tc.year); got != tc.want {
			t.Errorf("TitleKey(%q, %d) = %q, want %q", tc.title, tc.year, got, tc.want)
		}
	}
	// The known rule: crc32 of the shared key, negative, never zero.
	checksum := crc32.ChecksumIEEE([]byte("爱的迫降|2019"))
	if got, want := TemporaryTitleID("爱的迫降", 2019), -int64(checksum); got != want {
		t.Errorf("TemporaryTitleID = %d, want %d", got, want)
	}
	if TemporaryTitleID("", 0) >= 0 {
		t.Error("empty title must still produce a negative ID")
	}
	if TemporaryTitleID("爱的迫降", 2020) == TemporaryTitleID("爱的迫降", 2019) {
		t.Error("different years must produce different IDs")
	}
}

func TestPipelineRemembersAliasOnTitleMatch(t *testing.T) {
	ctx := context.Background()
	st := newPipelineStore(t)
	name, year := "Known Show", 2020
	if err := st.CreateTitle(ctx, &registry.Title{TMDBID: 600, MediaType: MediaTV, State: registry.StateMatched, NameEN: &name, Year: &year}); err != nil {
		t.Fatal(err)
	}
	source := &fakeSource{name: "douban", candidates: []Candidate{
		{Title: name, Year: year, Source: "douban", ExternalID: "42"},
		{Title: "新译名", Year: year, Source: "douban", ExternalID: "42"},
	}}
	result, err := New(st, source).Run(ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range result.Outcomes {
		if out.Status != OutcomeExists || out.TMDBID != 600 {
			t.Errorf("%q = %s/%d, want exists/600", out.Title, out.Status, out.TMDBID)
		}
	}
}

func TestPipelineSeparatesTMDBMovieAndTV(t *testing.T) {
	st := newPipelineStore(t)
	tv := Candidate{Title: "A Series", MediaType: MediaTV, ExternalID: "42", Source: "tmdb"}
	movie := Candidate{Title: "A Movie", MediaType: MediaMovie, ExternalID: "42", Source: "tmdb"}
	source := &fakeSource{name: "tmdb", candidates: []Candidate{tv, movie}}
	p := New(st, source)
	ctx := context.Background()
	first, err := p.Run(ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if first.New != 2 {
		t.Fatalf("new = %d, want 2", first.New)
	}
	source.candidates[0].Title = "Renamed Series"
	source.candidates[1].Title = "Renamed Movie"
	second, err := p.Run(ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i, out := range second.Outcomes {
		if out.Status != OutcomeExists || out.TMDBID != first.Outcomes[i].TMDBID {
			t.Errorf("%s = %s/%d, want exists/%d", out.Title, out.Status, out.TMDBID, first.Outcomes[i].TMDBID)
		}
	}
}

func TestPipelineReportsEmptyKeyCollision(t *testing.T) {
	source := &fakeSource{name: "douban", candidates: []Candidate{
		{Title: "!!!", Source: "douban"}, {Title: "???", Source: "douban"}, {Title: "!!!", Source: "douban"},
	}}
	result, err := New(newPipelineStore(t), source).Run(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{OutcomeNew, OutcomeCollision, OutcomeExists} {
		if got := result.Outcomes[i].Status; got != want {
			t.Errorf("%q = %s, want %s", source.candidates[i].Title, got, want)
		}
	}
}

func TestPipelineLeavesAmbiguousTitleWithoutAlias(t *testing.T) {
	st := newPipelineStore(t)
	ctx := context.Background()
	name := "Shared Title"
	for _, id := range []int64{30, 40} {
		if err := st.CreateTitle(ctx, &registry.Title{TMDBID: id, NameZH: &name, MediaType: MediaTV, State: registry.StateMatched}); err != nil {
			t.Fatal(err)
		}
	}
	source := &fakeSource{name: "douban", candidates: []Candidate{{Title: name, Source: "douban", ExternalID: "55"}}}
	result, err := New(st, source).Run(ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if out := result.Outcomes[0]; out.Status != OutcomeExists || out.TMDBID != 0 {
		t.Errorf("ambiguous hit = %s/%d, want exists/0", out.Status, out.TMDBID)
	}
	if _, found, err := st.GetAlias(ctx, "discover:douban:55"); err != nil || found {
		t.Errorf("ambiguous alias found = %v, err = %v", found, err)
	}
}

func TestPipelineDoesNotBindMovieIDToSameNameSeries(t *testing.T) {
	st := newPipelineStore(t)
	source := &fakeSource{name: "tmdb", candidates: []Candidate{
		{Title: "Shared Name", Source: "tmdb", ExternalID: "51", MediaType: MediaTV},
		{Title: "Shared Name", Source: "tmdb", ExternalID: "88", MediaType: MediaMovie},
		{Title: "New Movie Title", Source: "tmdb", ExternalID: "88", MediaType: MediaMovie},
	}}
	result, err := New(st, source).Run(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if out := result.Outcomes[2]; out.Status != OutcomeNew {
		t.Errorf("renamed movie = %s/%d, want new", out.Status, out.TMDBID)
	}
}

// failCreateStore injects a single write failure on CreateTitle for one title
// name; everything else passes through to the real store.
type failCreateStore struct {
	*store.Store
	failName string
}

func (s *failCreateStore) CreateTitle(ctx context.Context, title *registry.Title) error {
	if s.failName != "" && title.NameZH != nil && *title.NameZH == s.failName {
		return errors.New("injected write failure")
	}
	return s.Store.CreateTitle(ctx, title)
}

// TestPipelineContinuesAfterCandidateWriteFailure: one candidate's write
// failure is reported (Failures/Errors, outcome=failed) and the remaining
// candidates still land — a single failure inside a round never aborts the
// whole round.
func TestPipelineContinuesAfterCandidateWriteFailure(t *testing.T) {
	st := newPipelineStore(t)
	source := &fakeSource{name: "douban", candidates: []Candidate{
		{Title: "坏候选", Year: 2021, MediaType: MediaTV, Source: "douban"},
		{Title: "好候选", Year: 2022, MediaType: MediaTV, Source: "douban"},
	}}
	pipeline := &Pipeline{store: &failCreateStore{Store: st, failName: "坏候选"}, sources: []Source{source}}

	result, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Pulled != 2 || result.New != 1 {
		t.Fatalf("run = pulled %d new %d, want 2/1", result.Pulled, result.New)
	}
	if len(result.Items) != 2 || len(result.Outcomes) != 2 {
		t.Fatalf("items=%d outcomes=%d, want the 1:1 invariant to hold", len(result.Items), len(result.Outcomes))
	}
	if result.Outcomes[0].Status != OutcomeFailed {
		t.Errorf("first outcome = %q, want %q", result.Outcomes[0].Status, OutcomeFailed)
	}
	if result.Outcomes[1].Status != OutcomeNew {
		t.Errorf("second outcome = %q, want %q", result.Outcomes[1].Status, OutcomeNew)
	}
	if len(result.Failures) != 1 || result.Failures[0].Source != "douban" {
		t.Fatalf("failures = %+v, want one douban failure", result.Failures)
	}
	if result.Failures[0].Kind != FailureKindStore || result.Failed != 1 {
		t.Errorf("failure kind/failed = %q/%d, want %q/1", result.Failures[0].Kind, result.Failed, FailureKindStore)
	}
	if !strings.Contains(result.Failures[0].Err.Error(), "injected write failure") ||
		!strings.Contains(result.Errors[0].Error(), "坏候选") {
		t.Errorf("failure detail = %v / %v, want the write error and the candidate title",
			result.Failures[0].Err, result.Errors[0])
	}
	// Only the good candidate reached the registry.
	if got := storedTitles(t, st); len(got) != 1 || got[0].NameZH == nil || *got[0].NameZH != "好候选" {
		t.Fatalf("stored = %+v, want only the good candidate", got)
	}
}

// failAliasStore injects a single PutAlias failure for one title name;
// everything else passes through to the real store.
type failAliasStore struct {
	*store.Store
	failName string
}

func (s *failAliasStore) PutAlias(ctx context.Context, raw string, tmdbID int64, note string) error {
	title, err := s.GetTitle(ctx, tmdbID)
	if err == nil && title.NameZH != nil && *title.NameZH == s.failName {
		return errors.New("injected alias failure")
	}
	return s.Store.PutAlias(ctx, raw, tmdbID, note)
}

// TestPipelineAliasFailureIsNotALostCandidate: the title row landed; only the
// ExternalID alias is missing. The round must not report this as a failed
// candidate (that would overstate the loss): the outcome counts as new, the
// title is in the registry, and the missing alias is the reported fact.
func TestPipelineAliasFailureIsNotALostCandidate(t *testing.T) {
	st := newPipelineStore(t)
	source := &fakeSource{name: "douban", candidates: []Candidate{
		{Title: "别名缺失", Year: 2023, MediaType: MediaTV, Source: "douban", ExternalID: "37042229"},
	}}
	pipeline := &Pipeline{store: &failAliasStore{Store: st, failName: "别名缺失"}, sources: []Source{source}}

	result, err := pipeline.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Pulled != 1 || result.New != 1 || result.Failed != 0 {
		t.Fatalf("run = pulled %d new %d failed %d, want 1/1/0", result.Pulled, result.New, result.Failed)
	}
	if result.Outcomes[0].Status != OutcomeNew {
		t.Errorf("outcome = %q, want %q (the title row landed)", result.Outcomes[0].Status, OutcomeNew)
	}
	if len(result.Failures) != 1 || result.Failures[0].Kind != FailureKindStore {
		t.Fatalf("failures = %+v, want one store failure", result.Failures)
	}
	if !strings.Contains(result.Failures[0].Err.Error(), "alias missing") ||
		!strings.Contains(result.Errors[0].Error(), "injected alias failure") {
		t.Errorf("failure detail = %v / %v, want the alias loss and the injected error",
			result.Failures[0].Err, result.Errors[0])
	}
	// The title is in the registry; the next pull finds it by title+year.
	if got := storedTitles(t, st); len(got) != 1 || got[0].NameZH == nil || *got[0].NameZH != "别名缺失" {
		t.Fatalf("stored = %+v, want the title despite the missing alias", got)
	}
}

// TestPipelineStopsOnCanceledContext: a canceled context is a systemic end,
// not a per-candidate failure. The round stops instead of grinding every
// remaining candidate against a dead context, and the cancellation is returned.
func TestPipelineStopsOnCanceledContext(t *testing.T) {
	st := newPipelineStore(t)
	source := &fakeSource{name: "douban", candidates: []Candidate{
		{Title: "甲", Year: 2021, MediaType: MediaTV, Source: "douban"},
		{Title: "乙", Year: 2022, MediaType: MediaTV, Source: "douban"},
		{Title: "丙", Year: 2023, MediaType: MediaTV, Source: "douban"},
	}}
	pipeline := &Pipeline{store: st, sources: []Source{source}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := pipeline.Run(ctx, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if result == nil {
		t.Fatal("Run returned no result")
	}
	if len(result.Outcomes) >= len(result.Items) {
		t.Errorf("outcomes = %d for %d items, want the round to stop early",
			len(result.Outcomes), len(result.Items))
	}
}
