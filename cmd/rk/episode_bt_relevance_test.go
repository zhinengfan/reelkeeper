package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// The old command-level relevance tests exercised a second Prowlarr/qB/qB.Wait
// path. Relevance and ranking now belong to internal/select, internal/source/bt
// and the shared download adapter (their tests stay there). What still belongs
// to this command is *identity*: it must resolve a registry title, never invent
// a temporary TMDB id, and never let a search term widen the trusted names.

func manualTitleStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedManualTitle(t *testing.T, st *store.Store, id int64, zh, en string, year int) {
	t.Helper()
	y := year
	ctx := context.Background()
	err := st.CreateTitle(ctx, &registry.Title{
		TMDBID: id, MediaType: "tv", NameZH: &zh, NameEN: &en,
		Year: &y, State: registry.StateAvailable,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: 1, Episode: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestResolveManualBTTitleByTMDBIDAndAlias(t *testing.T) {
	st := manualTitleStore(t)
	seedManualTitle(t, st, 9001, "芝加哥打字机", "Chicago Typewriter", 2017)
	if err := st.PutAlias(context.Background(), "Chicago Typewriter 2017", 9001, "confirmed"); err != nil {
		t.Fatal(err)
	}

	id, err := resolveManualBTTitle(context.Background(), st, &episodeFetchOptions{tmdbID: 9001, title: "芝加哥打字机"})
	if err != nil || id != 9001 {
		t.Fatalf("id=%d err=%v, want 9001", id, err)
	}
	if _, err := resolveManualBTTitle(context.Background(), st, &episodeFetchOptions{tmdbID: 9001, title: "完全无关的名字"}); err == nil {
		t.Fatal("accepted an --title outside the registry identity")
	}
	if id, err := resolveManualBTTitle(context.Background(), st,
		&episodeFetchOptions{title: "Chicago Typewriter 2017"}); err != nil || id != 9001 {
		t.Fatalf("alias lookup id=%d err=%v, want 9001", id, err)
	}
}

func TestResolveManualBTTitleUniqueAmbiguousAndMissing(t *testing.T) {
	st := manualTitleStore(t)
	seedManualTitle(t, st, 9101, "同名剧", "Same Name", 2022)
	seedManualTitle(t, st, 9102, "同名剧", "Same Name", 2024)

	ctx := context.Background()
	if id, err := resolveManualBTTitle(ctx, st, &episodeFetchOptions{title: "同名剧", year: 2022}); err != nil || id != 9101 {
		t.Fatalf("year disambiguation id=%d err=%v, want 9101", id, err)
	}
	_, ambiguous := resolveManualBTTitle(ctx, st, &episodeFetchOptions{title: "同名剧"})
	if ambiguous == nil || !strings.Contains(ambiguous.Error(), "9101") || !strings.Contains(ambiguous.Error(), "9102") {
		t.Fatalf("ambiguous error = %v, want both tmdb ids", ambiguous)
	}
	_, missing := resolveManualBTTitle(ctx, st, &episodeFetchOptions{title: "不存在的剧"})
	if missing == nil || !strings.Contains(missing.Error(), "registry") {
		t.Fatalf("missing error = %v, want a registry hint", missing)
	}
	_, none := resolveManualBTTitle(ctx, st, &episodeFetchOptions{})
	if none == nil {
		t.Fatal("accepted a fetch with no identity flags")
	}
}

func TestManualBTOptionsKeepAuthorizationExplicit(t *testing.T) {
	base := func() *episodeFetchOptions {
		return &episodeFetchOptions{
			tmdbID: 9001, season: 1, seasonSet: true, episodes: "1", mediaType: "tv",
		}
	}
	cases := map[string]func(*episodeFetchOptions){
		"query":       func(o *episodeFetchOptions) { o.query = "wide term" },
		"prefer-tags": func(o *episodeFetchOptions) { o.preferTags = []string{"tag"} },
		"min-seeders": func(o *episodeFetchOptions) { o.minSeeders = 50 },
		"max-size-gb": func(o *episodeFetchOptions) { o.maxSizeGB = 5 },
		"open range":  func(o *episodeFetchOptions) { o.episodes = "1-" },
		"empty entry": func(o *episodeFetchOptions) { o.episodes = "1,,5" },
		"descending":  func(o *episodeFetchOptions) { o.episodes = "10-5" },
		"zero":        func(o *episodeFetchOptions) { o.episodes = "0" },
		"outside":     func(o *episodeFetchOptions) { o.episodes = "1-1000" },
		"movie":       func(o *episodeFetchOptions) { o.mediaType = "movie" },
		"no-season":   func(o *episodeFetchOptions) { o.seasonSet = false },
		"no-episode":  func(o *episodeFetchOptions) { o.episodes = "" },
		"alias+id":    func(o *episodeFetchOptions) { o.aliases = []string{"extra"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			opts := base()
			mutate(opts)
			if err := validateManualBTOpts(opts); err == nil {
				t.Fatalf("accepted unsupported option %q", name)
			}
		})
	}
	for _, spec := range []string{"1", "1-12", "1,3,5", "8-12,12-14", "all"} {
		o := base()
		o.episodes = spec
		if err := validateManualBTOpts(o); err != nil {
			t.Errorf("valid %q rejected: %v", spec, err)
		}
	}
}
