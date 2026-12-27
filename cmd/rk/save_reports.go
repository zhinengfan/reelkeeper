package main

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
)

type saveReports struct {
	byTitle atomic.Pointer[map[int64]*download.PlanReport]
}

func (p *saveReports) record(result download.PlanReport) {
	grouped := make(map[int64]*download.PlanReport)
	add := func(id int64) *download.PlanReport {
		r := grouped[id]
		if r == nil {
			r = &download.PlanReport{Now: result.Now}
			grouped[id] = r
		}
		r.Considered++
		return r
	}
	for _, job := range result.Created {
		r := add(job.TMDBID)
		r.Created = append(r.Created, job)
	}
	for _, wait := range result.Waiting {
		r := add(wait.TMDBID)
		r.Waiting = append(r.Waiting, wait)
	}
	for _, skip := range result.Skipped {
		r := add(skip.TMDBID)
		r.Skipped = append(r.Skipped, skip)
	}
	p.byTitle.Store(&grouped)
}

func (p *saveReports) ReportForTitle(id int64) (download.PlanReport, error) {
	if entries := p.byTitle.Load(); entries != nil {
		if report := (*entries)[id]; report != nil {
			return *report, nil
		}
	}
	return download.PlanReport{}, nil
}

func (p *saveReports) plan(ctx context.Context, runner download.Planner, now time.Time) (download.PlanReport, error) {
	report, err := runner.Plan(ctx, now)
	if err != nil {
		// A failed round cannot report the previous round's jobs as current.
		p.byTitle.Store(nil)
	} else {
		p.record(report)
	}
	return report, err
}
