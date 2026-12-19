package discover

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// TestBangumiRankMapsSubjects covers the rank endpoint mapping, the name_cn
// fallback, skipping unusable subjects, and the required User-Agent header.
func TestBangumiRankMapsSubjects(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v0/subjects" {
			t.Errorf("path = %q, want /v0/subjects", r.URL.Path)
		}
		if got := r.Header.Get("User-Agent"); got != bangumiDefaultUserAgent {
			t.Errorf("User-Agent = %q, want %q", got, bangumiDefaultUserAgent)
		}
		q := r.URL.Query()
		for key, want := range map[string]string{
			"type": "2", "sort": "rank", "limit": "20", "offset": "0",
		} {
			if got := q.Get(key); got != want {
				t.Errorf("query %s = %q, want %q", key, got, want)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"id":326,"name":"攻殻機動隊 S.A.C. 2nd GIG","name_cn":"攻壳机动队 S.A.C. 2nd GIG","date":"2004-01-01","platform":"TV","rating":{"score":9.2}},
			{"id":876,"name":"CLANNAD 〜AFTER STORY〜","name_cn":"","date":"2008-10-02","platform":"WEB","rating":{"score":9.2}},
			{"id":0,"name":"no id","name_cn":"无 ID","date":"2020-01-01","platform":"TV","rating":{"score":1}},
			{"id":5,"name":"","name_cn":"   ","date":"2020-01-01","platform":"TV","rating":{"score":1}}
		],"total":4,"limit":20,"offset":0}`)
	}))
	defer srv.Close()

	src := NewBangumi(BangumiConfig{BaseURL: srv.URL})
	cands, err := src.Pull(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1 (a short page ends pagination)", requests)
	}
	if len(cands) != 2 {
		t.Fatalf("len(candidates) = %d, want 2 (id 0 and empty-title entries are skipped): %+v", len(cands), cands)
	}

	first := cands[0]
	if first.Title != "攻壳机动队 S.A.C. 2nd GIG" {
		t.Errorf("Title = %q", first.Title)
	}
	if first.Year != 2004 {
		t.Errorf("Year = %d, want 2004", first.Year)
	}
	if first.MediaType != MediaAnime {
		t.Errorf("MediaType = %q, want %q", first.MediaType, MediaAnime)
	}
	if first.Origin != "JP" {
		t.Errorf("Origin = %q, want JP", first.Origin)
	}
	if first.ExternalID != "326" {
		t.Errorf("ExternalID = %q, want 326", first.ExternalID)
	}
	if first.Source != "bangumi" {
		t.Errorf("Source = %q, want bangumi", first.Source)
	}
	if first.Remark != "TV" {
		t.Errorf("Remark = %q, want TV (platform)", first.Remark)
	}
	if first.Score != 9.2 {
		t.Errorf("Score = %v, want 9.2", first.Score)
	}

	// name_cn is empty: the original name must be used instead of dropping it.
	if cands[1].Title != "CLANNAD 〜AFTER STORY〜" {
		t.Errorf("fallback Title = %q", cands[1].Title)
	}
	if cands[1].Year != 2008 {
		t.Errorf("fallback Year = %d, want 2008", cands[1].Year)
	}
}

// TestBangumiRankPagination verifies that offset advances by the number of
// subjects actually returned and that the last page asks only for what is
// still missing.
func TestBangumiRankPagination(t *testing.T) {
	var offsets, limits []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offsets = append(offsets, offset)
		limits = append(limits, limit)

		var b strings.Builder
		b.WriteString(`{"data":[`)
		for i := 0; i < limit; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			id := offset + i + 1
			fmt.Fprintf(&b, `{"id":%d,"name_cn":"作品%d","date":"2020-01-01","platform":"TV","rating":{"score":8}}`, id, id)
		}
		b.WriteString(`],"total":0}`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, b.String())
	}))
	defer srv.Close()

	src := NewBangumi(BangumiConfig{BaseURL: srv.URL})
	cands, err := src.Pull(context.Background(), Options{Limit: 30})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(cands) != 30 {
		t.Fatalf("len(candidates) = %d, want 30", len(cands))
	}
	if want := []int{0, 20}; !bangumiEqualInts(offsets, want) {
		t.Errorf("offsets = %v, want %v", offsets, want)
	}
	if want := []int{20, 10}; !bangumiEqualInts(limits, want) {
		t.Errorf("limits = %v, want %v", limits, want)
	}
	if cands[29].ExternalID != "30" {
		t.Errorf("last ExternalID = %q, want 30", cands[29].ExternalID)
	}
}

// TestBangumiForbiddenNeedsUserAgent covers the live API's 403: the source
// always sends a UA, so a 403 must be reported with an actionable hint.
func TestBangumiForbiddenNeedsUserAgent(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		if gotUA == "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Forbidden")
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "Forbidden: blocked for testing")
	}))
	defer srv.Close()

	src := NewBangumi(BangumiConfig{BaseURL: srv.URL})
	_, err := src.Pull(context.Background(), Options{Limit: 1})
	if err == nil {
		t.Fatal("Pull succeeded, want a 403 error")
	}
	if gotUA == "" {
		t.Fatal("request had an empty User-Agent")
	}
	for _, want := range []string{"403", "User-Agent", "rank page"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

// TestBangumiCalendar checks the second pull mode: weekday remarks, air_date
// years, the Limit cap, and the calendar path.
func TestBangumiCalendar(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/calendar" {
			t.Errorf("path = %q, want /calendar", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[
			{"weekday":{"en":"Mon","cn":"星期一"},"items":[
				{"id":390200,"name":"列女战纪","name_cn":"列女战纪：女娲石记","air_date":"2026-10-05","rating":{"score":3.6}},
				{"id":390201,"name":"名称2","name_cn":"","air_date":"2026-10-06","rating":{"score":7.5}}
			]},
			{"weekday":{"en":"Tue","cn":""},"items":[
				{"id":390202,"name":"名称3","name_cn":"星期二番","air_date":"2025-01-02","rating":{"score":8.1}}
			]}
		]`)
	}))
	defer srv.Close()

	src := NewBangumi(BangumiConfig{BaseURL: srv.URL})
	cands, err := src.Pull(context.Background(), Options{Tag: "calendar"})
	if err != nil {
		t.Fatalf("Pull(calendar): %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("len(candidates) = %d, want 3", len(cands))
	}
	if cands[0].Title != "列女战纪：女娲石记" || cands[0].Year != 2026 || cands[0].Remark != "星期一" {
		t.Errorf("first candidate = %+v", cands[0])
	}
	if cands[1].Title != "名称2" || cands[1].Year != 2026 || cands[1].Remark != "星期一" {
		t.Errorf("second candidate = %+v", cands[1])
	}
	// cn is empty on Tuesday: fall back to the English weekday.
	if cands[2].Remark != "Tue" {
		t.Errorf("third Remark = %q, want Tue", cands[2].Remark)
	}
	if cands[0].Score != 3.6 || cands[2].Score != 8.1 {
		t.Errorf("scores = %v, %v", cands[0].Score, cands[2].Score)
	}

	limited, err := src.Pull(context.Background(), Options{Tag: "daily", Limit: 2})
	if err != nil {
		t.Fatalf("Pull(daily, limit=2): %v", err)
	}
	if len(limited) != 2 {
		t.Errorf("limited len = %d, want 2", len(limited))
	}
	if requests != 2 {
		t.Errorf("requests = %d, want 2", requests)
	}
}

// TestBangumiUnknownMode rejects a typo instead of silently pulling the rank.
func TestBangumiUnknownMode(t *testing.T) {
	src := NewBangumi(BangumiConfig{})
	_, err := src.Pull(context.Background(), Options{Tag: "trending"})
	if err == nil || !strings.Contains(err.Error(), "unknown mode") {
		t.Fatalf("error = %v, want unknown mode", err)
	}
}

// TestBangumiErrors covers malformed JSON, HTTP 500, empty data, a custom UA
// and a non-absolute base URL.
func TestBangumiErrors(t *testing.T) {
	t.Run("bad json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"data":`)
		}))
		defer srv.Close()
		_, err := NewBangumi(BangumiConfig{BaseURL: srv.URL}).Pull(context.Background(), Options{Limit: 1})
		if err == nil || !strings.Contains(err.Error(), "decode") {
			t.Fatalf("error = %v, want a decode error", err)
		}
	})

	t.Run("http 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream exploded")
		}))
		defer srv.Close()
		_, err := NewBangumi(BangumiConfig{BaseURL: srv.URL}).Pull(context.Background(), Options{Limit: 1})
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "upstream exploded") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("empty data is not an error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("User-Agent"); got != "custom-agent/9" {
				t.Errorf("User-Agent = %q, want custom-agent/9", got)
			}
			_, _ = io.WriteString(w, `{"data":[]}`)
		}))
		defer srv.Close()
		cands, err := NewBangumi(BangumiConfig{BaseURL: srv.URL, UserAgent: " custom-agent/9 "}).Pull(context.Background(), Options{Limit: 1})
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
		if len(cands) != 0 {
			t.Errorf("len = %d, want 0", len(cands))
		}
	})

	t.Run("non-absolute base url", func(t *testing.T) {
		_, err := NewBangumi(BangumiConfig{BaseURL: "api.bgm.tv"}).Pull(context.Background(), Options{Limit: 1})
		if err == nil || !strings.Contains(err.Error(), "not absolute") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestBangumiYear(t *testing.T) {
	cases := []struct {
		date string
		want int
	}{
		{"2004-01-01", 2004},
		{"2026-10-05", 2026},
		{"1999", 1999},
		{"", 0},
		{"abcd-01-01", 0},
		{"1800-01-01", 0},
		{"3000-01-01", 0},
	}
	for _, c := range cases {
		if got := bangumiYear(c.date); got != c.want {
			t.Errorf("bangumiYear(%q) = %d, want %d", c.date, got, c.want)
		}
	}
}

func bangumiEqualInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
