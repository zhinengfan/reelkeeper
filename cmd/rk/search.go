package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

type searchSummary struct {
	health.SearchHints
	NextCursor string             `json:"next_cursor,omitempty"`
	Results    int                `json:"results"`
	Hints      int                `json:"hints"`
	Partial    bool               `json:"partial"`
	Remaining  int                `json:"remaining"`
	Sources    []pan.SourceStatus `json:"sources,omitempty"`
	Reason     string             `json:"reason,omitempty"`
}

func hintCounts(hints []pan.Hint) health.SearchHints {
	var v health.SearchHints
	for _, hint := range hints {
		switch hint.Reason {
		case "login_required":
			v.LoginRequired++
		case "manifest_unavailable":
			v.ManifestUnavailable++
		}
	}
	return v
}

func (v searchSummary) detail() string {
	line := fmt.Sprintf("results=%d hints=%d partial=%t remaining=%d", v.Results, v.Hints, v.Partial, v.Remaining)
	if v.Hints > 0 {
		line += fmt.Sprintf(" login_required=%d manifest_unavailable=%d", v.LoginRequired, v.ManifestUnavailable)
	}
	if v.NextCursor != "" {
		line += " next_cursor=" + v.NextCursor
	}
	return line
}

func summarizeSearch(r pan.SearchReport, err error) searchSummary {
	v := searchSummary{
		Results: len(r.Results), Hints: len(r.Hints), SearchHints: hintCounts(r.Hints),
		Partial: r.Partial, Remaining: r.Remaining, Sources: r.Sources, NextCursor: r.Next.Token(),
	}
	switch {
	case err == nil:
	case errors.Is(err, pan.ErrBuiltinApproval):
		v.Reason = "source_approval_required"
	case errors.Is(err, pan.ErrBuiltinUnavailable):
		v.Reason = "search_worker_missing"
	case errors.Is(err, pan.ErrBuiltinBusy):
		v.Reason = "search_worker_busy"
	case errors.Is(err, context.DeadlineExceeded):
		v.Reason = "search_timeout"
	default:
		v.Reason = "search_failed"
	}
	return v
}

func builtinSearch(doc *config.Sources, timeout time.Duration) *pan.Client {
	var types []string
	for _, d := range doc.Drives {
		if !d.Disabled && !slices.Contains(types, d.Provider) {
			types = append(types, d.Provider)
		}
	}
	if len(types) == 0 {
		types = []string{"quark", "baidu", "aliyun"}
	}
	return pan.New(pan.Config{Base: pan.BuiltinBase, Timeout: timeout, Types: types, ApprovedSources: doc.SearchPermissions.Approved, DisabledSources: doc.SearchPermissions.Disabled})
}

func probeSearch(ctx context.Context, doc *config.Sources, timeout time.Duration) sourceCheckEntry {
	start := time.Now()
	report, err := builtinSearch(doc, timeout).SearchWithStatus(ctx, defaultProbeQuery, 0)
	v := summarizeSearch(report, err)
	return sourceCheckEntry{Site: pan.BuiltinBase, Kind: "pan-search", OK: err == nil, LatencyMS: time.Since(start).Milliseconds(),
		Detail: v.detail(), Error: v.Reason, Search: &v}
}

func newSourceCatalogCmd() *cobra.Command {
	return &cobra.Command{
		Use: "catalog", Short: "List bundled search source IDs, capabilities and access requirements offline", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rows := pan.BuiltinSources()
			if globalOptionsFromCommand(cmd).json {
				return encodeJSON(cmd.OutOrStdout(), rows)
			}
			for _, row := range rows {
				fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s selectable=%t\n", row.ID, row.Feature, row.Policy, row.Selectable)
			}
			return nil
		},
	}
}

func newSourceSearchCmd() *cobra.Command {
	var query, cursor string
	cmd := &cobra.Command{
		Use: "search", Short: "Query approved bundled sources and report progress without exposing share links", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			global := globalOptionsFromCommand(cmd)
			doc, err := config.LoadSources(resolveSourcesPath(global, ""))
			if err != nil || doc.SearchPermissions.Validate() != nil || !doc.BuiltinSearch {
				return invalidArgument("source search: enable bundled search and approve sources first")
			}
			if strings.TrimSpace(query) == "" || len(query) > 512 {
				return invalidArgument("source search: provide a short --query title")
			}
			report, err := builtinSearch(doc, pan.DefaultTimeout).SearchPage(cmd.Context(), query, cursor)
			v := summarizeSearch(report, err)
			if global.json {
				if err := encodeJSON(cmd.OutOrStdout(), v); err != nil {
					return err
				}
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), v.detail())
				for _, s := range v.Sources {
					fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", s.ID, s.Status)
				}
			}
			if v.Reason != "" {
				return errors.New(v.Reason)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cursor, "cursor", "", "Continue a bundled search from next_cursor")
	cmd.Flags().StringVar(&query, "query", "", "Title to send to approved search sources")
	return cmd
}

func panSearchClient(path, key string) (pan.Site, *pan.Client, error) {
	doc, err := config.LoadSources(path)
	if err != nil {
		return pan.Site{}, nil, errors.New("episode fetch: invalid search configuration")
	}
	if doc.BuiltinSearch && (key == "" || key == pan.BuiltinBase) {
		return pan.Site{Key: pan.BuiltinBase}, builtinSearch(doc, 20*time.Second), nil
	}
	sites, err := pan.LoadSites(path)
	if err != nil {
		return pan.Site{}, nil, errors.New("episode fetch: invalid search services")
	}
	site, err := findPanSite(sites, key)
	if err != nil {
		return pan.Site{}, nil, err
	}
	if site.Base == pan.BuiltinBase || site.Key == pan.BuiltinBase {
		return pan.Site{}, nil, pan.ErrBuiltinApproval
	}
	return site, pan.New(pan.Config{Base: site.Base, Types: site.CloudTypes()}), nil
}
