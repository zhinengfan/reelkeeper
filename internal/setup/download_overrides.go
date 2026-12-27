package setup

import (
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

type DownloadOverrides struct {
	SavePath string `json:"save_path,omitempty"`
	Category string `json:"category,omitempty"`
}

func (o DownloadOverrides) Resolve(d config.Downloader) config.Downloader {
	if o.SavePath != "" {
		d.SavePath = filepath.Clean(o.SavePath)
		if !validRoot(d.SavePath) {
			d.SavePath = ""
		}
	}
	if o.Category != "" {
		d.Category = strings.TrimSpace(o.Category)
		if !safeText(d.Category) || strings.Contains(d.Category, ",") {
			d.Category = ""
		}
	}
	return d
}

// Keep the previous on-disk values on edits. A new instance needs valid
// defaults for use after the deployment overrides are removed.
func (o DownloadOverrides) storedTarget(item Downloader, prior *config.Downloader) (Downloader, error) {
	effective := o.Resolve(config.Downloader{})
	if o.SavePath != "" {
		if effective.SavePath == "" || item.SavePath != "" && item.SavePath != effective.SavePath {
			return item, ErrManaged
		}
		item.SavePath = effective.SavePath
		if prior != nil {
			item.SavePath = prior.SavePath
		}
	}
	if o.Category != "" {
		if effective.Category == "" || item.Category != "" && item.Category != effective.Category {
			return item, ErrManaged
		}
		item.Category = effective.Category
		if prior != nil {
			item.Category = prior.Category
		}
	}
	return item, nil
}
