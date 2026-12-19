package download

import (
	"context"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type systemLibrary struct{ root string }

func (l systemLibrary) ExpectedPath(title *registry.Title, season, episode int, quality, extension string) (string, error) {
	guard, err := libraryfile.NewRootGuard(l.root)
	if err != nil {
		return "", err
	}
	return libraryfile.ExpectedMediaPath(guard, title, season, episode, qualityTag(quality), extension)
}

func (l systemLibrary) Publish(ctx context.Context, source, destination string, prepared PreparedFile) (PublishedFile, error) {
	if err := ctx.Err(); err != nil {
		return PublishedFile{}, err
	}
	guard, err := libraryfile.NewRootGuard(l.root)
	if err != nil {
		return PublishedFile{}, err
	}
	return libraryfile.PublishHardlinkOnly(ctx, guard, source, destination, prepared)
}
