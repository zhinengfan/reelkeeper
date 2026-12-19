package discover

import (
	"bufio"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMikanRequiresBase(t *testing.T) {
	if _, err := NewMikan(MikanConfig{}).Pull(context.Background(), Options{}); err == nil || !strings.Contains(err.Error(), "MIKAN_BASE") {
		t.Fatalf("unconfigured RSS: %v", err)
	}
}

// TestMikanRealTitleSamples runs the extractor over RSS titles. Inputs and
// expected outputs live in testdata/mikan_titles.tsv so extraction quality can
// be reviewed without reading the parser.
func TestMikanRealTitleSamples(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "mikan_titles.tsv"))
	if err != nil {
		t.Fatalf("open testdata: %v", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	count := 0
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 5 {
			t.Fatalf("line %d: got %d columns, want 5", lineNo, len(fields))
		}
		wantEpisode, err := strconv.Atoi(fields[2])
		if err != nil {
			t.Fatalf("line %d: episode %q: %v", lineNo, fields[2], err)
		}
		wantYear, err := strconv.Atoi(fields[3])
		if err != nil {
			t.Fatalf("line %d: year %q: %v", lineNo, fields[3], err)
		}

		parsed, ok := mikanParseTitle(fields[0])
		if !ok {
			t.Errorf("line %d: title was dropped: %q", lineNo, fields[0])
			continue
		}
		if parsed.Title != fields[1] {
			t.Errorf("line %d: title = %q, want %q\n  raw: %s", lineNo, parsed.Title, fields[1], fields[0])
		}
		if parsed.Episode != wantEpisode {
			t.Errorf("line %d: episode = %d, want %d\n  raw: %s", lineNo, parsed.Episode, wantEpisode, fields[0])
		}
		if parsed.Year != wantYear {
			t.Errorf("line %d: year = %d, want %d\n  raw: %s", lineNo, parsed.Year, wantYear, fields[0])
		}
		if parsed.Origin != fields[4] {
			t.Errorf("line %d: origin = %q, want %q\n  raw: %s", lineNo, parsed.Origin, fields[4], fields[0])
		}
		// Logged so `go test -v` produces the input -> output table.
		t.Logf("%s\n    -> %q ep=%d year=%d origin=%s", fields[0], parsed.Title, parsed.Episode, parsed.Year, parsed.Origin)
		count++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan testdata: %v", err)
	}
	if count < 10 {
		t.Fatalf("only %d real samples, want at least 10", count)
	}
}

// TestMikanAggregatesSameWork: five episodes of one season make one Candidate
// whose Remark is the latest episode. A different season stays separate.
func TestMikanAggregatesSameWork(t *testing.T) {
	base := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
	items := make([]mikanItem, 0, 6)
	for ep := 1; ep <= 5; ep++ {
		raw := fmt.Sprintf("[沸班亚马制作组] 示例长片 第三季 - %02d [CR WebRip 1080p H265 Veryslow AAC][简繁内封字幕]", ep)
		items = append(items, mikanTestItem(raw, base.Add(time.Duration(ep)*time.Minute)))
	}
	// Same franchise, different season: must NOT be merged (the season number
	// must be kept).
	items = append(items, mikanTestItem(
		"[沸班亚马制作组] 示例长片 第二季 - 06 [CR WebRip 1080p H265 Veryslow AAC][简繁内封字幕]",
		base.Add(time.Hour),
	))

	cands := mikanPull(t, items...)
	if len(cands) != 2 {
		t.Fatalf("len(candidates) = %d, want 2: %+v", len(cands), cands)
	}

	byTitle := mikanByTitle(cands)
	season3, ok := byTitle["示例长片 第三季"]
	if !ok {
		t.Fatalf("missing season 3 candidate: %+v", cands)
	}
	if season3.Remark != "Available through episode 5" {
		t.Errorf("season 3 Remark = %q, want Available through episode 5", season3.Remark)
	}
	season2, ok := byTitle["示例长片 第二季"]
	if !ok {
		t.Fatalf("missing season 2 candidate: %+v", cands)
	}
	if season2.Remark != "Available through episode 6" {
		t.Errorf("season 2 Remark = %q, want Available through episode 6", season2.Remark)
	}
}

// TestMikanAggregatesAcrossGroups: the same work uploaded by five different
// fansub groups (with/without a space in the name) collapses to one Candidate.
func TestMikanAggregatesAcrossGroups(t *testing.T) {
	base := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
	titles := []string{
		"[ANi] FX Senshi KURUMICHAN /  FX 战士久留美 - 04 [1080P][Baha][WEB-DL][AAC AVC][CHT][MP4]",
		"[桜都字幕组] FX战士久留美 / FX Senshi Kurumi-chan [03][1080P][简繁内封]",
		"[黒ネズミたち] FX 战士久留美 / FX Senshi Kurumi-chan - 04 (ABEMA 1920x1080 AVC AAC MKV)",
		"[Nix-Raws] FX 战士久留美 / FX 战士久留美 / FX戦士くるみちゃん / FX Senshi Kurumi chan S01E04 [CR WEB-DL 1080p AVC AAC][简繁内封]",
		"[绿茶字幕组] FX战士久留美 / FX Senshi Kurumi-chan [02][WebRip][1080p][简繁日内封]",
	}
	items := make([]mikanItem, 0, len(titles))
	for i, title := range titles {
		items = append(items, mikanTestItem(title, base.Add(time.Duration(i)*time.Minute)))
	}

	cands := mikanPull(t, items...)
	if len(cands) != 1 {
		t.Fatalf("len(candidates) = %d, want 1: %+v", len(cands), cands)
	}
	if cands[0].Title != "FX 战士久留美" {
		t.Errorf("Title = %q, want FX 战士久留美 (the most frequent spelling)", cands[0].Title)
	}
	if cands[0].Remark != "Available through episode 4" {
		t.Errorf("Remark = %q, want Available through episode 4", cands[0].Remark)
	}
	if cands[0].MediaType != MediaAnime || cands[0].Source != "mikan" {
		t.Errorf("candidate type/source = %q/%q", cands[0].MediaType, cands[0].Source)
	}
	if !strings.HasPrefix(cands[0].ExternalID, "mikan-") || len(cands[0].ExternalID) != len("mikan-")+16 {
		t.Errorf("ExternalID = %q, want mikan-<16 hex>", cands[0].ExternalID)
	}
}

// TestMikanDiscardsUntitleableEntries: release-tag-only or empty items are
// dropped, not turned into candidates, and never panic.
func TestMikanDiscardsUntitleableEntries(t *testing.T) {
	base := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
	items := []mikanItem{
		mikanTestItem("[字幕组]", base),
		mikanTestItem("【悠哈璃羽字幕社】", base),
		mikanTestItem("[1080p][x264][AAC][简繁内封]", base),
		mikanTestItem("[字幕组] - 03 [1080P][x264]", base),
		mikanTestItem("[字幕组]（日配版）", base),
		mikanTestItem("第03话", base),
		mikanTestItem("第二季", base),
		mikanTestItem("", base),
		mikanTestItem("   ", base),
		mikanTestItem("[ANi] 某番 - 01 [1080P]", base),
	}

	cands := mikanPull(t, items...)
	if len(cands) != 1 {
		t.Fatalf("len(candidates) = %d, want 1: %+v", len(cands), cands)
	}
	if cands[0].Title != "某番" || cands[0].Remark != "Available through episode 1" {
		t.Errorf("candidate = %+v, want 某番 / Available through episode 1", cands[0])
	}
}

// TestMikanBracketAndEpisodePatterns covers the required title surgery:
// leading group, trailing brackets, all listed episode forms, and season kept.
func TestMikanBracketAndEpisodePatterns(t *testing.T) {
	cases := []struct {
		raw   string
		title string
		ep    int
	}{
		{"[字幕组] 某番 第03话 [1080P][简繁内封]", "某番", 3},
		{"[字幕组] 某番 第3集 [1080P]", "某番", 3},
		{"[字幕组] 某番 第09话 END", "某番", 9},
		{"[字幕组] 某番 - 03v2 [简繁]", "某番", 3},
		{"[字幕组] 某番 03v2 [简繁内封]", "某番", 3},
		{"[字幕组] 某番 [05][1080p]", "某番", 5},
		{"[字幕组] 某番 S01E04 [1080P]", "某番", 4},
		{"[字幕组] 某番 第二季 - 02 [1080P]", "某番 第二季", 2},
		{"[字幕组] 某番 第三季 第09话", "某番 第三季", 9},
		{"[字幕组] 某番 第01-12话 [1080p]", "某番", 12},
		{"[葬送的芙莉莲] 第二季 - 03 [1080P]", "葬送的芙莉莲 第二季", 3},
	}
	for _, c := range cases {
		parsed, ok := mikanParseTitle(c.raw)
		if !ok {
			t.Errorf("dropped: %q", c.raw)
			continue
		}
		if parsed.Title != c.title || parsed.Episode != c.ep {
			t.Errorf("%q -> %q ep=%d, want %q ep=%d", c.raw, parsed.Title, parsed.Episode, c.title, c.ep)
		}
	}
}

// TestMikanGroupKey checks that season spellings collapse to one key, while
// different seasons do not.
func TestMikanGroupKey(t *testing.T) {
	same := [][]string{
		{"青之箱 第二季", "青之箱 Season 2", "青之箱 S2", "青之箱 2", "青之箱　第二季"},
		{"冰剑的魔术师将要统一世界 2", "冰剑的魔术师将要统一世界 II"},
		{"死神 千年血战篇 祸进谭", "死神 千年血战篇-祸进谭-", "死神 千年血战篇：祸进谭"},
		{"关于我在无意间被隔壁的天使变成废柴这件事2", "关于我在无意间被隔壁的天使变成废柴这件事 第二季"},
	}
	for _, group := range same {
		want := mikanGroupKey(group[0])
		if want == "" {
			t.Fatalf("empty key for %q", group[0])
		}
		for _, title := range group[1:] {
			if got := mikanGroupKey(title); got != want {
				t.Errorf("mikanGroupKey(%q) = %q, want %q (from %q)", title, got, want, group[0])
			}
		}
	}

	season1 := mikanGroupKey("某番 第一季")
	season2 := mikanGroupKey("某番 第二季")
	season3 := mikanGroupKey("某番 第三季")
	if season1 == season2 || season2 == season3 || season1 == season3 {
		t.Errorf("different seasons collided: %q %q %q", season1, season2, season3)
	}

	// ExternalID must be deterministic and season-sensitive.
	first := mikanExternalID(mikanGroupKey("青之箱 第二季"))
	if second := mikanExternalID(mikanGroupKey("青之箱 Season 2")); first != second {
		t.Errorf("same work got different ids: %q != %q", first, second)
	}
	if other := mikanExternalID(mikanGroupKey("青之箱 第三季")); first == other {
		t.Errorf("different seasons share id %q", first)
	}
}

// TestMikanLimit keeps the source contract: Limit caps the aggregated result.
func TestMikanLimit(t *testing.T) {
	base := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
	items := []mikanItem{
		mikanTestItem("[字幕组] 甲番 - 01 [1080P]", base),
		mikanTestItem("[字幕组] 乙番 - 01 [1080P]", base.Add(time.Minute)),
	}
	cands := mikanPull(t, items...)
	if len(cands) != 2 {
		t.Fatalf("len = %d, want 2", len(cands))
	}
	if cands[0].Title != "乙番" {
		t.Errorf("order = %q first, want newest 乙番", cands[0].Title)
	}

	srv := mikanTestServer(t, http.StatusOK, mikanTestFeed(t, items...), "")
	defer srv.Close()
	limited, err := NewMikan(MikanConfig{BaseURL: srv.URL}).Pull(context.Background(), Options{Limit: 1})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(limited) != 1 {
		t.Fatalf("len = %d, want 1", len(limited))
	}
}

// TestMikanEmptyAndBrokenResponses covers the required explicit errors.
func TestMikanEmptyAndBrokenResponses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"empty body", http.StatusOK, "", "empty RSS"},
		{"whitespace only", http.StatusOK, "  \n\t ", "empty RSS"},
		{"zero items", http.StatusOK, `<?xml version="1.0"?><rss version="2.0"><channel><title>x</title></channel></rss>`, "no items"},
		{"not xml", http.StatusOK, "not xml at all", "decode RSS"},
		{"html error page", http.StatusOK, "<html><body>blocked</body></html>", "decode RSS"},
		{"bad xml", http.StatusOK, `<?xml version="1.0"?><rss><channel><item>`, "decode RSS"},
		{"http 500", http.StatusInternalServerError, "upstream exploded", "HTTP 500"},
		{"http 403", http.StatusForbidden, "Forbidden", "403"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := mikanTestServer(t, c.status, []byte(c.body), "")
			defer srv.Close()
			_, err := NewMikan(MikanConfig{BaseURL: srv.URL}).Pull(context.Background(), Options{})
			if err == nil {
				t.Fatalf("Pull succeeded, want an error containing %q", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %q, want it to contain %q", err, c.want)
			}
		})
	}

	t.Run("bad base url", func(t *testing.T) {
		_, err := NewMikan(MikanConfig{BaseURL: "feed.example"}).Pull(context.Background(), Options{})
		if err == nil || !strings.Contains(err.Error(), "not absolute") {
			t.Fatalf("error = %v", err)
		}
	})
}

// TestMikanUserAgent asserts the browser UA that the live feed expects.
func TestMikanUserAgent(t *testing.T) {
	body := mikanTestFeed(t, mikanTestItem("[字幕组] 某番 - 01 [1080P]", time.Time{}))
	srv := mikanTestServer(t, http.StatusOK, body, "Mozilla/5.0 custom test agent")
	defer srv.Close()

	src := NewMikan(MikanConfig{BaseURL: srv.URL, UserAgent: " Mozilla/5.0 custom test agent "})
	if _, err := src.Pull(context.Background(), Options{}); err != nil {
		t.Fatalf("Pull: %v", err)
	}

	// The default UA is a desktop browser string, not a bare Go UA.
	defaultSrv := mikanTestServer(t, http.StatusOK, body, "")
	defer defaultSrv.Close()
	if _, err := NewMikan(MikanConfig{BaseURL: defaultSrv.URL}).Pull(context.Background(), Options{}); err != nil {
		t.Fatalf("Pull with default UA: %v", err)
	}
}

// TestMikanNamespaceAndPubDate proves that <torrent xmlns="..."> is decoded by
// local name and that the newest item sorts first.
func TestMikanNamespaceAndPubDate(t *testing.T) {
	feed := `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0"><channel><title>test</title>
  <item><title>[字幕组] 旧番 - 01 [1080P]</title><guid>1</guid>
    <torrent xmlns="https://feed.example/0.1/"><pubDate>2026-10-22T02:30:46.648847</pubDate></torrent></item>
  <item><title>[字幕组] 新番 - 01 [1080P]</title><guid>2</guid>
    <torrent xmlns="https://feed.example/0.1/"><pubDate>2026-10-23T02:30:46.648847</pubDate></torrent></item>
</channel></rss>`
	srv := mikanTestServer(t, http.StatusOK, []byte(feed), "")
	defer srv.Close()

	cands, err := NewMikan(MikanConfig{BaseURL: srv.URL}).Pull(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("len = %d, want 2", len(cands))
	}
	if cands[0].Title != "新番" {
		t.Errorf("first = %q, want 新番 (newest pubDate)", cands[0].Title)
	}

	for _, raw := range []string{
		"2026-10-23T02:30:46.648847",
		"2026-10-23T02:30:46Z",
		"2026-10-23 02:30:46",
		"Thu, 23 Oct 2026 02:30:46 +0800",
		"2026-10-23",
	} {
		if got := mikanItemTime(mikanItem{Torrent: mikanTorrent{PubDate: raw}}); got.IsZero() {
			t.Errorf("mikanItemTime(%q) is zero", raw)
		}
	}
	if got := mikanItemTime(mikanItem{}); !got.IsZero() {
		t.Errorf("empty pubDate = %v, want zero", got)
	}
}

// TestMikanNoPanic feeds malformed fragments through the extractor.
func TestMikanNoPanic(t *testing.T) {
	titles := []string{
		"", " ", "\t", "[", "]", "[]", "【】", "()", "(", ")", "（）",
		"第", "第季", "S", "S0", "S99E", "第03话", "第99999话",
		"- 0", " - 03", "[03", "03]", "【字幕组", "字幕组】",
		strings.Repeat("[1080p]", 100),
		strings.Repeat("番", 5000),
		"[字幕组] 某番 " + strings.Repeat(" - 03 ", 50),
	}
	for _, raw := range titles {
		_, _ = mikanParseTitle(raw)
	}
}

// --- helpers -------------------------------------------------------------

func mikanTestItem(title string, pub time.Time) mikanItem {
	item := mikanItem{Title: title, GUID: title}
	if !pub.IsZero() {
		item.Torrent.PubDate = pub.Format("2006-01-02T15:04:05.999999")
	}
	return item
}

func mikanTestFeed(t *testing.T, items ...mikanItem) []byte {
	t.Helper()
	feed := mikanRSS{Channel: mikanChannel{Title: "test", Items: items}}
	body, err := xml.Marshal(feed)
	if err != nil {
		t.Fatalf("marshal test feed: %v", err)
	}
	return append([]byte(xml.Header), body...)
}

// mikanTestServer serves the given body at /RSS/Classic. wantUA, when set, is
// asserted inside the handler; every request must carry a non-empty UA.
func mikanTestServer(t *testing.T, status int, body []byte, wantUA string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != mikanClassicPath {
			t.Errorf("path = %q, want %q", r.URL.Path, mikanClassicPath)
		}
		ua := r.Header.Get("User-Agent")
		if ua == "" {
			t.Errorf("request had an empty User-Agent")
		}
		if wantUA != "" && ua != wantUA {
			t.Errorf("User-Agent = %q, want %q", ua, wantUA)
		} else if wantUA == "" && !strings.HasPrefix(ua, "Mozilla/5.0") {
			t.Errorf("default User-Agent = %q, want a browser UA", ua)
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write(body)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = w.Write(body)
	}))
}

func mikanPull(t *testing.T, items ...mikanItem) []Candidate {
	t.Helper()
	body := mikanTestFeed(t, items...)
	srv := mikanTestServer(t, http.StatusOK, body, "")
	defer srv.Close()
	cands, err := NewMikan(MikanConfig{BaseURL: srv.URL}).Pull(context.Background(), Options{Limit: 100})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	return cands
}

func mikanByTitle(cands []Candidate) map[string]Candidate {
	out := make(map[string]Candidate, len(cands))
	for _, c := range cands {
		out[c.Title] = c
	}
	return out
}

func TestMikanKeepsTitleWordsAndGroupsEquivalentSeasons(t *testing.T) {
	candidates := mikanPull(t,
		mikanTestItem("[ANi] Summer Time Rendering - 04 [1080p]", time.Time{}),
		mikanTestItem("[ANi] 示例 第2季 - 02 [1080p]", time.Time{}),
		mikanTestItem("[ANi] 示例 第二季 - 03 [1080p]", time.Time{}),
	)
	if len(candidates) != 2 {
		t.Errorf("got %d candidates, want 2", len(candidates))
	}
	titles := mikanByTitle(candidates)
	if _, found := titles["Summer Time Rendering"]; !found {
		t.Error("missing Summer Time Rendering")
	}
	if got := titles["示例 第2季"].Remark; got != "Available through episode 3" {
		t.Errorf("第2季 remark = %q, want Available through episode 3", got)
	}
}
