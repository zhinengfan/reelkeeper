package lifecycle

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/match"
)

// DefaultFeiniuBase is the 飞牛影视 HTTP endpoint.
// It is only a default; library sync never fails because the host is wrong when
// no token is configured (it does not call the network at all in that case).
const DefaultFeiniuBase = "http://127.0.0.1:8005"

// FeiniuConfig configures the 飞牛 client. Token is read from
// os.Getenv("FNTV_TOKEN") by the CLI; an empty token is a valid deployment
// (inotify still makes files appear) and turns every token endpoint into a
// no-op, never an error.
type FeiniuConfig struct {
	Signing    *fntv.SigningConfig
	BaseURL    string        // Defaults to DefaultFeiniuBase.
	Token      string        // Empty = token features disabled.
	Timeout    time.Duration // Per-request timeout; zero means 20s.
	HTTPClient *http.Client  // For tests; zero means a client with Timeout.
}

// FeiniuClient talks to the 飞牛影视 API.
type FeiniuClient struct {
	baseURL string
	token   string
	signing fntv.SigningConfig
	hc      *http.Client
}

// NewFeiniuClient builds a client, applying the documented defaults.
func NewFeiniuClient(cfg FeiniuConfig) *FeiniuClient {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultFeiniuBase
	}
	base = strings.TrimRight(base, "/")

	hc := cfg.HTTPClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 20 * time.Second
		}
		hc = &http.Client{Timeout: timeout}
	}
	signing := fntv.SigningFromEnv()
	if cfg.Signing != nil {
		signing = *cfg.Signing
	}
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &FeiniuClient{baseURL: base, token: strings.TrimSpace(cfg.Token), signing: signing, hc: &client}
}

// TokenConfigured reports whether FNTV_TOKEN was supplied.
func (c *FeiniuClient) TokenConfigured() bool {
	return c != nil && c.token != ""
}

func (c *FeiniuClient) SigningError() error {
	return c.signing.Err()
}

// FeiniuSummary is the subset of /v/api/v1/mediadb/sum used as a reachability
// probe. The endpoint is documented as token-free, so a deployment without a
// token could still call it; FetchUserState deliberately does not, to guarantee
// that "no token" means "no network".
type FeiniuSummary struct {
	Code    int    `json:"code"`
	Message string `json:"msg"`
}

// Summary calls GET /v/api/v1/mediadb/sum.
func (c *FeiniuClient) Summary(ctx context.Context) (*FeiniuSummary, error) {
	if c == nil {
		return nil, errors.New("feiniu: client is nil")
	}
	body, err := c.do(ctx, http.MethodGet, "/v/api/v1/mediadb/sum", nil)
	if err != nil {
		return nil, err
	}
	summary := &FeiniuSummary{}
	if err := json.Unmarshal(body, summary); err != nil {
		return nil, fmt.Errorf("feiniu: decode mediadb/sum: %w", err)
	}
	if summary.Code != 0 && summary.Code != 200 {
		return summary, fmt.Errorf("feiniu: mediadb/sum code %d", summary.Code)
	}
	return summary, nil
}

// WatchRecord is one title's synced user state. Pointers preserve "this endpoint did
// not say", which PutUserState stores as COALESCE(NULL, old). GUID and Season are kept
// only so a record that cannot be resolved to a TMDB id can be reported by name.
type WatchRecord struct {
	favoriteMedia string
	TMDBID        int64  `json:"tmdb_id"`
	Name          string `json:"name,omitempty"`
	GUID          string `json:"guid,omitempty"`
	Year          int    `json:"year,omitempty"`
	Season        int    `json:"season,omitempty"`
	Favorited     *bool  `json:"favorited,omitempty"`
	WatchedTo     *int   `json:"watched_to,omitempty"`
	LastSeen      *int64 `json:"last_seen,omitempty"`
}

type UserStateFeeds struct {
	FavoritesRead bool `json:"favorites_read"`
	PlaybackRead  bool `json:"playback_read"`
}

// FetchResult is one library sync fetch. Notes are informational observations (a skipped
// season, a name matched through scoring instead of a literal name) that must not look
// like failures; Warnings are records that could not be used.
type FetchResult struct {
	UserStateFeeds
	replaceFavorites bool
	Records          []WatchRecord `json:"records,omitempty"`
	Warnings         []string      `json:"warnings,omitempty"`
	Notes            []string      `json:"notes,omitempty"`
	Reachable        bool          `json:"reachable"`
}

// FetchUserState reads favorites (POST favorite/list) and watch progress (GET
// play/list), merges them by TMDB id, and reports which endpoints failed. No token → an
// empty result with an explanatory warning and a nil error: the media library keeps
// working through inotify, and `rk library sync` is not a hard dependency.
func (c *FeiniuClient) FetchUserState(ctx context.Context) (*FetchResult, error) {
	return c.fetchUserState(ctx, false, nil)
}

// When following is enabled the store has already consumed the full
// favorite snapshot. Only playback fields may enter the per-row write path.
func (c *FeiniuClient) fetchUserState(ctx context.Context, following bool, favoriteErr error) (*FetchResult, error) {
	result := &FetchResult{}
	if c == nil || !c.TokenConfigured() {
		result.Warnings = append(result.Warnings,
			"FNTV_TOKEN is not set, skipping favorites and watch progress sync. FNTV inotify still scans the library")
		return result, nil
	}

	if err := c.SigningError(); err != nil {
		return result, err
	}

	if _, err := c.Summary(ctx); err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("FNTV mediadb/sum probe failed, continuing progress and favorites sync: %v", err))
	} else {
		result.Reachable = true
	}

	var favorites []WatchRecord
	if !following {
		favorites, result.replaceFavorites, favoriteErr = c.fetchFavorites(ctx)
	}
	if favoriteErr == nil {
		result.FavoritesRead = true
		result.Reachable = true
	} else {
		result.Warnings = append(result.Warnings, fmt.Sprintf("cannot read FNTV favorites: %v", favoriteErr))
	}

	// play/list carries no TMDB id at all (only the Chinese show name), so the
	// records leave this client unresolved on purpose: SyncLibrary is the layer
	// that owns the registry and therefore the only one that can map a name.
	plays, playNotes, playErr := c.fetchPlays(ctx)
	if playErr == nil {
		result.PlaybackRead = true
		for i := range plays {
			plays[i].Favorited = nil
		}
		result.Reachable = true
		result.Notes = append(result.Notes, playNotes...)
	} else {
		result.Warnings = append(result.Warnings, fmt.Sprintf("cannot read FNTV playback history: %v", playErr))
	}

	if favoriteErr != nil && playErr != nil {
		return result, fmt.Errorf("feiniu: both user-state endpoints failed: %w",
			errors.Join(favoriteErr, playErr))
	}

	// Favorites are identified by trim_id, plays only by name; merging keys on
	// both so "favorited" and "watched to N" still land on one row.
	result.Records = mergeWatchRecords(favorites, plays)
	return result, nil
}

func (c *FeiniuClient) fetchFavorites(ctx context.Context) ([]WatchRecord, bool, error) {
	body, err := c.do(ctx, http.MethodPost, "/v/api/v1/favorite/list", []byte(`{}`))
	if err != nil {
		return nil, false, err
	}
	yes := true
	records, err := decodeWatchRecords(body, &yes)
	if err != nil {
		return nil, false, errors.New("invalid favorite/list response")
	}
	for i := range records {
		records[i].WatchedTo, records[i].LastSeen = nil, nil
	}
	return records, completeDisplayFavorites(body, records), nil
}

func (c *FeiniuClient) fetchPlays(ctx context.Context) ([]WatchRecord, []string, error) {
	body, err := c.do(ctx, http.MethodGet, "/v/api/v1/play/list", nil)
	if err != nil {
		return nil, nil, err
	}
	records, notes, err := decodeWatchRecordsShape(body, playRecordShape())
	if err != nil {
		return nil, notes, errors.New("invalid play/list response")
	}
	return records, notes, nil
}

// do performs one request and returns the response body.
func (c *FeiniuClient) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	target := c.baseURL + path
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("feiniu: invalid endpoint for %s %s", method, path)
	}
	req.Header.Set("User-Agent", "rk/1.0 (+reelkeeper)")
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}

	// The token goes to both places 飞牛 checks (appendix A): the
	// authorization header and the Trim-MC-token cookie.
	if c.token != "" {
		if err := c.SigningError(); err != nil {
			return nil, err
		}
		req.Header.Set("authorization", c.token)
		req.Header.Set("Cookie", "Trim-MC-token="+c.token)
		req.Header.Set("x-trim-client", "web")
		req.Header.Set("x-trim-client-version", "631")
		req.Header.Set("authx", feiniuAuthx(c.signing, method, path, body))
	}

	hc := *c.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("feiniu: %s %s request failed", method, path)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("feiniu: %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	const maxBody = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("feiniu: read %s %s failed", method, path)
	}
	if len(raw) > maxBody {
		return nil, errors.New("feiniu: response too large")
	}
	return raw, nil
}

// feiniuAuthx computes the header described in appendix A:
// md5(salt_path_nonce_timestamp_hash_apiKey).
func feiniuAuthx(signing fntv.SigningConfig, method, path string, body []byte) string {
	u, err := url.Parse(path)
	if err != nil {
		return ""
	}
	hashInput := ""
	if method == http.MethodGet {
		hashInput = canonicalQuery(u.RawQuery)
	} else {
		hashInput = string(body)
	}
	sum := md5.Sum([]byte(hashInput))
	hash := hex.EncodeToString(sum[:])

	nonce := randomNonce()
	timestamp := time.Now().UnixMilli()
	raw := strings.Join([]string{
		signing.Salt,
		u.Path,
		strconv.FormatInt(nonce, 10),
		strconv.FormatInt(timestamp, 10),
		hash,
		signing.APIKey,
	}, "_")
	sign := md5.Sum([]byte(raw))
	return fmt.Sprintf("nonce=%d&timestamp=%d&sign=%s",
		nonce, timestamp, hex.EncodeToString(sign[:]))
}

// canonicalQuery sorts the query by key and turns "+" into "%20" as the JS
// bundle does before hashing.
func canonicalQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var parts []string
	for _, key := range keys {
		items := values[key]
		sort.Strings(items)
		for _, item := range items {
			parts = append(parts, url.QueryEscape(key)+"="+url.QueryEscape(item))
		}
	}
	return strings.ReplaceAll(strings.Join(parts, "&"), "+", "%20")
}

func randomNonce() int64 {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return time.Now().UnixNano()%900000 + 100000
	}
	return 100000 + n.Int64()
}

// decodeWatchRecords accepts the envelopes 飞牛 uses (list / items / records / rows /
// data, nested or not) without guessing a single rigid shape; an empty payload is an
// empty result, not an error. It decodes favorite/list (title = the show, trim_id = the
// TMDB id); play/list uses a different layout, decoded via decodeWatchRecordsShape(playRecordShape()).
func decodeWatchRecords(body []byte, defaultFavorited *bool) ([]WatchRecord, error) {
	records, _, err := decodeWatchRecordsShape(body, favoriteRecordShape(defaultFavorited))
	return records, err
}

// recordShape is how one 飞牛 endpoint spells the shared field names; the two user-state
// endpoints reuse the same keys for different things, so a single field list cannot be right
// for both. favorite/list: title = the work name, episode_number = 0, trim_id = tt/tm + TMDB id.
// play/list: title = the episode name, tv_title = the show, trim_id = null. The shape also
// decides which name key wins and whether trim_id may be read as a TMDB id.
type recordShape struct {
	defaultFavorited *bool    // applied when the payload omits the flag
	nameKeys         []string // first non-empty value is the show name
	watchedKeys      []string // keys that carry watch progress; nil = none
	useTrimID        bool     // only favorite/list
	skipSeasonAbove  int      // > 0: records of later seasons are skipped with a note
	notes            *[]string
}

func favoriteRecordShape(defaultFavorited *bool) recordShape {
	return recordShape{
		defaultFavorited: defaultFavorited,
		nameKeys: []string{"name", "title", "tv_title", "name_zh", "item_name",
			"series_name", "seriesName", "parent_title"},
		// episode_number is 0 on favorite rows and must not be read as progress.
		watchedKeys: []string{"watched_to", "watchedTo", "watched_episode",
			"watchedEpisode", "episode", "ep"},
		useTrimID: true,
	}
}

func playRecordShape() recordShape {
	return recordShape{
		// The play row's "title" is the episode (逃出火场), the show is tv_title.
		nameKeys:        []string{"tv_title", "parent_title", "title", "name", "name_zh"},
		watchedKeys:     []string{"watched_to", "watchedTo", "episode_number", "episodeNumber", "episode", "ep"},
		useTrimID:       false, // play/list returns trim_id: null; never guess from imdb_id
		skipSeasonAbove: 1,
	}
}

func decodeWatchRecordsShape(body []byte, shape recordShape) ([]WatchRecord, []string, error) {
	var notes []string
	shape.notes = &notes

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, notes, nil
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil, notes, fmt.Errorf("expected a JSON object: %w", err)
	}
	if raw, ok := top["code"]; ok {
		code, valid := anyInt64(rawToAny(raw))
		if valid && code != 0 && code != 200 {
			message := ""
			if rawMsg, ok := top["msg"]; ok {
				if err := json.Unmarshal(rawMsg, &message); err != nil || message == "" {
					// msg is not a usable string (object / number / null / empty): keep the
					// raw text in the error, otherwise it is just "code %d: " and what 飞牛
					// said is lost. null unmarshals into a string without error — catch it
					// as empty.
					message = snippet(rawMsg)
				}
			}
			return nil, notes, fmt.Errorf("code %d: %s", code, message)
		}
	}

	var data json.RawMessage
	if raw, ok := top["data"]; ok {
		data = raw
	} else {
		data = trimmed
	}

	maps := extractRecordMaps(data, 0)
	records := make([]WatchRecord, 0, len(maps))
	for _, item := range maps {
		record, ok := recordFromMap(item, shape)
		if !ok {
			continue
		}
		if shape.skipSeasonAbove > 0 && record.Season > shape.skipSeasonAbove {
			notes = append(notes, fmt.Sprintf(
				"skipped playback %q (guid=%s, S%dE%d), only season 1 mapping is supported",
				record.Name, record.GUID, record.Season, derefInt(record.WatchedTo)))
			continue
		}
		records = append(records, record)
	}
	return records, notes, nil
}

// extractRecordMaps finds the array of record objects inside an arbitrary
// envelope. Depth is bounded so a hostile payload cannot recurse forever.
func extractRecordMaps(raw json.RawMessage, depth int) []map[string]any {
	if depth > 4 || len(raw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '[':
		var items []map[string]any
		if err := json.Unmarshal(trimmed, &items); err == nil {
			return items
		}
		var generic []any
		if err := json.Unmarshal(trimmed, &generic); err != nil {
			return nil
		}
		out := make([]map[string]any, 0, len(generic))
		for _, item := range generic {
			if mapped, ok := item.(map[string]any); ok {
				out = append(out, mapped)
			}
		}
		return out
	case '{':
		var object map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &object); err != nil {
			return nil
		}
		for _, key := range []string{"list", "items", "records", "rows", "data", "result", "results",
			"favorite_list", "play_list", "history"} {
			if next, ok := object[key]; ok {
				// Prefer a non-empty array: envelopes often carry both an empty
				// "list" and the real payload under another key.
				if found := extractRecordMaps(next, depth+1); len(found) > 0 {
					return found
				}
			}
		}
		// The object itself may be one record.
		var one map[string]any
		if err := json.Unmarshal(trimmed, &one); err == nil {
			if looksLikeRecord(one) {
				return []map[string]any{one}
			}
		}
		return nil
	default:
		return nil
	}
}

func looksLikeRecord(record map[string]any) bool {
	for _, key := range []string{"tmdb_id", "tmdbId", "tmdbid", "watched_to", "watchedTo",
		"favorited", "favorite", "is_favorite", "last_seen", "lastSeen", "trim_id",
		"tv_title", "guid", "episode_number"} {
		if _, ok := record[key]; ok {
			return true
		}
	}
	return false
}

func recordFromMap(record map[string]any, shape recordShape) (WatchRecord, bool) {
	out := WatchRecord{GUID: firstString(record, "guid")}
	out.TMDBID = firstInt(record,
		"tmdb_id", "tmdbId", "tmdbid", "tmdbID", "tmdb")
	if out.TMDBID == 0 {
		for _, key := range []string{"tmdb", "media", "item"} {
			if nested, ok := record[key].(map[string]any); ok {
				out.TMDBID = firstInt(nested, "tmdb_id", "tmdbId", "tmdbid", "id")
				if out.TMDBID != 0 {
					break
				}
			}
		}
	}

	out.Name = firstString(record, shape.nameKeys...)
	out.Year = int(firstInt(record, "year", "release_year", "releaseYear"))
	out.Season = int(firstInt(record, "season_number", "seasonNumber", "season"))

	if shape.useTrimID {
		// The similarly formatted imdb_id is not a TMDB identifier.
		rawTrim := strings.TrimSpace(stringValue(record["trim_id"]))
		switch media := strings.ToLower(firstString(record, "type")); media {
		case "movie", "tv":
			out.favoriteMedia = media
		}
		if parsed, media, ok := parseTrimID(rawTrim); ok {
			if out.TMDBID != 0 && out.TMDBID != parsed || out.favoriteMedia != "" && out.favoriteMedia != media {
				return WatchRecord{}, false
			}
			out.TMDBID, out.favoriteMedia = parsed, media
		} else if out.TMDBID == 0 && rawTrim != "" && shape.notes != nil {
			*shape.notes = append(*shape.notes, fmt.Sprintf(
				"favorite %q (guid=%s) has invalid trim_id=%q (expected tt or tm and digits), treating TMDB ID as missing",
				out.Name, out.GUID, rawTrim))
		}
	}

	if favorited, ok := firstBool(record, "favorited", "is_favorite", "isFavorite", "favorite", "fav"); ok {
		out.Favorited = boolPtr(favorited)
	} else if shape.defaultFavorited != nil {
		out.Favorited = boolPtr(*shape.defaultFavorited)
	}

	if len(shape.watchedKeys) > 0 {
		if watched, ok := firstEpisodes(record, shape.watchedKeys...); ok {
			out.WatchedTo = intPtr(watched)
		}
	}

	if last := firstInt(record, "last_seen", "lastSeen", "updated_at", "updatedAt",
		"played_at", "playedAt", "watch_at", "watched_ts", "watchedTs", "time"); last > 0 {
		if last > 1_000_000_000_000 { // milliseconds → seconds
			last /= 1000
		}
		out.LastSeen = int64Ptr(last)
	}

	if out.TMDBID == 0 && out.Name == "" && out.Favorited == nil &&
		out.WatchedTo == nil && out.LastSeen == nil {
		return WatchRecord{}, false
	}
	return out, true
}

func parseTrimID(raw string) (int64, string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= 2 {
		return 0, "", false
	}
	var media string
	switch strings.ToLower(trimmed[:2]) {
	case "tt":
		media = "tv"
	case "tm":
		media = "movie"
	default:
		return 0, "", false
	}
	id, err := strconv.ParseUint(trimmed[2:], 10, 63)
	if err != nil || id == 0 {
		return 0, "", false
	}
	return int64(id), media, true
}

// mergeWatchRecords unions records by TMDB id, or by normalized name when the
// endpoint did not provide one (play/list never does). A non-empty field wins
// over an empty one, so the favorites endpoint cannot erase play progress, and
// progress keeps the furthest episode seen.
func mergeWatchRecords(groups ...[]WatchRecord) []WatchRecord {
	index := make(map[string]int)
	var out []WatchRecord
	for _, group := range groups {
		for _, record := range group {
			key := watchRecordKey(record)
			if key == "" {
				continue
			}
			position, exists := index[key]
			if !exists {
				index[key] = len(out)
				out = append(out, record)
				continue
			}
			merged := out[position]
			if record.TMDBID > 0 && merged.TMDBID == 0 {
				merged.TMDBID = record.TMDBID
			}
			if record.Favorited != nil {
				merged.Favorited = record.Favorited
			}
			if record.WatchedTo != nil && (merged.WatchedTo == nil || *record.WatchedTo > *merged.WatchedTo) {
				merged.WatchedTo = record.WatchedTo
			}
			if record.LastSeen != nil && (merged.LastSeen == nil || *record.LastSeen > *merged.LastSeen) {
				merged.LastSeen = record.LastSeen
			}
			if merged.Name == "" {
				merged.Name = record.Name
			}
			if merged.GUID == "" {
				merged.GUID = record.GUID
			}
			if merged.Year == 0 {
				merged.Year = record.Year
			}
			if merged.Season == 0 {
				merged.Season = record.Season
			}
			out[position] = merged
		}
	}
	return out
}

// watchRecordKey is the merge identity: the TMDB id when one endpoint gave it,
// otherwise the normalized show name (play/list has no id at all).
func watchRecordKey(record WatchRecord) string {
	if record.TMDBID > 0 {
		// TMDB movie and TV numbers overlap. Keep movie favorites separate
		// until the registry resolves the media type for this number.
		if record.favoriteMedia == "movie" {
			return "movie:" + strconv.FormatInt(record.TMDBID, 10)
		}
		return "id:" + strconv.FormatInt(record.TMDBID, 10)
	}
	if name := match.Normalize(record.Name); name != "" {
		return "name:" + name
	}
	if guid := strings.TrimSpace(record.GUID); guid != "" {
		return "guid:" + guid
	}
	return ""
}

func rawToAny(raw json.RawMessage) any {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

func firstInt(record map[string]any, keys ...string) int64 {
	for _, key := range keys {
		if value, ok := record[key]; ok {
			if parsed, valid := anyInt64(value); valid {
				return parsed
			}
		}
	}
	return 0
}

// firstEpisodes is firstInt plus a nested {"number": 3} shape, which some
// 飞牛 payloads use for the current episode.
func firstEpisodes(record map[string]any, keys ...string) (int, bool) {
	for _, key := range keys {
		value, ok := record[key]
		if !ok {
			continue
		}
		if nested, isMap := value.(map[string]any); isMap {
			if parsed := firstInt(nested, "number", "episode", "ep", "index"); parsed > 0 {
				return int(parsed), true
			}
			continue
		}
		if parsed, valid := anyInt64(value); valid {
			return int(parsed), true
		}
	}
	return 0, false
}

func firstString(record map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := record[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// stringValue renders one raw JSON value as text. JSON null (trim_id: null) and
// absent both come out empty, which is what "this endpoint said nothing" means.
func stringValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		return ""
	}
}

// derefInt is the report-friendly form of an optional episode number.
func derefInt(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func firstBool(record map[string]any, keys ...string) (bool, bool) {
	for _, key := range keys {
		value, ok := record[key]
		if !ok {
			continue
		}
		if parsed, valid := anyBool(value); valid {
			return parsed, true
		}
	}
	return false, false
}

func anyInt64(value any) (int64, bool) {
	switch typed := value.(type) {
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) || typed != math.Trunc(typed) {
			return 0, false
		}
		return int64(typed), true
	case float32:
		return anyInt64(float64(typed))
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	case json.Number:
		parsed, err := typed.Int64()
		return parsed, err == nil
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, false
		}
		if parsed, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return parsed, true
		}
		if parsed, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return anyInt64(parsed)
		}
	}
	return 0, false
}

func anyBool(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case float64:
		return typed != 0, true
	case int:
		return typed != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off", "":
			return false, true
		}
	}
	return false, false
}

func snippet(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > 200 {
		text = text[:200] + "…"
	}
	return text
}
