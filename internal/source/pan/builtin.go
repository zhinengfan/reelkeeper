package pan

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

const BuiltinBase = "builtin"

var (
	ErrBuiltinUnavailable = errors.New("pan: bundled search unavailable")
	ErrBuiltinApproval    = errors.New("pan: no approved search sources or invalid source selection")
	ErrBuiltinBusy        = errors.New("pan: bundled search already running")
	ErrBuiltinFailed      = errors.New("pan: no bundled source completed")
)

// SearchReport keeps private offers out of ordinary diagnostics.
type SearchReport struct {
	Results   []Result       `json:"-"`
	Hints     []Hint         `json:"-"`
	Sources   []SourceStatus `json:"sources,omitempty"`
	Remaining int            `json:"remaining"`
	Partial   bool           `json:"partial"`
}

type Hint struct {
	Source, Note, Reason string
	Magnet               string `json:"-"`
}

type SourceStatus struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	LastSuccess time.Time `json:"last_success"`
	RetryAfter  time.Time `json:"retry_after"`
}

type BuiltinSource struct {
	ID         string `json:"id"`
	Feature    string `json:"feature"`
	Policy     string `json:"policy"`
	Methods    string `json:"methods"`
	Selectable bool   `json:"selectable"`
}

// BuiltinSources includes blocked entries. Selectable still requires explicit
// permission for automated access to this source at this installation.
func BuiltinSources() []BuiltinSource {
	_, rows := panwire.Catalog()
	list := make([]BuiltinSource, 0, len(rows))
	for _, s := range rows {
		list = append(list, BuiltinSource{s.ID, s.Feature, s.Policy, s.Methods, s.Selectable()})
	}
	return list
}

type health struct {
	SourceStatus
	lastRound uint64
	failures  int
}

// Callers also create short-lived clients. Keep the one-child limit, rotation
// and backoff with the process. The holder of busy owns all mutable state.
type builtinSearch struct {
	busy    atomic.Bool
	round   uint64
	sources map[string]health
	path    string
}

var bundled builtinSearch

func (c *Client) SearchWithStatus(ctx context.Context, keyword string, limit int) (SearchReport, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return SearchReport{}, errors.New("pan: empty keyword")
	}
	if c.cfg.Base != BuiltinBase {
		return c.external(ctx, keyword, limit)
	}
	return c.builtin.search(ctx, c.cfg, keyword, limit)
}

func (b *builtinSearch) search(ctx context.Context, cfg Config, keyword string, limit int) (SearchReport, error) {
	report := SearchReport{Results: []Result{}}
	if !b.busy.CompareAndSwap(false, true) {
		return report, ErrBuiltinBusy
	}
	defer b.busy.Store(false)
	commit, rows := panwire.Catalog()
	ready, err := b.selectSources(cfg, rows, &report)
	if err != nil {
		return report, err
	}
	req := panwire.Request{Protocol: panwire.Protocol(), Commit: commit, Query: keyword, Types: cfg.Types, Sources: ready}
	if !req.Valid(commit) {
		return report, errors.New("pan: invalid search query or provider")
	}
	ctx, cancel := context.WithTimeout(ctx, min(cfg.Timeout, panwire.RoundTimeout))
	defer cancel()
	response, err := b.run(ctx, req)
	if err != nil {
		if errors.Is(err, ErrBuiltinFailed) {
			b.round++
			for _, id := range ready {
				report.Sources = append(report.Sources, b.record(id, panwire.Crashed))
			}
		}
		report.Partial = true
		return report, err
	}
	b.round++
	err = b.collect(&report, response.Sources, cfg.Types, limit)
	return report, err
}

func (b *builtinSearch) selectSources(cfg Config, rows []panwire.Source, report *SearchReport) ([]string, error) {
	if b.sources == nil {
		b.sources = make(map[string]health)
	}
	approved := map[string]bool{}
	for _, id := range cfg.ApprovedSources {
		approved[id] = true
	}
	for _, id := range cfg.DisabledSources {
		delete(approved, id)
	}
	var ready []string
	now := time.Now()
	for _, row := range rows {
		if !approved[row.ID] || !row.Selectable() {
			continue
		}
		delete(approved, row.ID)
		h := b.sources[row.ID]
		if h.RetryAfter.After(now) {
			report.Sources = append(report.Sources, h.SourceStatus)
			report.Remaining++
			continue
		}
		ready = append(ready, row.ID)
	}
	if len(approved) != 0 || (len(ready) == 0 && report.Remaining == 0) {
		return nil, ErrBuiltinApproval
	}
	if len(ready) == 0 {
		report.Partial = true
		return nil, ErrBuiltinFailed
	}
	sort.SliceStable(ready, func(i, j int) bool { return b.sources[ready[i]].lastRound < b.sources[ready[j]].lastRound })
	if len(ready) > panwire.MaxSources {
		report.Remaining += len(ready) - panwire.MaxSources
		ready = ready[:panwire.MaxSources]
	}
	report.Partial = report.Remaining != 0
	return ready, nil
}

func (b *builtinSearch) collect(report *SearchReport, outcomes []panwire.Outcome, types []string, limit int) error {
	groups := make(map[string][]Result)
	completed := false
	for _, out := range outcomes {
		for _, hit := range out.Hits {
			switch hit.Type {
			case "title":
				report.Hints = append(report.Hints, Hint{Source: out.ID, Note: hit.Note, Reason: "login_required"})
			case "magnet":
				report.Hints = append(report.Hints, Hint{Source: out.ID, Note: hit.Note, Magnet: hit.URL, Reason: "manifest_unavailable"})
			default:
				if !validShare(hit.URL) {
					out.Status = panwire.Invalid
					continue
				}
				groups[hit.Type] = append(groups[hit.Type], Result{Type: hit.Type, URL: hit.URL, Password: hit.Password, Note: hit.Note, Source: out.ID, DateTime: hit.DateTime})
			}
		}
		report.Sources = append(report.Sources, b.record(out.ID, out.Status))
		if out.Status == panwire.OK {
			completed = true
		} else {
			report.Partial = true
		}
	}
	for _, kind := range types {
		report.Results = append(report.Results, groups[kind]...)
	}
	if limit > 0 && len(report.Results) > limit {
		report.Results = report.Results[:limit]
		report.Partial = true
	}
	if !completed && len(report.Results) == 0 && len(report.Hints) == 0 {
		return ErrBuiltinFailed
	}
	return nil
}

func (b *builtinSearch) record(id, status string) SourceStatus {
	h := b.sources[id]
	h.ID, h.Status, h.lastRound = id, status, b.round
	if status == panwire.OK {
		h.LastSuccess = time.Now()
		h.RetryAfter = time.Time{}
		h.failures = 0
	} else {
		h.failures = min(h.failures+1, 7)
		h.RetryAfter = time.Now().Add((30 * time.Second) << (h.failures - 1))
	}
	b.sources[id] = h
	return h.SourceStatus
}
