package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/match"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// SyncResult is the observable outcome of `rk library sync`.
type SyncResult struct {
	UserStateFeeds
	OK              bool                  `json:"ok"`
	TokenConfigured bool                  `json:"token_configured"`
	FeiniuReachable bool                  `json:"feiniu_reachable"`
	Records         int                   `json:"records"`
	UserStates      int                   `json:"user_states"`
	Watching        int                   `json:"watching"`
	Skipped         int                   `json:"skipped"`
	Warnings        []string              `json:"warnings,omitempty"`
	Favorites       *store.FavoriteResult `json:"favorites,omitempty"`
	// Notes are informational: a record resolved by scoring instead of a literal
	// name, a season that was skipped, a favorite whose id is not in the registry.
	Notes []string `json:"notes,omitempty"`
}

// SyncLibrary pulls 飞牛 favorites and watch progress, writes user_state, and advances titles
// that just started being watched from Available to Watching. Without FNTV_TOKEN it returns a
// successful result with an explanatory warning and suspends any active follow enrollment.
// A playback record whose title is unknown, or in a state without a
// legal edge to Watching, is skipped with a warning; its user_state row is still written
// (useful for routing and pruning regardless).
func SyncLibrary(ctx context.Context, engine *Engine, client *FeiniuClient) (*SyncResult, error) {
	result := &SyncResult{}
	if client == nil {
		client = NewFeiniuClient(FeiniuConfig{})
	}

	var favoriteErr error
	if engine != nil {
		if st, ok := engine.store.(interface {
			ReconcileFavorites(context.Context, store.FavoriteReader) (store.FavoriteResult, error)
		}); ok {
			sync, err := st.ReconcileFavorites(ctx, client.FetchFavoriteSnapshot)
			if err != nil && !store.IsFavoriteReadError(err) {
				return result, err
			}
			if sync.Reason != store.FavoriteDisabled {
				result.Favorites = &sync
				favoriteErr = err
			}
		}
	}
	fetched, err := client.fetchUserState(ctx, result.Favorites != nil, favoriteErr)
	if fetched != nil {
		result.TokenConfigured = client.TokenConfigured()
		result.FeiniuReachable = fetched.Reachable
		result.UserStateFeeds = fetched.UserStateFeeds
		result.Warnings = append(result.Warnings, fetched.Warnings...)
		result.Notes = append(result.Notes, fetched.Notes...)
	}
	if err != nil {
		return result, err
	}
	if !result.TokenConfigured {
		// Graceful degradation: nothing to write, nothing to fail.
		result.OK = true
		return result, nil
	}
	if engine == nil || engine.store == nil {
		return result, ErrNoStore
	}
	if engine.userStates == nil {
		return result, ErrNoUserState
	}

	// play/list has no TMDB id at all, only the Chinese show
	// name, so the registry resolves it here. Unresolved records stay TMDBID 0
	// and are reported by name + guid instead of vanishing into a "records=0".
	records := resolveWatchRecords(ctx, engine, fetched.Records, result)
	records = mergeWatchRecords(records)
	result.Records = len(records)

	// Missing = records that even the name lookup could not place. They are
	// counted and reported instead of being written with tmdb_id 0.
	missing := 0
	states := make([]registry.UserState, 0, len(records))
	type watchUpdate struct {
		title    *registry.Title
		progress int
	}
	var watching []watchUpdate
	for _, record := range records {
		if record.TMDBID <= 0 {
			missing++
			continue
		}
		title, err := engine.store.GetTitle(ctx, record.TMDBID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			result.Skipped++
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("FNTV tmdb_id=%d (%s) absent from registry, updated user_state only",
					record.TMDBID, recordLabel(record)))
		case err != nil:
			return result, fmt.Errorf("library sync: read title %d: %w", record.TMDBID, err)
		case record.favoriteMedia != "" && title.MediaType != record.favoriteMedia:
			// A play may have resolved to this id independently of the favorite.
			record.Favorited = nil
			if record.WatchedTo == nil && record.LastSeen == nil {
				result.Skipped++
				continue
			}
		}
		if title != nil && record.WatchedTo != nil && *record.WatchedTo > 0 {
			watching = append(watching, watchUpdate{title, *record.WatchedTo})
		}
		states = append(states, registry.UserState{
			TMDBID:    record.TMDBID,
			Favorited: record.Favorited,
			WatchedTo: record.WatchedTo,
			LastSeen:  record.LastSeen,
		})
	}
	if missing > 0 {
		result.Skipped += missing
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("skipped %d FNTV records without tmdb_id (missing favorite trim_id or unmatched playback title)", missing))
	}
	if err := engine.userStates.SyncUserStates(ctx, states, fetched.replaceFavorites); err != nil {
		return result, fmt.Errorf("library sync: write user_state: %w", err)
	}
	result.UserStates = len(states)

	for _, update := range watching {
		title := update.title
		switch title.State {
		case registry.StateAvailable:
			// A progress sync may advance viewing state, never run a save planner.
			step := engine.transition(ctx, title, registry.StateWatching, ActionWatch, fmt.Sprintf("watched_to=%d", update.progress))
			engine.logStep(ctx, step)
			if step.Action == ActionBlocked {
				result.Skipped++
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("title %d has progress but cannot advance from Available to Watching: %v", title.TMDBID, step.Err))
				continue
			}
			if step.To == registry.StateWatching {
				result.Watching++
			}
		case registry.StateWatching:
			// Already there; no transition and no event needed.
		case registry.StateFinished, registry.StateDropped, registry.StateStale, registry.StatePruned:
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("title %d already in %s, saved progress in user_state only", title.TMDBID, title.State))
		default:
			result.Skipped++
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("title %d cannot transition directly from %s to Watching, saved progress in user_state only",
					title.TMDBID, title.State))
		}
	}

	result.OK = true
	return result, nil
}

// UserStateCounts is the whole-table view of the synced user_state rows.
type UserStateCounts struct {
	// Rows is how many titles 飞牛 has ever told us about.
	Rows int
	// Favorited is how many of them are favorited right now.
	Favorited int
	// Watching is how many carry watch progress (watched_to > 0).
	Watching int
}

// CountUserStates sums the user_state table in one query; `rk serve` prints the result next
// to each round's sync ("本轮同步：records=N favorited=M watching=K"). SyncResult counts what
// one sync wrote; the operator also wants the totals the routing rules will see. A title 飞牛
// reported but the registry does not know still has a row, so the count is over user_state,
// not over title — no per-title loop, no window where a half-written registry looks like
// "no favorites".
func CountUserStates(ctx context.Context, engine *Engine) (UserStateCounts, error) {
	if engine == nil || engine.store == nil {
		return UserStateCounts{}, ErrNoStore
	}
	store, ok := engine.userStates.(*RegistryStore)
	if !ok || store == nil || store.db == nil {
		return UserStateCounts{}, ErrNoUserState
	}
	var counts UserStateCounts
	err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(SUM(CASE WHEN favorited = 1 THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN watched_to IS NOT NULL AND watched_to > 0 THEN 1 ELSE 0 END), 0)
FROM user_state`).Scan(&counts.Rows, &counts.Favorited, &counts.Watching)
	if err != nil {
		return UserStateCounts{}, fmt.Errorf("library sync: count user_state: %w", err)
	}
	return counts, nil
}

// libraryStates is every lifecycle state. The name index has to see all of
// them: a show that already Finished still carries watch history in 飞牛, and
// leaving its state out would make the next play record "unmatched".
var libraryStates = []registry.State{
	registry.StateDiscovered,
	registry.StateMatched,
	registry.StateSourced,
	registry.StateMaterialized,
	registry.StateAvailable,
	registry.StateWatching,
	registry.StateFinished,
	registry.StateDropped,
	registry.StateStale,
	registry.StatePruned,
	registry.StateFailed,
}

// libraryTitleIndex is a snapshot of the registry used to turn a 飞牛 play record's
// Chinese show name into a TMDB id. byName is the literal mapping (match.Normalize of
// name_zh/name_en → TMDB id); candidates feeds the same names to internal/match's scorer
// when no literal match exists. Both reuse internal/match; no matching rule is
// re-implemented here.
type libraryTitleIndex struct {
	byName     map[string][]int64
	candidates []tmdb.Result
}

func loadLibraryTitleIndex(ctx context.Context, engine *Engine) (*libraryTitleIndex, error) {
	index := &libraryTitleIndex{byName: make(map[string][]int64)}
	for _, state := range libraryStates {
		titles, err := engine.store.ListTitlesByState(ctx, state, 0)
		if err != nil {
			return nil, fmt.Errorf("list %s titles: %w", state, err)
		}
		for _, title := range titles {
			index.add(title)
		}
	}
	return index, nil
}

func (idx *libraryTitleIndex) add(title registry.Title) {
	nameZH := optionalString(title.NameZH)
	nameEN := optionalString(title.NameEN)

	seen := make(map[string]bool, 2)
	for _, name := range []string{nameZH, nameEN} {
		key := match.Normalize(name)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		idx.byName[key] = append(idx.byName[key], title.TMDBID)
	}

	candidate := tmdb.Result{
		ID:           title.TMDBID,
		Name:         nameZH,
		OriginalName: nameEN,
	}
	if title.Year != nil {
		candidate.Year = *title.Year
	}
	if origin := optionalString(title.Origin); origin != "" {
		candidate.Origin = []string{origin}
	}
	idx.candidates = append(idx.candidates, candidate)
}

// lookup resolves one show name. The reason string is for the operator:
// "name_exact", "score=0.92(name_exact+keyword_hit)" or "ambiguous:1,2".
func (idx *libraryTitleIndex) lookup(ctx context.Context, engine *Engine, name string) (int64, string) {
	key := match.Normalize(name)
	if key == "" {
		return 0, ""
	}
	switch ids := idx.byName[key]; len(ids) {
	case 1:
		return ids[0], "name_exact"
	case 0:
		// §4.2.3: fall back to internal/match's score so a name that differs
		// only in punctuation/season suffix can still clear auto_accept_score.
		candidate, ok := match.Match(ctx, name, 0, idx.candidates, engine.rules)
		if !ok || candidate == nil || candidate.Result.ID <= 0 {
			return 0, ""
		}
		return candidate.Result.ID, fmt.Sprintf("score=%.2f(%s)", candidate.Score, candidate.Reason)
	default:
		parts := make([]string, 0, len(ids))
		for _, id := range ids {
			parts = append(parts, strconv.FormatInt(id, 10))
		}
		return 0, "ambiguous:" + strings.Join(parts, ",")
	}
}

// resolveWatchRecords fills TMDBID for records 飞牛 could not identify (every
// play/list record) and reports what it could not resolve. Unmatched records
// become warnings carrying the show name and guid — a sync that matched nothing
// must say which shows it could not place, not just print records=0.
func resolveWatchRecords(ctx context.Context, engine *Engine, records []WatchRecord, result *SyncResult) []WatchRecord {
	needsLookup := false
	for _, record := range records {
		if record.TMDBID <= 0 {
			needsLookup = true
			break
		}
	}
	if !needsLookup {
		// Everything already has an id (favorite/list via trim_id): the registry
		// snapshot would be pure overhead, and a failure to list it must not
		// produce a warning about a lookup that never happened.
		return records
	}

	index, err := loadLibraryTitleIndex(ctx, engine)
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("cannot read registry titles for FNTV Chinese name matching: %v", err))
		return records
	}

	for i := range records {
		record := &records[i]
		if record.TMDBID > 0 {
			continue // favorite/list: trim_id already gave the exact id.
		}
		name := strings.TrimSpace(record.Name)
		if name == "" {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"skipped FNTV playback guid=%s, missing tv_title and parent_title",
				record.GUID))
			continue
		}

		id, reason := index.lookup(ctx, engine, name)
		switch {
		case id > 0:
			record.TMDBID = id
			result.Notes = append(result.Notes, fmt.Sprintf(
				"matched playback %q (guid=%s) by %s to tmdb_id=%d", name, record.GUID, reason, id))
		case strings.HasPrefix(reason, "ambiguous:"):
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"skipped ambiguous playback tv_title=%q (guid=%s), multiple registry matches (tmdb=%s)",
				name, record.GUID, strings.TrimPrefix(reason, "ambiguous:")))
		default:
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"skipped playback tv_title=%q (guid=%s), no matching name_zh or score meeting auto_accept_score",
				name, record.GUID))
		}
	}
	return records
}

// recordLabel renders the human part of a warning: the show name when 飞牛 sent
// one, otherwise the guid.
func recordLabel(record WatchRecord) string {
	if name := strings.TrimSpace(record.Name); name != "" {
		return name
	}
	if guid := strings.TrimSpace(record.GUID); guid != "" {
		return "guid=" + guid
	}
	return "unnamed"
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}
