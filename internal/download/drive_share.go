package download

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

type SharePage struct {
	Shares  []Share
	Partial bool
	Next    pan.SearchCursor
}

type ShareSearch func(ctx context.Context, title, cursor string) (SharePage, error)

type Share struct {
	Provider string
	URL      string
	Password string
}

func (Share) String() string   { return "[private share]" }
func (Share) GoString() string { return "[private share]" }

// KeepShare only persists the input needed to re-open a share. Notes, ranking
// and timestamps may change between searches without changing its identity.
func KeepShare(ctx context.Context, payloads PayloadStore, share Share) (string, error) {
	raw, err := json.Marshal(share)
	if err != nil || len(raw) > maxDeliveryMetadata || strings.TrimSpace(share.URL) == "" {
		return "", errDeliveryRecord
	}
	stored, err := payloads.Put(ctx, "share", raw)
	if err != nil {
		return "", errDeliveryRecord
	}
	return "share:" + stored.SHA256, nil
}
