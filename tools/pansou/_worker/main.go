package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"pansou/config"
	"pansou/internal/panwire"
	"pansou/model"
	"pansou/plugin"
	"pansou/rksearch/guard"
	"pansou/util"
)

func main() {
	start(nil)
}

func start(transport http.RoundTripper) {
	output := os.Stdout
	quiet, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		os.Exit(1)
	}
	os.Stdout, os.Stderr = quiet, quiet
	log.SetOutput(io.Discard)
	runtime.GOMAXPROCS(2)
	debug.SetMemoryLimit(128 << 20)
	if limits() != nil {
		os.Exit(1)
	}
	config.AppConfig = &config.Config{
		CachePath: ".", CacheMaxSizeMB: 32,
		PluginTimeout:           panwire.SourceTimeout,
		AsyncResponseTimeoutDur: panwire.SourceTimeout,
		AsyncResponseTimeout:    int(panwire.SourceTimeout / time.Second),
	}
	commit, rows := panwire.Catalog()
	count := 0
	for _, row := range rows {
		if row.Selectable() && strings.HasPrefix(row.ID, "plugin:") {
			if _, ok := plugin.GetPluginByName(names[row.ID]); !ok {
				os.Exit(1)
			}
			count++
		}
	}
	if count == 0 || count != len(plugin.GetRegisteredPlugins()) {
		os.Exit(1)
	}
	if len(os.Args) == 2 && os.Args[1] == "--check" {
		if err := json.NewEncoder(output).Encode(map[string]any{"commit": commit, "protocol": panwire.Protocol(), "plugins": count, "channels": len(names) - count}); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 || serve(os.Stdin, output, transport) != nil {
		os.Exit(1)
	}
}

var invalid = errors.New("invalid search protocol")

func serve(in io.Reader, out io.Writer, transport http.RoundTripper) error {
	b, err := io.ReadAll(io.LimitReader(in, panwire.MaxRequest+1))
	var req panwire.Request
	commit, rows := panwire.Catalog()
	if err != nil || len(b) > panwire.MaxRequest || json.Unmarshal(b, &req) != nil || !req.Valid(commit) {
		return invalid
	}
	sources := make(map[string]panwire.Source)
	for _, row := range rows {
		if row.Selectable() {
			sources[row.ID] = row
		}
	}
	selected := make([]panwire.Source, 0, len(req.Sources))
	for _, id := range req.Sources {
		row, ok := sources[id]
		if !ok || names[id] == "" {
			return invalid
		}
		selected = append(selected, row)
		delete(sources, id)
	}
	result := panwire.Response{Protocol: panwire.Protocol(), Commit: commit, Sources: make([]panwire.Outcome, len(selected))}
	type reply struct {
		index   int
		outcome panwire.Outcome
	}
	done := make(chan reply, len(selected))
	ctx, cancel := context.WithTimeout(context.Background(), panwire.SourceTimeout)
	defer cancel()
	for i, s := range selected {
		result.Sources[i] = panwire.Outcome{ID: s.ID, Status: panwire.Timeout}
		go func() {
			done <- reply{i, search(ctx, s, req, transport)}
		}()
	}
wait:
	for range selected {
		select {
		case r := <-done:
			result.Sources[r.index] = r.outcome
		case <-ctx.Done():
			break wait
		}
	}
	b, err = json.Marshal(result)
	if err != nil || len(b) > panwire.MaxResponse {
		return invalid
	}
	_, err = out.Write(b)
	return err
}

func search(ctx context.Context, s panwire.Source, q panwire.Request, transport http.RoundTripper) (out panwire.Outcome) {
	out.ID = s.ID
	session := guard.Start(ctx, s, transport)
	defer func() {
		status := session.Finish()
		if recover() != nil {
			out.Status = panwire.Crashed
			out.Hits = nil
		} else if status != "" {
			out.Status = status
		}
	}()
	var hits []model.SearchResult
	var err error
	name := names[s.ID]
	if strings.HasPrefix(s.ID, "tg:") {
		hits, err = channel(ctx, s.ID, name, q.Query)
	} else {
		p, ok := plugin.GetPluginByName(name)
		if !ok {
			out.Status = panwire.Invalid
			return
		}
		hits, err = p.Search(q.Query, map[string]any{plugin.ExtContextKey: ctx})
	}
	if err != nil {
		out.Status = panwire.Invalid
		return
	}
	out.Status = panwire.OK
	// Reserve space for the response envelope even if all four sources fill the pipe.
	left := (panwire.MaxResponse - 4096) / panwire.MaxSources
	appendHit := func(h panwire.Hit) bool {
		b, _ := json.Marshal(h)
		left -= len(b) + 1
		if left < 0 || len(out.Hits) >= panwire.MaxHits {
			out.Status = panwire.Limit
			return false
		}
		out.Hits = append(out.Hits, h)
		return true
	}
	for _, result := range hits {
		if s.Feature == "titles" && result.Title != "" {
			if !appendHit(panwire.Hit{Type: "title", Note: result.Title}) {
				return
			}
			continue
		}
		for _, link := range result.Links {
			kind := strings.ToLower(link.Type)
			if strings.HasPrefix(strings.ToLower(link.URL), "magnet:?") {
				kind = "magnet"
			} else if s.Feature == "magnet" || kind == "magnet" || !slices.Contains(q.Types, kind) {
				continue
			}
			h := panwire.Hit{Type: kind, URL: link.URL, Password: link.Password, Note: link.WorkTitle}
			if h.Note == "" {
				h.Note = result.Title
			}
			when := link.Datetime
			if when.IsZero() {
				when = result.Datetime
			}
			if !when.IsZero() {
				h.DateTime = when.Format(time.RFC3339)
			}
			if !appendHit(h) {
				return
			}
		}
	}
	return
}

func channel(ctx context.Context, id, name, query string) ([]model.SearchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, util.BuildSearchURL(name, query, ""), nil)
	if err != nil {
		return nil, err
	}
	resp, err := guard.Do(id, nil, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, invalid
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	hits, _, status, err := util.ParseSearchResultsWithStatus(string(b), name)
	if status == util.ParseStatusStructureChanged {
		return nil, invalid
	}
	return hits, err
}
