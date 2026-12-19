package main

import (
	"context"
	"errors"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

func init() {
	queueScanTrigger = func(ctx context.Context, guid string) (int, error) {
		token := fntv.TokenFromEnv()
		if token == "" {
			return 0, errors.New("FNTV_TOKEN missing. Cannot trigger a scan. " +
				"FNTV still detects new local files via inotify")
		}
		base, _ := resolveScanBase(&scanTriggerOptions{})
		client := fntv.New(fntv.Config{BaseURL: base, Token: token})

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
}
