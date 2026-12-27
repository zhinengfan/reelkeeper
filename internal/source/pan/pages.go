package pan

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

func selectedSources(cfg Config, rows []panwire.Source) ([]string, error) {
	approved := map[string]bool{}
	for _, id := range cfg.ApprovedSources {
		approved[id] = true
	}
	for _, id := range cfg.DisabledSources {
		delete(approved, id)
	}
	var ids []string
	for _, row := range rows {
		if approved[row.ID] && row.Selectable() {
			delete(approved, row.ID)
			ids = append(ids, row.ID)
		}
	}
	if len(approved) != 0 || len(ids) == 0 {
		return nil, ErrBuiltinApproval
	}
	return ids, nil
}

// The cursor describes coverage, never permission. Rebuild the effective
// source list on every page, even if the caller supplies a cursor.
type SearchCursor struct {
	Scope  string `json:"s"`
	Offset int    `json:"o"`
	Failed bool   `json:"f,omitempty"`
}

func (c SearchCursor) Token() string {
	if c.Offset == 0 {
		return ""
	}
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func resumePage(scope, token string, size int) SearchCursor {
	var c SearchCursor
	if len(token) > 0 && len(token) <= 256 {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err == nil && json.Unmarshal(raw, &c) == nil && c.Scope == scope &&
			c.Offset > 0 && c.Offset < size && c.Offset%panwire.MaxSources == 0 {
			return c
		}
	}
	return SearchCursor{Scope: scope}
}

// SearchPage visits each authorized source once per sweep. A failed page
// cannot turn into a clean miss when the last page succeeds.
func (c *Client) SearchPage(ctx context.Context, keyword, token string) (SearchReport, error) {
	if c.cfg.Base != BuiltinBase {
		return c.SearchWithStatus(ctx, keyword, 0)
	}
	_, rows := panwire.Catalog()
	ids, err := selectedSources(c.cfg, rows)
	if err != nil {
		return SearchReport{}, err
	}
	keyword = strings.TrimSpace(keyword)
	query := fmt.Sprintf("%q %q %q %q", panwire.Protocol(), keyword, c.cfg.Types, ids)
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(query)))
	cur := resumePage(scope, token, len(ids))
	end := min(cur.Offset+panwire.MaxSources, len(ids))
	page := *c
	page.cfg.ApprovedSources = ids[cur.Offset:end]
	r, err := page.SearchWithStatus(ctx, keyword, 0)
	if err != nil && !errors.Is(err, ErrBuiltinFailed) && !errors.Is(err, context.DeadlineExceeded) {
		r.Partial, r.Next, r.Remaining = true, cur, len(ids)-cur.Offset
		return r, err
	}
	cur.Failed = cur.Failed || err != nil || r.Partial
	if end < len(ids) {
		cur.Offset = end
		r.Next = cur
	}
	r.Remaining += len(ids) - end
	r.Partial = cur.Failed || r.Remaining > 0
	return r, err
}
