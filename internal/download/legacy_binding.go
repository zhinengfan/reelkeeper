package download

import (
	"encoding/json"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// LegacyBTRoute freezes only the channel the old executor could use.
func LegacyBTRoute(d config.Downloader) string {
	raw, _ := json.Marshal(jobRoute{
		Kinds: []string{rules.SourceKindBT}, Instance: d.ID, Identity: d.Identity(),
		SavePath: d.SavePath, Category: d.Category,
	})
	return string(raw)
}
