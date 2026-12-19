package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

// `rk auto` does touch PanSou (the BT branch is deliberately
// idle), so its pan branch goes through the same scoring engine and the same
// selection.pan.yaml as `rk episode fetch --source pan`.
//
// The gate in front of that branch: pan is a landing channel, so
// the finder only queries PanSou when the routing decision permits a pan
// download.

// panPermittedRoute is the decision that allows the pan channel: permission on,
// pan in the effective download kinds.
func panPermittedRoute() rules.RouteDecision {
	return rules.RouteDecision{
		Action:        rules.ActionDownload,
		Download:      true,
		DownloadKinds: []string{rules.SourceKindPan},
	}
}

// TestAutoFindSourcesSkipsPanWithoutPermission is the other half of the gate: no
// permission means no PanSou request at all, and the result says why.
func TestAutoFindSourcesSkipsPanWithoutPermission(t *testing.T) {
	// The site points at a port nothing listens on: if the finder queried it, the
	// test would see a network error instead of a clean "skipped" result.
	panSites := []pan.Site{{Key: "quark", Provider: "quark", Base: "http://127.0.0.1:1/unreachable"}}
	finder, err := newAutoSourceFinder(nil, panSites, nil,
		selector.DefaultRulesFor(selector.KindPan), 50*time.Millisecond, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newAutoSourceFinder: %v", err)
	}

	name := "黑暗荣耀"
	result, err := finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: &registry.Title{NameZH: &name},
		// The zero decision is the shipped default: stream only.
	})
	if err != nil {
		t.Fatalf("FindSources: %v (an unreachable PanSou must not be contacted)", err)
	}
	if len(result.Sources) != 0 {
		t.Fatalf("sources = %+v, want none: pan is not permitted", result.Sources)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].Kind != rules.SourceKindPan ||
		result.Skipped[0].Reason != lifecycle.SkipPermission {
		t.Fatalf("skipped = %+v, want pan=permission", result.Skipped)
	}
}

func newPanAutoFinder(t *testing.T, body string) *autoSourceFinder {
	t.Helper()
	server, _ := newPanSearchStub(t, http.StatusOK, body)
	panSites := []pan.Site{{Key: "quark", Provider: "quark", Base: server.URL}}
	finder, err := newAutoSourceFinder(nil, panSites, nil,
		selector.DefaultRulesFor(selector.KindPan), 5*time.Second, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newAutoSourceFinder: %v", err)
	}
	return finder
}

func TestAutoFindSourcesScoresPanLinks(t *testing.T) {
	finder := newPanAutoFinder(t, `{"code":0,"data":{"total":2,"merged_by_type":{"quark":[
		{"url":"https://drive.example/s/short","note":"黑暗荣耀 竖屏短剧","source":"plugin:sample"},
		{"url":"https://drive.example/s/full","note":"黑暗荣耀 1080p","source":"plugin:sample"}
	]}}}`)

	name := "黑暗荣耀"
	result, err := finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: &registry.Title{NameZH: &name},
		Route: panPermittedRoute(),
	})
	if err != nil {
		t.Fatalf("FindSources: %v", err)
	}
	if len(result.Sources) != 1 || result.Sources[0].Kind != "pan" ||
		result.Sources[0].Locator != "https://drive.example/s/full" {
		t.Fatalf("sources = %+v, want only the scored pan link", result.Sources)
	}
	for _, want := range []string{"filtered 1 pan links", "accepted 1 pan links", "best score"} {
		if !strings.Contains(result.Detail, want) {
			t.Errorf("detail = %q, want %q", result.Detail, want)
		}
	}
}

// TestAutoFindSourcesReportsPanSelectionTable keeps the pan failure loud: when
// every PanSou hit is noise, `rk auto` must report the elimination table, not a
// silent "no sources".
func TestAutoFindSourcesReportsPanSelectionTable(t *testing.T) {
	finder := newPanAutoFinder(t, `{"code":0,"data":{"total":1,"merged_by_type":{"quark":[
		{"url":"https://drive.example/s/short","note":"黑暗荣耀 竖屏短剧","source":"plugin:sample"}
	]}}}`)

	name := "黑暗荣耀"
	_, err := finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: &registry.Title{NameZH: &name},
		Route: panPermittedRoute(),
	})
	if err == nil {
		t.Fatal("FindSources: nil error, want the pan selection table")
	}
	for _, want := range []string{"candidates filtered out", "rejected:", "short-form", "selection.pan.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error missing %q:\n%v", want, err)
		}
	}
}
