package cms

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// TestFetchItemSkipsDeadFirstLine: line 1 is dead, line 2
// is alive, and FetchItem must return line 2 in CMS order.
func TestFetchItemSkipsDeadFirstLine(t *testing.T) {
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		rec.add(r.URL.Path)
		base := "http://" + r.Host

		switch {
		case r.URL.Path == "/api.php/provide/vod/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[{
				"vod_id":1,
				"vod_name":"爱的迫降",
				"vod_year":"2019",
				"vod_area":"韩国",
				"vod_class":"剧情,韩剧",
				"vod_play_from":"line1$$$line2",
				"vod_play_url":"第01集$%s/dead/1#第02集$%s/dead/2$$$第01集$%s/alive/1#第02集$%s/alive/2"
			}]}`, base, base, base, base)
		case r.URL.Path == "/dead/1" || r.URL.Path == "/dead/1/index.m3u8":
			http.Error(w, "line 1 is dead", http.StatusNotFound)
		case r.URL.Path == "/alive/1":
			// Parse page: 200 but HTML, so the raw candidate must be rejected.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<html><body>parse page</body></html>")
		case r.URL.Path == "/alive/1/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, tinyPlaylist)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := testClient(t, srv.URL+"/api.php/provide/vod/")
	items, err := client.Search(context.Background(), "爱的迫降")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	result, err := client.FetchItem(context.Background(), items[0])
	if err != nil {
		t.Fatalf("FetchItem: %v", err)
	}
	if result.Item.VodName != "爱的迫降" {
		t.Fatalf("item = %+v, want 爱的迫降", result.Item)
	}
	if result.Line.Name != "line2" {
		t.Errorf("line.Name = %q, want line2", result.Line.Name)
	}
	if len(result.Line.Episodes) != 2 {
		t.Errorf("line.Episodes = %d, want the whole line's 2 episodes", len(result.Line.Episodes))
	}
	wantReal := srv.URL + "/alive/1/index.m3u8"
	if result.URL != wantReal {
		t.Errorf("real = %q, want %q", result.URL, wantReal)
	}

	// Line 1 must be probed (raw then index) before line 2 is attempted.
	wantPaths := []string{
		"/api.php/provide/vod/",
		"/dead/1",
		"/dead/1/index.m3u8",
		"/alive/1",
		"/alive/1/index.m3u8",
	}
	if got := rec.all(); strings.Join(got, ",") != strings.Join(wantPaths, ",") {
		t.Errorf("request order = %v, want %v", got, wantPaths)
	}
}

func TestFetchItemNoPlayableLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		if r.URL.Path == "/api.php/provide/vod/" {
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"x","vod_play_from":"line1","vod_play_url":"第01集$http://%s/dead/1"}]}`, r.Host)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html>nope</html>")
	}))
	defer srv.Close()

	client := testClient(t, srv.URL+"/api.php/provide/vod/")
	items, err := client.Search(context.Background(), "x")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	result, err := client.FetchItem(context.Background(), items[0])
	if err == nil {
		t.Fatal("FetchItem: nil error, want ErrNoPlayableLine")
	}
	if !errors.Is(err, ErrNoPlayableLine) {
		t.Fatalf("error = %v, want errors.Is(ErrNoPlayableLine)", err)
	}
	if result != nil {
		t.Fatalf("got %+v, want nil on failure", result)
	}
}

func TestFetchItemWithoutLines(t *testing.T) {
	_, err := testClient(t, "http://example.test/api.php/provide/vod/").
		FetchItem(context.Background(), Item{VodID: 7, VodName: "空条目"})
	if err == nil || !errors.Is(err, ErrNoPlayableLine) {
		t.Fatalf("error = %v, want ErrNoPlayableLine", err)
	}
	if !strings.Contains(err.Error(), "no play lines") {
		t.Fatalf("error = %q, want no play lines context", err)
	}
}

func TestFetchBestNoResults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		_, _ = io.WriteString(w, `{"code":1,"list":[]}`)
	}))
	defer srv.Close()

	item, line, real, err := testClient(t, srv.URL).FetchBest(context.Background(), "不存在的剧")
	if err == nil || !errors.Is(err, ErrNoPlayableLine) {
		t.Fatalf("error = %v, want ErrNoPlayableLine", err)
	}
	if item != nil || line != nil || real != "" {
		t.Fatalf("got (%+v, %+v, %q), want all empty", item, line, real)
	}
}

func TestFetchBestPropagatesSearchError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		http.Error(w, "search broke", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, _, _, err := testClient(t, srv.URL).FetchBest(context.Background(), "x")
	if err == nil {
		t.Fatal("FetchBest: nil error, want search error")
	}
	if errors.Is(err, ErrNoPlayableLine) {
		t.Fatalf("error = %v, must not be masked as ErrNoPlayableLine", err)
	}
	if !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("error = %q, want HTTP 500 context", err)
	}
}

// TestFetchBestPicksExactTitleOverContainment proves the package no longer has
// a private title rule: FetchBest delegates to internal/select, which prefers
// the exact title even when the CMS lists the containment hit first.
func TestFetchBestPicksExactTitleOverContainment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		base := "http://" + r.Host
		switch {
		case r.URL.Path == "/api.php/provide/vod/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[
				{"vod_id":1,"vod_name":"爱的迫降花絮","vod_year":"2019","vod_area":"韩国","vod_class":"韩剧","vod_play_from":"主线","vod_play_url":"第01集$%s/1.m3u8"},
				{"vod_id":2,"vod_name":"爱的迫降","vod_year":"2019","vod_area":"韩国","vod_class":"韩剧","vod_play_from":"主线","vod_play_url":"第01集$%s/2.m3u8"}
			]}`, base, base)
		case strings.HasSuffix(r.URL.Path, ".m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, tinyPlaylist)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	item, _, real, err := testClient(t, srv.URL+"/api.php/provide/vod/").FetchBest(context.Background(), "爱的迫降")
	if err != nil {
		t.Fatalf("FetchBest: %v", err)
	}
	if item.VodID != 2 {
		t.Errorf("picked vod_id=%d, want 2 (the exact title)", item.VodID)
	}
	if !strings.Contains(real, "/2.m3u8") {
		t.Errorf("probed %q, want the chosen entry's line", real)
	}
}

// TestFetchBestRefusesContainsOnly is the anti-cross-show guard at this layer: a
// documentary that merely contains the keyword must not be picked silently.
func TestFetchBestRefusesContainsOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		_, _ = io.WriteString(w, `{"code":1,"list":[
			{"vod_id":76137,"vod_name":"纳斯卡：全速狂飙 第二季","vod_year":"2025","vod_area":"美国","vod_class":"纪录","vod_remarks":"第5集完结","vod_play_from":"主线","vod_play_url":"第01集$http://example.test/1.m3u8"}
		]}`)
	}))
	defer srv.Close()

	_, _, _, err := testClient(t, srv.URL).FetchBest(context.Background(), "狂飙")
	if err == nil {
		t.Fatal("FetchBest: nil error, want the containment match to be refused")
	}
	if !errors.Is(err, selector.ErrBelowThreshold) && !errors.Is(err, selector.ErrAllFiltered) {
		t.Fatalf("error = %v, want a select threshold/filter error", err)
	}
	if !strings.Contains(err.Error(), "76137") || !strings.Contains(err.Error(), "title contains 20") {
		t.Errorf("error must name the candidate and its score:\n%s", err)
	}
}

// TestFetchBestRefusesAmbiguousSameName: two exact-title
// entries and no year is an error naming both, never the first one.
func TestFetchBestRefusesAmbiguousSameName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		_, _ = io.WriteString(w, `{"code":1,"list":[
			{"vod_id":145126,"vod_name":"黑暗荣耀","vod_year":"2024","vod_area":"中国大陆","vod_class":"现代都市"},
			{"vod_id":7747,"vod_name":"黑暗荣耀","vod_year":"2022","vod_area":"韩国","vod_class":"韩剧","vod_actor":"宋慧乔"}
		]}`)
	}))
	defer srv.Close()

	_, _, _, err := testClient(t, srv.URL).FetchBest(context.Background(), "黑暗荣耀")
	if !errors.Is(err, selector.ErrAmbiguous) {
		t.Fatalf("error = %v, want selector.ErrAmbiguous", err)
	}
	for _, want := range []string{"145126", "7747", "2024", "2022", "中国大陆", "韩国"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ambiguity error is missing %q:\n%s", want, err)
		}
	}
}

// TestSearchDecodesActor proves the new vod_actor field reaches select's
// has_actor signal instead of being dropped by the typed struct.
func TestSearchDecodesActor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		_, _ = io.WriteString(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"x","vod_actor":"宋慧乔,李到晛"}]}`)
	}))
	defer srv.Close()

	items, err := testClient(t, srv.URL).Search(context.Background(), "x")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(items) != 1 || items[0].VodActor != "宋慧乔,李到晛" {
		t.Fatalf("items = %+v, want VodActor decoded", items)
	}
}

// TestFetchItemEndToEnd drives through the real HTTP
// path: one search response with the two same-name entries demoalpha returns, and
// the year (applied by internal/select) decides which vod_id is probed.
func TestFetchItemEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertSiteHeaders(t, r)
		base := "http://" + r.Host
		switch {
		case r.URL.Path == "/api.php/provide/vod/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[
				{"vod_id":145126,"vod_name":"黑暗荣耀","vod_year":"2024","vod_area":"中国大陆","vod_class":"现代都市","vod_play_from":"主线","vod_play_url":"第01集$%s/145126/1.m3u8"},
				{"vod_id":7747,"vod_name":"黑暗荣耀","vod_year":"2022","vod_area":"韩国","vod_class":"韩剧","vod_play_from":"主线","vod_play_url":"第01集$%s/7747/1.m3u8"}
			]}`, base, base)
		case strings.HasSuffix(r.URL.Path, ".m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, tinyPlaylist)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := testClient(t, srv.URL+"/api.php/provide/vod/")
	ctx := context.Background()
	items, err := client.Search(ctx, "黑暗荣耀")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	candidates := make([]selector.Candidate, 0, len(items))
	for _, item := range items {
		candidates = append(candidates, selector.Candidate{
			Site: "stub", ID: item.VodID, Title: item.VodName,
			Year: selector.ParseYear(item.VodYear), Area: item.VodArea, Class: item.VodClass,
		})
	}

	for _, tc := range []struct {
		year    int
		wantVOD int64
	}{
		{2022, 7747},
		{2024, 145126},
	} {
		decision, err := selector.Pick(candidates, selector.Query{Title: "黑暗荣耀", Year: tc.year}, nil)
		if err != nil {
			t.Fatalf("Pick(wantYear=%d): %v", tc.year, err)
		}
		result, err := client.FetchItem(ctx, items[decision.Index])
		if err != nil {
			t.Fatalf("FetchItem(wantYear=%d): %v", tc.year, err)
		}
		if result.Item.VodID != tc.wantVOD {
			t.Errorf("wantYear=%d picked vod_id=%d, want %d", tc.year, result.Item.VodID, tc.wantVOD)
		}
		if !strings.Contains(result.URL, "/"+strconv.FormatInt(tc.wantVOD, 10)+"/") {
			t.Errorf("wantYear=%d probed URL = %q, want the chosen entry's line", tc.year, result.URL)
		}
	}
}

func TestFetchItemReportsCanceledProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer srv.Close()
	item := Item{PlayURL: "E1$" + srv.URL + "/one.m3u8"}
	if _, err := testClient(t, srv.URL).FetchItem(ctx, item); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled probe returned %v", err)
	}
}
