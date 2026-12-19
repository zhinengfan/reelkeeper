package main

// ID-space checks for locator-issuing callers.
//
// A stable cms[].key may carry mirror endpoints, but a mirror without
// `shared_id: true` does not share the key's vod_id space. Its item must never
// become a persisted `site|vod` locator: `rk episode fetch` writes a strm from
// that locator and `rk auto` stores it in the source table, and playback resolves
// it through the site's shared endpoints — where the same number is a different
// work. These tests pin that counterexample (same vod_id, different title) for
// both writers, plus the control where the mirror is declared shared.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

const crossSpaceVodID = 171577

// crossSpaceSite starts a baseline and a mirror for one stable key.
//
//   - baseline: search fails with HTTP 500, but its own vod 171577 is
//     "另一部作品" — the collision a cross-space locator would resolve to.
//   - mirror: search for 谷雨 returns vod 171577 (the same number, another work).
//
// The two endpoints are mounted through sources.yaml with endpoints[], so the
// site key and the endpoint order are exactly what production uses.
type crossSpaceSite struct {
	baseline *httptest.Server
	mirror   *httptest.Server
}

func newCrossSpaceSite(t *testing.T) *crossSpaceSite {
	t.Helper()
	site := &crossSpaceSite{}

	site.baseline = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ids") != "" {
			fmt.Fprintf(w, `{"code":1,"list":[{
				"vod_id": %d, "vod_name": "另一部作品", "vod_year": "2020", "vod_area": "韩国",
				"vod_class": "韩剧", "vod_play_from": "m3u8",
				"vod_play_url": "第01集$http://%s/other.m3u8"}]}`, crossSpaceVodID, r.Host)
			return
		}
		// A reachable, failing API: no cooldown, so the mirror is still tried.
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("<html>search broken</html>"))
	}))
	t.Cleanup(site.baseline.Close)

	site.mirror = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/e1.m3u8" || r.URL.Path == "/e2.m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"))
			return
		}
		base := "http://" + r.Host
		fmt.Fprintf(w, `{"code":1,"list":[{
			"vod_id": %d, "vod_name": "谷雨", "vod_year": "2017", "vod_area": "韩国",
			"vod_class": "韩剧", "vod_play_from": "m3u8",
			"vod_play_url": "第01集$%s/e1.m3u8#第02集$%s/e2.m3u8"}]}`,
			crossSpaceVodID, base, base)
	}))
	t.Cleanup(site.mirror.Close)
	return site
}

// sourcesYAML renders one site with a baseline api and a mirror endpoint. The
// mirror only shares the ID space when shared is true.
func (s *crossSpaceSite) sourcesYAML(mediaRoot string, shared bool) string {
	sharedLine := ""
	if shared {
		sharedLine = "\n        shared_id: true"
	}
	return fmt.Sprintf(`cms:
  - key: stub
    name: 基线站
    api: %s/api.php/provide/vod/
    referer: https://baseline.example.test/
    alive: true
    endpoints:
      - api: %s/api.php/provide/vod/
        referer: https://mirror.example.test/%s
fntv:
  media_root: %s
`, s.baseline.URL, s.mirror.URL, sharedLine, mediaRoot)
}

func writeCrossSpaceSources(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sources.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return path
}

func (s *crossSpaceSite) cmssources(shared bool) []config.CMSSource {
	return []config.CMSSource{{
		Key:     "stub",
		Name:    "基线站",
		API:     s.baseline.URL + "/api.php/provide/vod/",
		Referer: "https://baseline.example.test/",
		Alive:   true,
		Endpoints: []config.CMSEndpoint{
			{API: s.mirror.URL + "/api.php/provide/vod/", Referer: "https://mirror.example.test/", SharedID: shared},
		},
	}}
}

// TestAutoFinderDoesNotPersistACrossSpaceLocator covers the automatic source
// writer: FindSources must not emit `site|vod` for an item that came from an
// unconfirmed ID space (the source table would keep it and materialization would
// write a strm from it).
func TestAutoFinderDoesNotPersistACrossSpaceLocator(t *testing.T) {
	site := newCrossSpaceSite(t)

	nameZH := "谷雨"
	title := &registry.Title{NameZH: &nameZH, MediaType: "tv", TMDBID: 1}
	finder, err := newAutoSourceFinder(site.cmssources(false), nil, nil, nil, 2*time.Second, nil)
	if err != nil {
		t.Fatalf("newAutoSourceFinder: %v", err)
	}
	result, err := finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: title,
		Year:  2017,
	})
	if err == nil {
		t.Fatalf("FindSources succeeded with a cross-space mirror: %+v", result.Sources)
	}
	if len(result.Sources) != 0 {
		t.Fatalf("sources = %+v, want none", result.Sources)
	}
	for _, source := range result.Sources {
		if source.Locator == fmt.Sprintf("stub|%d", crossSpaceVodID) {
			t.Fatalf("persisted a cross-space locator: %+v", source)
		}
	}

	// Control: a declared-shared mirror is a normal source.
	sharedFinder, err := newAutoSourceFinder(site.cmssources(true), nil, nil, nil, 2*time.Second, nil)
	if err != nil {
		t.Fatalf("newAutoSourceFinder(shared): %v", err)
	}
	sharedResult, err := sharedFinder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: title,
		Year:  2017,
	})
	if err != nil {
		t.Fatalf("FindSources(shared): %v", err)
	}
	wantLocator := fmt.Sprintf("stub|%d", crossSpaceVodID)
	found := false
	for _, source := range sharedResult.Sources {
		if source.Locator == wantLocator {
			found = true
		}
	}
	if !found {
		t.Fatalf("sources = %+v, want locator %q", sharedResult.Sources, wantLocator)
	}
}

// strmFilesUnder lists .strm files below dir (missing dir = no files).
func strmFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".strm") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return files
}
