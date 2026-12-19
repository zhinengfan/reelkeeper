package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// fetchWithdrawalGuard is the resolved marker set for one manual fetch.
type fetchWithdrawalGuard struct {
	known       bool
	titleMarked bool
	episodes    map[int]map[int]struct{}
	warnings    []string
}

// loadFetchWithdrawalGuard resolves the manual fetch identity and reads the
// markers. It never fails the fetch because the registry is absent or old: the
// returned warnings explain what could not be checked.
func loadFetchWithdrawalGuard(ctx context.Context, global *globalOptions, opts *episodeFetchOptions) *fetchWithdrawalGuard {
	guard := &fetchWithdrawalGuard{episodes: make(map[int]map[int]struct{})}
	if opts == nil {
		return guard
	}
	dbPath := filepath.Join(resolveDataDir(global), "registry.db")
	if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
		// No registry: no markers can exist yet, so the marker state is known.
		return guard
	}
	st, err := store.OpenReadOnly(dbPath)
	if err != nil {
		guard.warnings = append(guard.warnings, fmt.Sprintf("cannot open registry %s read-only (%v), withdrawals unchecked", dbPath, err))
		return guard
	}
	defer st.Close()

	allMarkers, err := st.ListWithdrawals(ctx, 0)
	if err != nil {
		guard.warnings = append(guard.warnings, "read withdrawal markers: "+err.Error())
		return guard
	}

	tmdbID := opts.tmdbID
	if tmdbID <= 0 {
		// The alias table is the registry's trusted name → tmdb mapping
		// (match accept, `rk match confirm`, corrections; discovery keys are not
		// title names and are not passed as --title).
		if resolved, ok, aliasErr := st.GetAlias(ctx, opts.title); aliasErr == nil && ok && resolved > 0 {
			tmdbID = resolved
		}
	}
	if tmdbID <= 0 {
		guard.warnings = append(guard.warnings, "cannot resolve TMDB identity, withdrawals unchecked. Specify --tmdb-id for withdrawn titles")
		return guard
	}
	_, err = st.GetTitle(ctx, tmdbID)
	if err != nil {
		guard.warnings = append(guard.warnings, fmt.Sprintf("unregistered tmdb_id=%d, withdrawals unchecked", tmdbID))
		return guard
	}
	guard.known = true
	for i := range allMarkers {
		marker := &allMarkers[i]
		if marker.TMDBID != tmdbID {
			continue
		}
		if marker.Scope == registry.WithdrawalScopeTitle {
			guard.titleMarked = true
			continue
		}
		if marker.Season == nil || marker.Episode == nil {
			continue
		}
		if guard.episodes[*marker.Season] == nil {
			guard.episodes[*marker.Season] = make(map[int]struct{})
		}
		guard.episodes[*marker.Season][*marker.Episode] = struct{}{}
	}
	return guard
}

// blocked reports whether one episode is covered. A title marker covers all.
func (g *fetchWithdrawalGuard) blocked(season, episode int) bool {
	if g == nil || !g.known {
		return false
	}
	if g.titleMarked {
		return true
	}
	if g.episodes[season] == nil {
		return false
	}
	_, ok := g.episodes[season][episode]
	return ok
}

// anyEpisodeMarked reports whether any episode-scope marker exists at all. Used by
// the BT path, which cannot prove a torrent only touches the selected episodes.
func (g *fetchWithdrawalGuard) anyEpisodeMarked() bool {
	if g == nil {
		return false
	}
	for _, episodes := range g.episodes {
		if len(episodes) > 0 {
			return true
		}
	}
	return false
}

// fetchWithdrawRestoreHint is the one sentence every refusal carries.
const fetchWithdrawRestoreHint = "Run rk library restore --title <tmdb_id> [--season N --episode M] --apply before writing manually"
