package rules

import (
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestPreferredQualityRule(t *testing.T) {
	for _, tc := range []struct {
		fields string
		valid  bool
	}{
		{"preferred_quality: 4K, min_quality: 1080p", true},
		{"preferred_quality: 4K, min_quality: 2160p", true},
		{"preferred_quality: 720p, min_quality: 1080p", false},
		{"preferred_quality: 4K, min_quality: unknown", false},
		{"preferred_quality: unknown, min_quality: 1080p", false},
		{"preferred_quality: 4K", false},
		{"preferred_quality: 4K, min_quality: 1080p, target_quality: 2160p", false},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			dir := t.TempDir()
			writeRuleFile(t, dir, RulesFile, "routing:\n  - {action: download, prefer: [bt], "+tc.fields+"}\ndownload: {kinds: [bt]}\n")
			writeRuleFile(t, dir, CorrectionsFile, "corrections: []\n")
			issues := ValidateDir(dir)
			engine, err := Load(dir)
			if (err == nil) != tc.valid || HasErrors(issues) == tc.valid {
				t.Fatalf("load error = %v, validation = %v", err, issues)
			}
			if !tc.valid {
				if !strings.Contains(err.Error(), "quality") {
					t.Fatalf("error does not identify quality policy: %v", err)
				}
				return
			}
			route := engine.RouteFor(&registry.Title{MediaType: "tv"}, false, RouteManual)
			if route.PreferredQuality != "4K" || route.MinQuality == "" || !route.Download {
				t.Fatalf("download route = %+v", route)
			}
		})
	}
}

func TestQualityPreviewShowsChangedThresholds(t *testing.T) {
	dir, next := t.TempDir(), t.TempDir()
	const config = "download:\n  kinds: [bt]\n  verify: {resolution_tolerance: 10%}\nrouting:\n  - {action: download, prefer: [bt], "
	writeRuleFile(t, dir, RulesFile, config+"target_quality: 2160p}\n")
	writeRuleFile(t, next, RulesFile, config+"preferred_quality: 2160p, min_quality: 1080p}\n")
	plan, err := PlanDocument(dir, next+"/"+RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	var accepted1080, rejectedCropped bool
	for _, change := range plan.QualityChanges {
		if change.Width == 1920 && change.Height == 1080 && !change.Before && change.After {
			accepted1080 = true
		}
		if change.Before == change.After {
			t.Fatalf("unchanged sample in preview: %+v", change)
		}
	}
	if !accepted1080 {
		t.Fatalf("missing fallback in preview: %+v", plan.QualityChanges)
	}
	writeRuleFile(t, next, RulesFile, config+"preferred_quality: 2160p, min_quality: 2160p}\n")
	plan, err = PlanDocument(dir, next+"/"+RulesFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range plan.QualityChanges {
		if change.Width == 3456 && change.Height == 1944 && change.Before && !change.After {
			rejectedCropped = true
		}
	}
	if !rejectedCropped {
		t.Fatalf("missing tolerance change in preview: %+v", plan.QualityChanges)
	}
}
