package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type favoritePage struct {
	registry.FavoriteAccount
	Total      *int              `json:"total"`
	List       []json.RawMessage `json:"list"`
	Page       *int              `json:"page"`
	PageSize   *int              `json:"page_size"`
	TotalPages *int              `json:"total_pages"`
	HasMore    *bool             `json:"has_more"`
}

// FetchFavoriteSnapshot requires stable server and user identifiers. Some
// versions return them separately, so bracket a fresh read with both checks.
func (c *FeiniuClient) FetchFavoriteSnapshot(ctx context.Context) (registry.FavoriteSnapshot, error) {
	var snapshot registry.FavoriteSnapshot
	if !c.TokenConfigured() || c.SigningError() != nil {
		return snapshot, store.ErrFavoriteIdentity
	}
	return c.favoritePages(ctx, registry.FavoriteAccount{})
}

func (c *FeiniuClient) favoriteIdentity(ctx context.Context) (registry.FavoriteAccount, error) {
	var account registry.FavoriteAccount
	for _, request := range []struct {
		path string
		id   *string
	}{
		{"/v/api/v1/server/info", &account.ServerID},
		{"/v/api/v1/user/info", &account.SubjectID},
	} {
		raw, err := c.do(ctx, http.MethodGet, request.path, nil)
		if ctx.Err() != nil {
			return registry.FavoriteAccount{}, ctx.Err()
		}
		var reply struct {
			Code *int `json:"code"`
			Data struct {
				GUID string `json:"guid"`
			} `json:"data"`
		}
		if err != nil || json.Unmarshal(raw, &reply) != nil || reply.Code == nil || (*reply.Code != 0 && *reply.Code != 200) {
			return registry.FavoriteAccount{}, store.ErrFavoriteIdentity
		}
		*request.id = reply.Data.GUID
	}
	if !account.Valid() {
		return registry.FavoriteAccount{}, store.ErrFavoriteIdentity
	}
	return account, nil
}

func (c *FeiniuClient) favoritePages(ctx context.Context, account registry.FavoriteAccount) (registry.FavoriteSnapshot, error) {
	var snapshot registry.FavoriteSnapshot
	const maxPages = 256
	body := []byte(`{}`)
	pageSize := 0
	seen := make(map[string]bool)
	for n := 1; n <= maxPages; n++ {
		raw, err := c.do(ctx, http.MethodPost, "/v/api/v1/favorite/list", body)
		if err != nil {
			if ctx.Err() != nil {
				return registry.FavoriteSnapshot{}, ctx.Err()
			}
			return registry.FavoriteSnapshot{}, store.ErrFavoriteUnavailable
		}
		var reply struct {
			Code *int            `json:"code"`
			Msg  json.RawMessage `json:"msg"`
			Data favoritePage    `json:"data"`
		}
		// Unknown fields in either envelope could describe an omitted page.
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if !json.Valid(raw) || decoder.Decode(&reply) != nil || reply.Code == nil || (*reply.Code != 0 && *reply.Code != 200) {
			return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
		}
		data := reply.Data
		if data.Total == nil || *data.Total < 0 || data.List == nil {
			return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
		}
		if data.FavoriteAccount == (registry.FavoriteAccount{}) {
			switch {
			case account.Valid():
				data.FavoriteAccount = account
			case n == 1:
				before, err := c.favoriteIdentity(ctx)
				if err != nil {
					return registry.FavoriteSnapshot{}, err
				}
				return c.favoritePages(ctx, before)
			}
		} else if account.Valid() {
			return registry.FavoriteSnapshot{}, store.ErrFavoriteIdentity
		}
		if !data.FavoriteAccount.Valid() || (n > 1 && data.FavoriteAccount != snapshot.Account) {
			return registry.FavoriteSnapshot{}, store.ErrFavoriteIdentity
		}
		if n == 1 {
			snapshot.Account = data.FavoriteAccount
			snapshot.Total = *data.Total
			if data.PageSize != nil {
				pageSize = *data.PageSize
			}
		}
		if *data.Total != snapshot.Total || len(data.List) > snapshot.Total-len(snapshot.Entries) {
			return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
		}
		for _, row := range data.List {
			entry, ok := decodeFavoriteEntry(row)
			if !ok || seen[entry.EntryID] {
				return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
			}
			seen[entry.EntryID] = true
			snapshot.Entries = append(snapshot.Entries, entry)
		}
		more := len(snapshot.Entries) < snapshot.Total
		if data.HasMore != nil && *data.HasMore != more {
			return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
		}
		if data.Page != nil || data.PageSize != nil || n > 1 || more {
			if data.Page == nil || *data.Page != n || pageSize <= 0 || data.PageSize == nil || *data.PageSize != pageSize ||
				len(data.List) > pageSize || more && len(data.List) != pageSize {
				return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
			}
		}
		if data.TotalPages != nil {
			pages := 1
			if pageSize > 0 && snapshot.Total > 0 {
				pages = 1 + (snapshot.Total-1)/pageSize
			}
			if *data.TotalPages != pages {
				return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
			}
		}
		if !more {
			if account.Valid() {
				after, err := c.favoriteIdentity(ctx)
				if err != nil {
					return registry.FavoriteSnapshot{}, err
				}
				if after != account {
					return registry.FavoriteSnapshot{}, store.ErrFavoriteIdentity
				}
			}
			snapshot.Complete = true
			return snapshot, nil
		}
		body = []byte(fmt.Sprintf(`{"page":%d,"page_size":%d}`, n+1, pageSize))
	}
	return registry.FavoriteSnapshot{}, store.ErrFavoriteIncomplete
}

func decodeFavoriteEntry(raw json.RawMessage) (registry.FavoriteEntry, bool) {
	var row struct {
		GUID            string          `json:"guid"`
		Title           string          `json:"title"`
		Type            string          `json:"type"`
		TMDBID          *int64          `json:"tmdb_id"`
		TrimID          string          `json:"trim_id"`
		Favorite        json.RawMessage `json:"favorite"`
		IsFavorite      json.RawMessage `json:"is_favorite"`
		IsFavoriteCamel json.RawMessage `json:"isFavorite"`
		Fav             json.RawMessage `json:"fav"`
		Favorited       json.RawMessage `json:"favorited"`
	}
	if json.Unmarshal(raw, &row) != nil || row.GUID == "" || row.GUID != strings.TrimSpace(row.GUID) || len(row.GUID) > 256 {
		return registry.FavoriteEntry{}, false
	}
	for _, flag := range []json.RawMessage{row.Favorite, row.IsFavorite, row.IsFavoriteCamel, row.Fav, row.Favorited} {
		if flag != nil && string(flag) != "true" && string(flag) != "1" {
			return registry.FavoriteEntry{}, false
		}
	}
	entry := registry.FavoriteEntry{EntryID: row.GUID, Name: row.Title, MediaType: strings.ToLower(row.Type)}
	if row.TrimID != "" {
		var ok bool
		entry.TMDBID, ok = tmdbIDFromTrimID(row.TrimID)
		if !ok {
			return registry.FavoriteEntry{}, false
		}
	}
	if row.TMDBID != nil {
		if *row.TMDBID <= 0 || entry.TMDBID != 0 && entry.TMDBID != *row.TMDBID {
			return registry.FavoriteEntry{}, false
		}
		entry.TMDBID = *row.TMDBID
	}
	return entry, true
}
