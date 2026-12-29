package lifecycle

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// These fixtures use invented records with the observed API field layout.
const favoriteListFixture = `{
  "code": 0,
  "msg": "",
  "data": {
    "total": 1,
    "list": [
      {
        "guid": "00000000000000000000000000000001",
        "type": "TV",
        "title": "示例长片",
        "tv_title": "",
        "trim_id": "tt900001",
        "imdb_id": "tt00000001",
        "is_favorite": 1,
        "watched": 0,
        "watched_ts": 0,
        "season_number": 1,
        "episode_number": 0,
        "number_of_seasons": 1,
        "number_of_episodes": 36,
        "local_number_of_episodes": 12,
        "release_date": "2024-04-07",
        "air_date": "2024-04-07",
        "parent_guid": "",
        "parent_title": ""
      }
    ]
  }
}`

// playListFixture is /v/api/v1/play/list: data is a BARE ARRAY (not {list:...})
// and there is no tmdb id anywhere — only the Chinese show name (tv_title).
// Three distinct records exercise decoding and matching by title.
const playListFixture = `{
  "code": 0,
  "msg": "",
  "data": [
    {
      "guid": "00000000000000000000000000000002",
      "type": "Episode",
      "tv_title": "示例剧集2",
      "title": "逃出火场",
      "parent_guid": "00000000000000000000000000000003",
      "parent_title": "",
      "trim_id": null,
      "imdb_id": "",
      "season_number": 1,
      "episode_number": 1,
      "watched": 0,
      "watched_ts": 0,
      "number_of_episodes": 0,
      "local_number_of_episodes": 12,
      "runtime": 19
    },
    {
      "guid": "00000000000000000000000000000004",
      "type": "Episode",
      "tv_title": "示例剧集3",
      "title": "风起时",
      "parent_guid": "00000000000000000000000000000005",
      "parent_title": "",
      "trim_id": null,
      "imdb_id": "",
      "season_number": 1,
      "episode_number": 1,
      "watched": 0,
      "watched_ts": 0,
      "number_of_episodes": 0,
      "local_number_of_episodes": 6,
      "runtime": 45
    },
    {
      "guid": "00000000000000000000000000000006",
      "type": "Episode",
      "tv_title": "示例剧集4",
      "title": "初恋",
      "parent_guid": "00000000000000000000000000000007",
      "parent_title": "",
      "trim_id": null,
      "imdb_id": "",
      "season_number": 1,
      "episode_number": 1,
      "watched": 0,
      "watched_ts": 0,
      "number_of_episodes": 0,
      "local_number_of_episodes": 16,
      "runtime": 62
    }
  ]
}`

// Acceptance #2: the real favorite/list body maps trim_id "tt900001" to
// TMDBID 900001 and is_favorite:1 (an integer, not a bool) to Favorited.
func TestFavoriteListRealPayloadUsesTrimID(t *testing.T) {
	yes := true
	records, err := decodeWatchRecords([]byte(favoriteListFixture), &yes)
	if err != nil {
		t.Fatalf("decode favorite/list fixture: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	record := records[0]
	if record.TMDBID != 900001 {
		t.Fatalf("TMDBID = %d, want 900001 from trim_id=tt900001 (imdb_id=tt00000001 must NOT be used)",
			record.TMDBID)
	}
	if record.Favorited == nil || !*record.Favorited {
		t.Fatalf("Favorited = %v, want true from is_favorite:1", record.Favorited)
	}
	if record.Name != "示例长片" {
		t.Errorf("Name = %q, want the favorite's title", record.Name)
	}
	if record.GUID != "00000000000000000000000000000001" {
		t.Errorf("GUID = %q, want the payload's guid", record.GUID)
	}
	// episode_number is 0 on a favorite row and means nothing: reading it as
	// progress would make a favorite look like it started playing.
	if record.WatchedTo != nil {
		t.Errorf("WatchedTo = %v, want nil (episode_number:0 is not watch progress)", *record.WatchedTo)
	}
	if record.LastSeen != nil {
		t.Errorf("LastSeen = %v, want nil (watched_ts:0)", *record.LastSeen)
	}
}

// Acceptance #3 + #4: the real play/list body parses three records, 示例剧集2 and
// 示例剧集4 match title.name_zh (watched_to=1), and 示例剧集3 — which the registry
// does not know — is reported by name and guid instead of silently dropped.
func TestPlayListRealPayloadMatchesByName(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 1001, registry.StateAvailable, "示例剧集2")
	env.seedTitle(t, 1002, registry.StateAvailable, "示例剧集4")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0,"data":{"favorite":1,"movie":12,"tv":64,"total":76}}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, `{"code":0,"data":{"total":0,"list":[]}}`)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, playListFixture)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok-046"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.Skipped != 1 {
		t.Errorf("skipped=%d, want 1 unresolved playback record", result.Skipped)
	}
	if result.Records != 3 {
		t.Fatalf("Records = %d, want 3 parsed play records (result: %+v)", result.Records, result)
	}
	if result.UserStates != 2 || result.Watching != 2 {
		t.Fatalf("UserStates = %d Watching = %d, want 2/2 (示例剧集2, 示例剧集4)", result.UserStates, result.Watching)
	}

	for _, tmdbID := range []int64{1001, 1002} {
		user, found, err := env.aux.GetUserState(ctx, tmdbID)
		if err != nil || !found {
			t.Fatalf("GetUserState(%d): found=%v err=%v", tmdbID, found, err)
		}
		if user.WatchedTo == nil || *user.WatchedTo != 1 {
			t.Errorf("user_state %d watched_to = %v, want 1 (episode_number)", tmdbID, user.WatchedTo)
		}
		if user.Favorited != nil {
			t.Errorf("user_state %d favorited = %v, want nil (play/list says nothing about favorites)", tmdbID, *user.Favorited)
		}
	}
	if got := env.state(t, 1001); got != registry.StateWatching {
		t.Errorf("示例剧集2 state = %s, want Watching", got)
	}

	if !containsWarning(result.Warnings, "示例剧集3") {
		t.Fatalf("warnings = %v, want a warning naming 示例剧集3", result.Warnings)
	}
	if !containsWarning(result.Warnings, "00000000000000000000000000000004") {
		t.Fatalf("warnings = %v, want the unmatched record's guid", result.Warnings)
	}
	if !containsWarning(result.Warnings, "without tmdb_id") {
		t.Fatalf("warnings = %v, want the missing-tmdb_id count too", result.Warnings)
	}
	// A name that resolved must say how it resolved.
	if !containsNote(result.Notes, "name_exact") {
		t.Errorf("notes = %v, want the name_exact resolution trace", result.Notes)
	}
}

// Acceptance #4, focused: a play record whose show is unknown is never silent.
func TestPlayListUnmatchedRecordIsReported(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)

	body := `{"code":0,"data":[{"guid":"no-such-show-guid","type":"Episode","tv_title":"库里没有的剧",` +
		`"title":"第一集","parent_guid":"","parent_title":"","trim_id":null,"imdb_id":"",` +
		`"season_number":1,"episode_number":1,"watched":0,"watched_ts":0}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, `{"code":0,"data":{"total":0,"list":[]}}`)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.UserStates != 0 {
		t.Fatalf("UserStates = %d, want 0", result.UserStates)
	}
	if !containsWarning(result.Warnings, "库里没有的剧") || !containsWarning(result.Warnings, "no-such-show-guid") {
		t.Fatalf("warnings = %v, want both the tv_title and the guid", result.Warnings)
	}
}

// Acceptance #5: trim_id null / "" / "abc" / "ttabc" is "no id" — no panic, no
// silent zero. A favorite with a garbage trim_id still shows the count warning.
func TestTrimIDStrictParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int64
		ok   bool
	}{
		{"tt + digits", "tt900001", 900001, true},
		{"trimmed", " tt900001 ", 900001, true},
		{"upper case tt", "TT900001", 900001, true},
		{"movie", "tm900002", 900002, true},
		{"signed", "tm+42", 0, false},
		{"overflow", "tm9223372036854775808", 0, false},
		{"leading zeroes", "tt0900001", 900001, true},
		{"empty", "", 0, false},
		{"no prefix", "900001", 0, false},
		{"prefix only", "tt", 0, false},
		{"letters", "ttabc", 0, false},
		{"mixed", "tt12a50", 0, false},
		{"imdb-style alpha", "tt00000001x", 0, false},
		{"zero id", "tt0", 0, false},
		{"negative", "tt-1", 0, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			id, _, ok := parseTrimID(testCase.raw)
			if id != testCase.want || ok != testCase.ok {
				t.Fatalf("parseTrimID(%q) = (%d, %v), want (%d, %v)",
					testCase.raw, id, ok, testCase.want, testCase.ok)
			}
		})
	}

	// The same values must survive the JSON decoder: null included.
	yes := true
	for _, trim := range []string{`null`, `""`, `"abc"`, `"ttabc"`, `"tt"`, `"tt0"`} {
		t.Run("decode trim_id "+trim, func(t *testing.T) {
			body := `{"code":0,"data":{"total":1,"list":[{"guid":"g1",` +
				`"title":"有名字没 id","trim_id":` + trim + `,"is_favorite":1}]}}`
			records, err := decodeWatchRecords([]byte(body), &yes)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(records) != 1 {
				t.Fatalf("records = %d, want 1 (a garbage trim_id must not drop the row)", len(records))
			}
			if records[0].TMDBID != 0 {
				t.Fatalf("TMDBID = %d, want 0 for trim_id=%s", records[0].TMDBID, trim)
			}
			if records[0].Name != "有名字没 id" {
				t.Errorf("Name = %q, want the title", records[0].Name)
			}
		})
	}
}

// A favorite whose trim_id is not the documented shape is explained, so the
// operator sees why the row had no id.
func TestTrimIDGarbageIsNoted(t *testing.T) {
	body := `{"code":0,"data":{"total":1,"list":[{"guid":"g1","title":"怪 trim_id",` +
		`"trim_id":"abc","is_favorite":1}]}}`
	records, notes, err := decodeWatchRecordsShape([]byte(body), favoriteRecordShape(boolPtr(true)))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(records) != 1 || records[0].TMDBID != 0 {
		t.Fatalf("records = %+v, want one id-less record", records)
	}
	if !containsNote(notes, "trim_id") || !containsNote(notes, "abc") {
		t.Fatalf("notes = %v, want a note explaining the invalid trim_id", notes)
	}
}

// is_favorite is an integer in the real payload. Both values must map, and a
// play row (which has no favorite field) must not invent one.
func TestIsFavoriteIntegerMapping(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"code":0,"data":{"list":[{"trim_id":"tt1","is_favorite":1}]}}`, true},
		{`{"code":0,"data":{"list":[{"trim_id":"tt1","is_favorite":0}]}}`, false},
		{`{"code":0,"data":{"list":[{"trim_id":"tt1","is_favorite":true}]}}`, true},
	}
	for _, testCase := range cases {
		records, err := decodeWatchRecords([]byte(testCase.body), nil)
		if err != nil {
			t.Fatalf("decode %s: %v", testCase.body, err)
		}
		if len(records) != 1 {
			t.Fatalf("records = %d, want 1", len(records))
		}
		if records[0].Favorited == nil || *records[0].Favorited != testCase.want {
			t.Fatalf("Favorited = %v, want %v for %s", records[0].Favorited, testCase.want, testCase.body)
		}
	}

	play := playRecordShape()
	records, _, err := decodeWatchRecordsShape([]byte(playListFixture), play)
	if err != nil {
		t.Fatalf("decode play fixture: %v", err)
	}
	for _, record := range records {
		if record.Favorited != nil {
			t.Fatalf("Favorited = %v on a play record, want nil", *record.Favorited)
		}
	}
}

// Acceptance #6: favorite/list uses data:{total,list:[...]}, play/list uses a
// bare data:[...]. Both shapes must decode, and the envelope choice must not
// change which endpoint's field mapping is applied.
func TestDecodeBothEnvelopeShapes(t *testing.T) {
	records, err := decodeWatchRecords([]byte(favoriteListFixture), boolPtr(true))
	if err != nil || len(records) != 1 {
		t.Fatalf("favorite data.list: records=%d err=%v, want 1", len(records), err)
	}
	if records[0].TMDBID != 900001 {
		t.Fatalf("favorite TMDBID = %d, want 900001", records[0].TMDBID)
	}

	played, notes, err := decodeWatchRecordsShape([]byte(playListFixture), playRecordShape())
	if err != nil || len(played) != 3 {
		t.Fatalf("play data array: records=%d err=%v, want 3", len(played), err)
	}
	if len(notes) != 0 {
		t.Fatalf("notes = %v, want none for season 1", notes)
	}
	if played[0].Name != "示例剧集2" || played[0].TMDBID != 0 {
		t.Fatalf("play record = %+v, want tv_title 示例剧集2 and no tmdb id", played[0])
	}
	if played[0].WatchedTo == nil || *played[0].WatchedTo != 1 {
		t.Fatalf("watched_to = %v, want 1 (episode_number)", played[0].WatchedTo)
	}

	// The same play records wrapped in {list:[...]} still decode: the shape is
	// chosen by the endpoint, not guessed from the envelope.
	wrapped := strings.Replace(playListFixture, `"data": [`, `"data": {"total": 3, "list": [`, 1)
	wrapped = strings.Replace(wrapped, "\n  ]\n}", "\n  ]}\n}", 1)
	if nested, _, err := decodeWatchRecordsShape([]byte(wrapped), playRecordShape()); err != nil || len(nested) != 3 {
		t.Fatalf("play data.list: records=%d err=%v, want 3 (payload: %s)", len(nested), err, wrapped)
	}
}

// Only season 1 is mapped for now; later seasons are skipped with a note instead
// of silently overwriting watched_to.
func TestPlayRecordLaterSeasonIsSkippedWithNote(t *testing.T) {
	body := `{"code":0,"data":[{"guid":"s2-guid","tv_title":"某剧第二季","title":"第一集",` +
		`"season_number":2,"episode_number":1,"trim_id":null,"watched_ts":0}]}`
	records, notes, err := decodeWatchRecordsShape([]byte(body), playRecordShape())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("records = %+v, want the season-2 row skipped", records)
	}
	if !containsNote(notes, "某剧第二季") || !containsNote(notes, "S2E1") {
		t.Fatalf("notes = %v, want the skipped season and episode", notes)
	}
}

// watched_ts becomes LastSeen when non-zero (the real capture has 0, which must
// stay nil rather than 1970).
func TestPlayRecordWatchedTSIsLastSeen(t *testing.T) {
	body := `{"code":0,"data":[{"guid":"g1","tv_title":"有进度","title":"第一集",` +
		`"season_number":1,"episode_number":2,"watched_ts":1750000000}]}`
	records, _, err := decodeWatchRecordsShape([]byte(body), playRecordShape())
	if err != nil || len(records) != 1 {
		t.Fatalf("decode: records=%d err=%v", len(records), err)
	}
	if records[0].LastSeen == nil || *records[0].LastSeen != 1750000000 {
		t.Fatalf("LastSeen = %v, want 1750000000", records[0].LastSeen)
	}

	zero := `{"code":0,"data":[{"guid":"g1","tv_title":"没进度","season_number":1,"episode_number":1,"watched_ts":0}]}`
	records, _, err = decodeWatchRecordsShape([]byte(zero), playRecordShape())
	if err != nil || len(records) != 1 {
		t.Fatalf("decode zero watched_ts: records=%d err=%v", len(records), err)
	}
	if records[0].LastSeen != nil {
		t.Fatalf("LastSeen = %v, want nil for watched_ts:0", *records[0].LastSeen)
	}
}

// End to end with the real favorite body: 900001 is seeded, gets Favorited=true
// and no progress, and does not leave Available.
func TestFavoriteFixtureEndToEnd(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 900001, registry.StateAvailable, "示例长片")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0,"data":{"favorite":1,"movie":12,"tv":64,"total":76}}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, favoriteListFixture)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, `{"code":0,"data":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.Records != 1 || result.UserStates != 1 || result.Watching != 0 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want records=1 user_states=1 watching=0 skipped=0", result)
	}
	user, found, err := env.aux.GetUserState(ctx, 900001)
	if err != nil || !found {
		t.Fatalf("GetUserState(900001): found=%v err=%v", found, err)
	}
	if user.Favorited == nil || !*user.Favorited {
		t.Fatalf("favorited = %v, want true", user.Favorited)
	}
	if user.WatchedTo != nil {
		t.Fatalf("watched_to = %v, want nil", *user.WatchedTo)
	}
	if got := env.state(t, 900001); got != registry.StateAvailable {
		t.Errorf("state = %s, want Available (a favorite is not watch progress)", got)
	}
}

// The play fixture and the favorite fixture share one show: after name
// resolution the two records must merge into a single user_state row (favorited
// + watched_to) instead of two.
func TestFavoriteAndPlayMergeAfterNameResolution(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 900001, registry.StateAvailable, "示例长片")

	favorite := `{"code":0,"data":{"total":1,"list":[{"guid":"fav-1",` +
		`"title":"示例长片","trim_id":"tt900001","is_favorite":1}]}}`
	play := `{"code":0,"data":[{"guid":"play-1","tv_title":"示例长片",` +
		`"title":"第一集","season_number":1,"episode_number":4,"watched_ts":1750000001}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, favorite)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, play)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.Records != 1 || result.UserStates != 1 || result.Watching != 1 {
		t.Fatalf("result = %+v, want one merged record: records=1 user_states=1 watching=1", result)
	}
	user, found, err := env.aux.GetUserState(ctx, 900001)
	if err != nil || !found {
		t.Fatalf("GetUserState: found=%v err=%v", found, err)
	}
	if user.Favorited == nil || !*user.Favorited {
		t.Fatalf("favorited = %v, want true from favorite/list", user.Favorited)
	}
	if user.WatchedTo == nil || *user.WatchedTo != 4 {
		t.Fatalf("watched_to = %v, want 4 from play/list", user.WatchedTo)
	}
	if user.LastSeen == nil || *user.LastSeen != 1750000001 {
		t.Fatalf("last_seen = %v, want 1750000001", user.LastSeen)
	}
}

// A favorite whose trim_id is valid but whose TMDB id the registry does not
// know is reported by name/id, never dropped silently.
func TestFavoriteUnknownTMDBIDIsReported(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, favoriteListFixture)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, `{"code":0,"data":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.UserStates != 1 {
		t.Fatalf("UserStates = %d, want 1 (user_state is written even without a title row)", result.UserStates)
	}
	if !containsWarning(result.Warnings, "900001") || !containsWarning(result.Warnings, "示例长片") {
		t.Fatalf("warnings = %v, want the tmdb id and the show name", result.Warnings)
	}
}

// Acceptance #4.2: a name that only differs by normalization still resolves,
// and the score fallback path is exercised when the literal map misses.
func TestPlayRecordNormalizedNameMatches(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 3001, registry.StateAvailable, "财阀家的小儿子")

	actually := fmt.Sprintf(`{"code":0,"data":[{"guid":"g-norm","tv_title":"财阀家的小儿子 第二季",` +
		`"title":"第一集","season_number":1,"episode_number":2,"watched_ts":0}]}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, `{"code":0,"data":[]}`)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, actually)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	// 第二季 is stripped by match.Normalize, so the literal name index hit is
	// what must resolve this — not a warning.
	if result.UserStates != 1 {
		t.Fatalf("result = %+v, want the normalized name to resolve (warnings: %v)", result, result.Warnings)
	}
	user, found, err := env.aux.GetUserState(ctx, 3001)
	if err != nil || !found {
		t.Fatalf("GetUserState: found=%v err=%v", found, err)
	}
	if user.WatchedTo == nil || *user.WatchedTo != 2 {
		t.Fatalf("watched_to = %v, want 2", user.WatchedTo)
	}
}

// A non-string msg (object/number) and a null/empty msg used to reduce the
// error to an empty "code %d: ": the raw text now stays in the error, so what
// 飞牛 said is still knowable from the returned fact. null unmarshals into a
// string without error, so it needs the empty-string guard too.
func TestErrorCodeWithNonStringMsgKeepsRawText(t *testing.T) {
	cases := []struct{ body, want string }{
		{`{"code":500,"msg":{"detail":"配额不足","req_id":"r-9"}}`, "配额不足"},
		{`{"code":500,"msg":42}`, "42"},
		{`{"code":500,"msg":null}`, "null"},
		{`{"code":500,"msg":""}`, `""`},
	}
	for _, tc := range cases {
		_, _, err := decodeWatchRecordsShape([]byte(tc.body), favoriteRecordShape(nil))
		if err == nil {
			t.Fatalf("decode %s accepted an error envelope", tc.body)
		}
		if !strings.Contains(err.Error(), "code 500") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("decode %s: err = %v, want code 500 and the raw msg text %q", tc.body, err, tc.want)
		}
	}
}

func containsNote(notes []string, needle string) bool {
	for _, note := range notes {
		if strings.Contains(note, needle) {
			return true
		}
	}
	return false
}
