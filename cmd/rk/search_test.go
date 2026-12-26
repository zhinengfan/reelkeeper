package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

func TestBundledApprovalsAndOfflineCatalog(t *testing.T) {
	a := fixtureSetup(t)
	initial := adminStatus(t, a)
	if len(initial.SearchSources) != 186 {
		t.Fatal("inventory incomplete")
	}
	var allowed, blocked string
	for _, s := range initial.SearchSources {
		if s.Selectable {
			allowed = s.ID
		} else {
			blocked = s.ID
		}
	}
	on := true
	for _, id := range []string{"*", blocked, "missing"} {
		p := config.SearchPermissions{Approved: []string{id}}
		if p.Validate() == nil {
			t.Fatal("invalid source accepted")
		}
	}
	p := config.SearchPermissions{Approved: []string{allowed}, Disabled: []string{allowed}}
	applySetup(t, a, changeSetup(t, a, "permissions", setup.Draft{SearchPermissions: &p, BuiltinSearch: &on}))
	v := adminStatus(t, a)
	if v.Draft.SearchPermissions == nil || len(v.Draft.SearchPermissions.Approved) != 1 || !*v.Draft.BuiltinSearch {
		t.Fatal("approval missing")
	}
	probe := probeSearch(context.Background(), &config.Sources{Services: config.Services{SearchPermissions: p}}, time.Second)
	if probe.OK || probe.Error != "source_approval_required" {
		t.Fatalf("disabled source reached the worker: %+v", probe)
	}
	out, _, err := runRoot(t, "--json", "source", "catalog")
	var catalog []pan.BuiltinSource
	if err != nil || json.Unmarshal([]byte(out), &catalog) != nil || len(catalog) != 186 {
		t.Fatalf("invalid catalog: %v", err)
	}
}

func TestSearchReportHidesPrivateOffers(t *testing.T) {
	report := pan.SearchReport{Partial: true, Remaining: 5, Results: []pan.Result{{URL: "private-share", Password: "private-pin"}}, Hints: []pan.Hint{{Magnet: "private-magnet", Note: "private-note"}}}
	raw, err := json.Marshal(summarizeSearch(report, nil))
	if err != nil || strings.Contains(string(raw), "private") || !strings.Contains(string(raw), `"remaining":5`) {
		t.Fatal("incorrect or sensitive search status")
	}
}
