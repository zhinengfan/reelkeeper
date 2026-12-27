package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

const (
	FavoriteDisabled     = "favorite_disabled"
	FavoriteBaseline     = "favorite_baseline_pending"
	FavoriteSyncRequired = "favorite_sync_required"
)

var (
	ErrFavoriteIdentity    = errors.New("favorite_identity_unverified")
	ErrFavoriteIncomplete  = errors.New("favorite_incomplete")
	ErrFavoriteUnconfirmed = errors.New("favorite_removal_unconfirmed")
	ErrFavoriteUnavailable = errors.New("favorite_unavailable")
)

// A service shares one Store between sync and dispatch. Reopening the registry
// preserves the baseline but cannot inherit proof of a live login.
type favoriteSession struct {
	mu    sync.Mutex
	proof atomic.Pointer[favoriteProof]
}

type favoriteProof struct {
	version registry.FavoriteVersion
	since   int64
}

type FavoriteReader func(context.Context) (registry.FavoriteSnapshot, error)

type FavoriteResult struct {
	Version        registry.FavoriteVersion `json:"version"`
	Reason         string                   `json:"reason,omitempty"`
	Count          int                      `json:"count"`
	Pending        int                      `json:"pending"`
	Created        int                      `json:"created"`
	Ended          int                      `json:"ended"`
	ChangedTitles  []int64                  `json:"changed_titles,omitempty"`
	membersChanged bool
}

type FavoritePlan struct {
	TMDBID  int64 `json:"tmdb_id"`
	Seasons []int `json:"seasons"`
}

type FavoritePreview struct {
	Version      registry.FavoriteVersion  `json:"version"`
	Account      registry.FavoriteAccount  `json:"account"`
	Policy       registry.FavoritePolicy   `json:"policy"`
	Members      []registry.FavoriteMember `json:"members"`
	Plans        []FavoritePlan            `json:"plans"`
	UpdatedPlans []FavoritePlan            `json:"updated_plans,omitempty"`
}

func validateFavoriteEnrollment(e registry.FavoriteEnrollment) error {
	if !e.Account.Valid() {
		return ErrFavoriteIdentity
	}
	p := e.Policy
	if len(p.Seasons) == 0 || len(p.Kinds) == 0 {
		return errors.New("favorite follow requires seasons and download kinds")
	}
	for i, n := range p.Seasons {
		if n <= 0 || slices.Contains(p.Seasons[:i], n) {
			return errors.New("favorite seasons must be distinct positive numbers")
		}
	}
	for i, k := range p.Kinds {
		if (k != rules.SourceKindBT && k != rules.SourceKindPan) || slices.Contains(p.Kinds[:i], k) {
			return errors.New("favorite kinds must be distinct download channels")
		}
	}
	if p.TargetQuality != "" {
		if _, ok := rules.QualityRank(p.TargetQuality); !ok {
			return errors.New("unknown favorite target quality")
		}
	}
	if ok, known := rules.MeetsQualityFloor(p.TargetQuality, p.MinQuality); !known || !ok {
		return errors.New("invalid favorite minimum quality")
	}
	return nil
}

func currentFavorite(ctx context.Context, q queryer) (registry.FavoriteSync, error) {
	var state registry.FavoriteSync
	var policy string
	err := q.QueryRowContext(ctx, `
SELECT generation, server_id, subject_id, policy, revision, completed, reason, last_attempt, last_success
FROM favorite_sync WHERE closed_at IS NULL`).Scan(&state.Generation, &state.ServerID, &state.SubjectID, &policy, &state.Revision, &state.Completed, &state.Reason, &state.LastAttempt, &state.LastSuccess)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.FavoriteSync{Reason: FavoriteDisabled}, nil
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal([]byte(policy), &state.Policy)
	return state, err
}

func (s *Store) FavoriteStatus(ctx context.Context) (registry.FavoriteSync, error) {
	current, err := hasFavoriteSchema(ctx, s.db)
	if err != nil || !current {
		return registry.FavoriteSync{Reason: FavoriteDisabled}, err
	}
	state, err := currentFavorite(ctx, s.db)
	if err == nil && state.Reason == "" {
		state.TrustedSince = s.favorites.trustedSince(state)
		if state.TrustedSince == 0 {
			state.Reason = FavoriteSyncRequired
		}
	}
	return state, err
}

func (f *favoriteSession) trustedSince(state registry.FavoriteSync) int64 {
	v := f.proof.Load()
	if v != nil && state.Reason == "" && state.Completed > 0 && state.Completed == state.Revision && v.version == state.Version() {
		return v.since
	}
	return 0
}

// EnableFavoriteFollow is an explicit owner action. Retrying the same
// enrollment cannot turn existing favorites into new ones.
func (s *Store) EnableFavoriteFollow(ctx context.Context, e registry.FavoriteEnrollment) (registry.FavoriteVersion, error) {
	if err := validateFavoriteEnrollment(e); err != nil {
		return registry.FavoriteVersion{}, err
	}
	e.Policy.Seasons = slices.Clone(e.Policy.Seasons)
	slices.Sort(e.Policy.Seasons)
	policy, err := json.Marshal(e.Policy)
	if err != nil {
		return registry.FavoriteVersion{}, err
	}
	var version registry.FavoriteVersion
	err = s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		old, err := currentFavorite(ctx, tx)
		if err != nil {
			return err
		}
		if old.Generation != 0 {
			same := old.ServerID == e.Account.ServerID && old.SubjectID == e.Account.SubjectID
			if same && old.Policy.SameScope(e.Policy) {
				version = old.Version()
				if old.Policy.TargetQuality == e.Policy.TargetQuality {
					return nil
				}
				if _, err := tx.ExecContext(ctx, `UPDATE favorite_sync SET policy=? WHERE generation=?`, string(policy), old.Generation); err != nil {
					return err
				}
				// Job snapshots and their grant revisions remain valid. Only future
				// jobs pick up this preference, including new episodes of existing plans.
				_, err = tx.ExecContext(ctx, `UPDATE local_save_intent SET target_quality=?,updated_at=unixepoch()
WHERE favorite_generation=? AND mode='follow_favorite' AND state IN ('active','paused')`, e.Policy.TargetQuality, old.Generation)
				return err
			}
			reason := "favorite_policy_changed"
			if !same {
				reason = "favorite_account_changed"
			}
			if err := closeFavorite(ctx, tx, old.Generation, reason); err != nil {
				return err
			}
		}
		// Disabling A before enabling B is also an account switch. Preserve
		// watch progress, but never present A's membership as B's.
		if _, err := tx.ExecContext(ctx, `UPDATE user_state SET favorited=NULL
WHERE favorited IS NOT NULL AND EXISTS (
  SELECT 1 FROM (SELECT server_id,subject_id FROM favorite_sync ORDER BY generation DESC LIMIT 1)
  WHERE server_id<>? OR subject_id<>?)`, e.Account.ServerID, e.Account.SubjectID); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO favorite_sync(server_id,subject_id,policy,reason)
VALUES(?,?,?,?) RETURNING generation`, e.Account.ServerID, e.Account.SubjectID, string(policy), FavoriteBaseline).Scan(&version.Generation)
	})
	return version, err
}

func (s *Store) DisableFavoriteFollow(ctx context.Context, generation int64) error {
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		cur, err := currentFavorite(ctx, tx)
		if err != nil || cur.Generation == 0 {
			return err
		}
		if cur.Generation != generation {
			return ErrVersionConflict
		}
		return closeFavorite(ctx, tx, generation, FavoriteDisabled)
	})
}

func closeFavorite(ctx context.Context, tx *sql.Tx, generation int64, reason string) error {
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE favorite_sync SET closed_at=?,reason=? WHERE generation=?`, now, reason, generation); err != nil {
		return err
	}
	// Retain only the last closed baseline. Older enrollments still identify
	// the policy and source of historical intents, without archiving every list.
	if _, err := tx.ExecContext(ctx, "DELETE FROM favorite_member WHERE generation < ?", generation); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE local_save_intent SET state='canceled',revision=revision+1,updated_at=?,canceled_at=?,end_reason=?
WHERE favorite_generation=? AND mode='follow_favorite' AND state='active'`, now, now, reason, generation)
	return err
}

func markManual(ctx context.Context, tx *sql.Tx, id int64, media string, generation *int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE favorite_member SET disposition='manual',reason='manual_decision'
WHERE matched_id=? AND media_type=? AND generation=(SELECT generation FROM favorite_sync
WHERE closed_at IS NULL AND (?3 IS NULL OR generation=?3))`, id, media, generation)
	return err
}

func retireFollowForManual(ctx context.Context, tx *sql.Tx, id int64, media string, now int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE local_save_intent
SET state='canceled',revision=revision+1,updated_at=?,canceled_at=?,end_reason='manual_takeover'
WHERE tmdb_id=? AND media_type=? AND scope='title' AND mode='follow_favorite' AND state IN ('active','paused')`, now, now, id, media); err != nil {
		return err
	}
	return markManual(ctx, tx, id, media, nil)
}

// ReconcileFavorites reserves a revision before reading the service. A late
// response from another handle or a previous enrollment loses the final CAS.
func (s *Store) ReconcileFavorites(ctx context.Context, read FavoriteReader) (FavoriteResult, error) {
	return s.syncFavorites(ctx, read, nil)
}

func (s *Store) ConfirmFavoriteTakeover(ctx context.Context, preview FavoritePreview, read FavoriteReader) (FavoriteResult, error) {
	return s.syncFavorites(ctx, read, &favoriteChange{version: preview.Version, preview: &preview})
}

// MatchFavorite binds an unresolved entry to an already registered title.
// The new read must still contain this exact member in this enrollment.
func (s *Store) MatchFavorite(ctx context.Context, version registry.FavoriteVersion, entryID string, tmdbID int64, read FavoriteReader) (FavoriteResult, error) {
	if entryID == "" || tmdbID <= 0 {
		return FavoriteResult{}, ErrInvalidTransition
	}
	return s.syncFavorites(ctx, read, &favoriteChange{version: version, entryID: entryID, tmdbID: tmdbID})
}

type favoriteChange struct {
	version registry.FavoriteVersion
	preview *FavoritePreview
	entryID string
	tmdbID  int64
}

func (s *Store) syncFavorites(ctx context.Context, read FavoriteReader, change *favoriteChange) (FavoriteResult, error) {
	s.favorites.mu.Lock()
	defer s.favorites.mu.Unlock()
	state, err := s.FavoriteStatus(ctx)
	if err != nil {
		return FavoriteResult{}, err
	}
	if change != nil && (state.Version() != change.version || state.Completed == 0 || state.Completed != state.Revision) {
		return FavoriteResult{}, ErrVersionConflict
	}
	if state.Generation == 0 {
		return FavoriteResult{Reason: FavoriteDisabled}, nil
	}
	result := FavoriteResult{Version: state.Version()}
	err = s.db.QueryRowContext(ctx, `UPDATE favorite_sync SET revision=revision+1, reason='favorite_syncing', last_attempt=?
WHERE generation=? AND revision=? AND closed_at IS NULL RETURNING revision`,
		time.Now().Unix(), state.Generation, state.Revision).Scan(&result.Version.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrVersionConflict
	}
	if err != nil {
		return result, err
	}

	entries, err := readFavoriteSnapshot(ctx, state, read)
	if err == nil {
		var old []registry.FavoriteMember
		old, err = favoriteMembers(ctx, s.db, state.Generation)
		if err == nil {
			err = confirmFavoriteDiff(ctx, state, old, entries, read)
		}
	}
	var conflict bool
	if err == nil {
		err = s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			current, err := currentFavorite(ctx, tx)
			if err != nil {
				return err
			}
			if current.Version() != result.Version {
				return ErrVersionConflict
			}
			conflict, err = applyFavorites(ctx, tx, current, entries, change, &result)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE favorite_sync SET completed=revision,reason='',last_success=? WHERE generation=?`, time.Now().Unix(), current.Generation)
			return err
		})
	}
	if err != nil {
		// Never persist an endpoint error, response body, URL or credential.
		result = FavoriteResult{Version: result.Version, Reason: favoriteFailure(err).Error()}
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		row, recordErr := s.db.ExecContext(recordCtx, `UPDATE favorite_sync SET reason=?
WHERE generation=? AND revision=? AND closed_at IS NULL`, result.Reason, result.Version.Generation, result.Version.Revision)
		if recordErr != nil {
			return result, errors.Join(err, recordErr)
		}
		n, recordErr := row.RowsAffected()
		if recordErr != nil {
			return result, recordErr
		}
		if n == 0 {
			return result, ErrVersionConflict
		}
		return result, err
	}
	since := state.TrustedSince
	if since == 0 || result.membersChanged || len(result.ChangedTitles) > 0 {
		since = result.Version.Revision
	}
	s.favorites.proof.Store(&favoriteProof{version: result.Version, since: since})
	if conflict {
		return result, ErrVersionConflict
	}
	return result, nil
}

// Only a failed snapshot leaves independent manual work available. A joined
// error may also mean that recording the failure in the registry failed.
func IsFavoriteReadError(err error) bool {
	switch err {
	case ErrFavoriteUnavailable, ErrFavoriteIdentity, ErrFavoriteUnconfirmed, ErrFavoriteIncomplete:
		return true
	}
	return false
}

func favoriteFailure(err error) error {
	for _, reason := range []error{ErrFavoriteIdentity, ErrFavoriteIncomplete, ErrFavoriteUnconfirmed} {
		if errors.Is(err, reason) {
			return reason
		}
	}
	return ErrFavoriteUnavailable
}

func readFavoriteSnapshot(ctx context.Context, state registry.FavoriteSync, read FavoriteReader) ([]registry.FavoriteEntry, error) {
	if read == nil {
		return nil, ErrFavoriteUnavailable
	}
	snap, err := read(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, favoriteFailure(err)
	}
	if !snap.Account.Valid() || snap.Account.ServerID != state.ServerID || snap.Account.SubjectID != state.SubjectID {
		return nil, ErrFavoriteIdentity
	}
	if !snap.Complete || snap.Total != len(snap.Entries) {
		return nil, ErrFavoriteIncomplete
	}
	entries := slices.Clone(snap.Entries)
	slices.SortFunc(entries, func(a, b registry.FavoriteEntry) int { return strings.Compare(a.EntryID, b.EntryID) })
	for i, e := range entries {
		if e.EntryID == "" || len(e.EntryID) > 256 || strings.TrimSpace(e.EntryID) != e.EntryID || e.TMDBID < 0 ||
			(i > 0 && entries[i-1].EntryID == e.EntryID) {
			return nil, ErrFavoriteIncomplete
		}
	}
	return entries, nil
}

func confirmFavoriteDiff(ctx context.Context, state registry.FavoriteSync, old []registry.FavoriteMember, entries []registry.FavoriteEntry, read FavoriteReader) error {
	byID := make(map[string]registry.FavoriteEntry, len(entries))
	for _, e := range entries {
		byID[e.EntryID] = e
	}
	removed := 0
	for _, m := range old {
		e, ok := byID[m.EntryID]
		if !ok {
			removed++
			continue
		}
		if (m.MediaType != "" && m.MediaType != e.MediaType) || (m.TMDBID != 0 && m.TMDBID != e.TMDBID) || (m.MatchedID != 0 && e.TMDBID != 0 && e.TMDBID != m.MatchedID) {
			return ErrFavoriteIncomplete
		}
	}
	// Confirm an empty list or the loss of at least half of the old IDs.
	// Counting IDs catches a replacement list with the same total.
	if len(entries) == 0 || (removed > 0 && 2*removed >= len(old)) {
		second, err := readFavoriteSnapshot(ctx, state, read)
		if err != nil {
			return err
		}
		if !slices.Equal(entries, second) {
			return ErrFavoriteUnconfirmed
		}
	}
	return nil
}
