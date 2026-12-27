package main

import (
	"context"
	"errors"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

func triggerQueueScan(ctx context.Context, global *globalOptions, guid string) (int, error) {
	opts := &scanTriggerOptions{sourcesPath: resolveSourcesPath(global, "")}
	base, _ := resolveScanBase(opts)
	settings, err := scanSettings(opts.sourcesPath, base)
	if err != nil {
		return 0, err
	}
	if settings.Token == "" {
		return 0, errors.New(scanMissingTokenHint)
	}
	client := fntv.New(settings)
	guid = strings.TrimSpace(guid)
	if guid != "" {
		if err := client.ScanLibrary(ctx, guid); err != nil {
			return 0, err
		}
		return 1, nil
	}
	// Full-library scan: the library count is only for the report; failing to
	// fetch it is not a failure (success is decided by the scanall response).
	count, err := client.LibraryCount(ctx)
	if err != nil || count == 0 {
		count = 1
	}
	if err := client.ScanAll(ctx); err != nil {
		return 0, err
	}
	return count, nil
}
