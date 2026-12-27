package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func checkIndex(ctx context.Context, index config.Indexer, vault config.Credentials, timeout time.Duration) sourceCheckEntry {
	out := sourceCheckEntry{Site: index.ID, Kind: "bt-indexer"}
	if index.Disabled {
		out.OK = true
		out.Detail = "disabled"
		return out
	}
	client, err := buildIndex(index, vault, timeout)
	if err != nil {
		out.Error = "configuration or credentials unavailable"
		if index.APIKeyEnv != "" {
			out.Error += " (check " + index.APIKeyEnv + ")"
		}
		return out
	}
	probe, cancel := context.WithTimeout(ctx, min(timeout, bt.SearchBudget))
	defer cancel()
	start := time.Now()
	result, err := client.SearchWithStatus(probe, []string{defaultProbeQuery}, []int{5000}, nil)
	out.LatencyMS = time.Since(start).Milliseconds()
	out.Sources = result.Sources
	out.Detail = fmt.Sprintf("%s results=%d", result.Status, len(result.Releases))
	if err != nil {
		out.Error = "search_failed"
		if errors.Is(err, bt.ErrUnauthorized) {
			out.Error = "authorization failed"
			if index.Driver == "prowlarr" {
				out.Error += " (check PROWLARR_API_KEY or configured credentials)"
			}
		}
		return out
	}
	out.OK = true
	return out
}

func checkDriver(ctx context.Context, d config.Downloader, vault config.Credentials, timeout time.Duration) sourceCheckEntry {
	driver, err := buildDriver(d, vault, timeout)
	return driverProbe(ctx, d.ID, driver, err, timeout)
}

func driverProbe(ctx context.Context, id string, driver download.BTDownloader, err error, timeout time.Duration) sourceCheckEntry {
	out := sourceCheckEntry{Site: id, Kind: "bt-downloader"}
	if err != nil {
		out.Error = "configuration or credentials unavailable"
		return out
	}
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	reader, ok := driver.(interface{ Probe(context.Context) error })
	if !ok {
		out.Error = "read-only probe unavailable"
		return out
	}
	err = reader.Probe(probe)
	out.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		out.Error = "could not read download tasks"
		return out
	}
	out.OK = true
	out.Detail = "task list readable"
	if selector, ok := driver.(download.FileSelector); ok {
		if supported, err := selector.SelectionSupported(probe); err == nil && supported {
			out.Detail += ", supports file selection"
			out.Selection = true
		}
	}
	return out
}
