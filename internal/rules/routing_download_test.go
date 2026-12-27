package rules

// the download permission and the quality floor are decisions, not
// comments. These tests pin the matrix the automated round depends on: a
// download is allowed only when the rule asked for it AND the `download:` block
// permits that channel, and every other combination stays stream-only.

import (
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// routeWithKinds is a compact helper: it loads the document and routes a title
// that every `when: {}` matches.
func routeWithKinds(t *testing.T, body string) RouteDecision {
	t.Helper()
	engine := loadTestEngine(t, body, "corrections: []\n")
	return engine.RouteFor(&registry.Title{}, false, RouteAuto)
}

func TestRouteDownloadDeniedWithoutPermission(t *testing.T) {
	decision := routeWithKinds(t, `routing:
  - when: {}
    action: download
    prefer: [bt, pan]
    target_quality: 2160p
`)
	if decision.Action != ActionDownload {
		t.Fatalf("action = %q, want the rule's intent %q", decision.Action, ActionDownload)
	}
	if decision.Download || len(decision.DownloadKinds) != 0 {
		t.Fatalf("download = %v kinds = %v, want a denied download", decision.Download, decision.DownloadKinds)
	}
	if decision.Denial != DenialPermissionOff {
		t.Fatalf("denial = %q, want %q", decision.Denial, DenialPermissionOff)
	}
	if decision.RuleIndex != 0 {
		t.Fatalf("rule_index = %d, want 0", decision.RuleIndex)
	}
}

func TestRouteDownloadDeniedWhenRuleStreams(t *testing.T) {
	decision := routeWithKinds(t, `routing:
  - when: {}
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
`)
	if decision.Download {
		t.Fatal("a stream rule must not download even with the permission on")
	}
	if decision.Denial != DenialRuleStream {
		t.Fatalf("denial = %q, want %q", decision.Denial, DenialRuleStream)
	}
	if decision.Allows(SourceKindPan) {
		t.Fatal("Allows(pan) = true, but the rule never asked for a download")
	}
}

func TestRouteDownloadIntersectsPermissionWithPrefer(t *testing.T) {
	decision := routeWithKinds(t, `routing:
  - when: {}
    action: download
    prefer: [bt, pan]
download:
  auto: true
  kinds: [pan]
`)
	if !decision.Download {
		t.Fatalf("download = false, want a permitted pan download (%+v)", decision)
	}
	if len(decision.DownloadKinds) != 1 || decision.DownloadKinds[0] != SourceKindPan {
		t.Fatalf("download kinds = %v, want [pan]: the rule narrows, it never widens", decision.DownloadKinds)
	}
	if decision.Denial != "" {
		t.Fatalf("denial = %q, want empty", decision.Denial)
	}
}

func TestRouteDownloadDeniedWhenPreferHasNoPermittedChannel(t *testing.T) {
	decision := routeWithKinds(t, `routing:
  - when: {}
    action: download
    prefer: [bt]
download:
  auto: true
  kinds: [pan]
`)
	if decision.Download {
		t.Fatal("download = true, but bt is not a permitted channel")
	}
	if decision.Denial != DenialNoChannel {
		t.Fatalf("denial = %q, want %q", decision.Denial, DenialNoChannel)
	}
}

func TestRouteDownloadInheritsConfiguredChannelsWhenPreferIsEmpty(t *testing.T) {
	decision := routeWithKinds(t, `routing:
  - when: {}
    action: download
download:
  auto: true
  kinds: [pan, bt]
`)
	if !decision.Download {
		t.Fatalf("download = false, want permitted (%+v)", decision)
	}
	if strings.Join(decision.DownloadKinds, "+") != "pan+bt" {
		t.Fatalf("download kinds = %v, want the configured order [pan bt]", decision.DownloadKinds)
	}
}

func TestRouteNoRuleKeepsStreamDefault(t *testing.T) {
	decision := routeWithKinds(t, `routing: []
download:
  auto: true
  kinds: [pan, bt]
`)
	if decision.RuleIndex != -1 {
		t.Fatalf("rule_index = %d, want -1 for no match", decision.RuleIndex)
	}
	if decision.Action != ActionStream || decision.Download {
		t.Fatalf("decision = %+v, want stream only", decision)
	}
	if decision.Denial != DenialRuleStream {
		t.Fatalf("denial = %q, want %q", decision.Denial, DenialRuleStream)
	}
}

// TestAllowsIsTheSinglePolicyPredicate pins the predicate both halves of the
// round call: the zero value is "stream cms only", which is the shipped default.
func TestAllowsIsTheSinglePolicyPredicate(t *testing.T) {
	var zero RouteDecision
	if !zero.Allows(SourceKindCMS) {
		t.Error("zero decision must allow cms (streaming)")
	}
	if zero.Allows(SourceKindPan) || zero.Allows(SourceKindBT) {
		t.Error("zero decision must not allow a landing channel")
	}

	permitted := RouteDecision{Download: true, DownloadKinds: []string{SourceKindPan}}
	if !permitted.Allows(SourceKindPan) || permitted.Allows(SourceKindBT) {
		t.Errorf("permitted decision allowed = %v", permitted.DownloadKinds)
	}

	preferCMS := RouteDecision{Prefer: []string{SourceKindCMS}}
	if !preferCMS.Allows(SourceKindCMS) || preferCMS.Allows(SourceKindPan) {
		t.Error("a prefer list must exclude the kinds it omits")
	}
}

// TestFailClosedForLandingWithdrawsOnlyTheGrant pins the degraded-snapshot rule:
// when the rule files cannot be re-read, the snapshot may keep streaming but the
// landing permission is withdrawn with its own denial, so the caller can report
// "unverified" instead of "not permitted".
func TestFailClosedForLandingWithdrawsOnlyTheGrant(t *testing.T) {
	granted := RouteDecision{
		Action:        ActionDownload,
		Download:      true,
		DownloadKinds: []string{SourceKindPan},
		RuleIndex:     2,
	}
	closed := granted.FailClosedForLanding()
	if closed.Download || len(closed.DownloadKinds) != 0 {
		t.Fatalf("closed = %+v, want no landing permission", closed)
	}
	if closed.Denial != DenialUnverified {
		t.Fatalf("denial = %q, want %q", closed.Denial, DenialUnverified)
	}
	if closed.Allows(SourceKindPan) {
		t.Fatal("Allows(pan) = true after the grant was withdrawn")
	}
	if !closed.Allows(SourceKindCMS) {
		t.Fatal("a degraded snapshot must still allow streaming")
	}
	// Intent stays readable: "wanted" and "allowed" are separate facts.
	if closed.Action != ActionDownload || closed.RuleIndex != 2 {
		t.Fatalf("closed = %+v, want the rule's intent preserved", closed)
	}

	// A decision that already denied is left as it was: its denial is the
	// actionable one, not "unverified".
	streamed := RouteDecision{Action: ActionDownload, Denial: DenialPermissionOff}
	if got := streamed.FailClosedForLanding(); got.Denial != DenialPermissionOff || got.Download {
		t.Fatalf("streamed = %+v, want the original denial kept", got)
	}
}

// TestManualRepairDecisionIsStreamOnly pins the repair policy: a manual repair
// (backfill / library reconcile --rebuild) is never governed by the download
// permission, so it cannot turn into a cloud copy even when the automatic rule for
// the same title prefers pan and download.auto permits it.
func TestManualRepairDecisionIsStreamOnly(t *testing.T) {
	repair := ManualRepairDecision()
	if repair.Download || len(repair.DownloadKinds) != 0 {
		t.Fatalf("repair decision = %+v, want no landing permission", repair)
	}
	if repair.Action != ActionStream {
		t.Fatalf("action = %q, want %q", repair.Action, ActionStream)
	}
	if repair.Denial != DenialManualRepair {
		t.Fatalf("denial = %q, want %q (not a policy refusal)", repair.Denial, DenialManualRepair)
	}
	if !repair.Allows(SourceKindCMS) {
		t.Fatal("a repair must be able to write a strm from a cms row")
	}
	if repair.Allows(SourceKindPan) || repair.Allows(SourceKindBT) {
		t.Fatal("a repair must never allow a landing channel")
	}
}

func TestMeetsQualityFloor(t *testing.T) {
	cases := []struct {
		candidate, floor string
		ok, knownFloor   bool
	}{
		{"2160p", "1080p", true, true},
		{"1080p", "1080p", true, true},
		{"720p", "1080p", false, true},
		{"", "1080p", true, true},            // not advertised is not "too low"
		{"720p", "", true, true},             // no floor
		{"720p", "超清", true, false},          // unparsable floor = no gate
		{"4K", "2160p", true, true},          // alias
		{"1080p", "4K", false, true},         // alias as the floor
		{"480p", "720p", false, true},        // explicit low quality
		{"unknown-hint", "720p", true, true}, // free text candidate
	}
	for _, c := range cases {
		ok, known := MeetsQualityFloor(c.candidate, c.floor)
		if ok != c.ok || known != c.knownFloor {
			t.Errorf("MeetsQualityFloor(%q, %q) = (%v, %v), want (%v, %v)",
				c.candidate, c.floor, ok, known, c.ok, c.knownFloor)
		}
	}
}

// TestLoadRejectsAmbiguousDownloadPermission: a permission that permits nothing
// is a config mistake, not a quiet no-op.
func TestLoadRejectsAmbiguousDownloadPermission(t *testing.T) {
	cases := map[string]string{
		"auto without kinds": `download:
  auto: true
routing: []
`,
		"unknown channel": `download:
  auto: true
  kinds: [tp]
routing: []
`,
		"cms is not a landing channel": `download:
  auto: true
  kinds: [cms]
routing: []
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeRuleFile(t, dir, RulesFile, body)
			writeRuleFile(t, dir, CorrectionsFile, "corrections: []\n")
			if _, err := Load(dir); err == nil {
				t.Fatal("Load succeeded, want a validation error")
			} else if !strings.Contains(err.Error(), "download") {
				t.Fatalf("error = %v, want it to name the download block", err)
			}
		})
	}
}

// TestValidateReportsDownloadBlock: `rk rules validate` sees the same problems
// before a round runs.
func TestValidateReportsDownloadBlock(t *testing.T) {
	dir := t.TempDir()
	writeRuleFile(t, dir, RulesFile, `routing:
  - when: {}
    action: download
    prefer: [cms]
    min_quality: 超清
download:
  auto: false
  kinds: [pan]
`)
	writeRuleFile(t, dir, CorrectionsFile, "corrections: []\n")

	issues := ValidateDir(dir)
	var messages []string
	for _, issue := range issues {
		messages = append(messages, issue.String())
	}
	joined := strings.Join(messages, "\n")
	for _, want := range []string{
		"prefer lacks pan or bt",      // action: download cannot land anywhere
		"not a recognized resolution", // min_quality typo
		"without download.auto: true", // kinds written, permission off
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("validate output missing %q:\n%s", want, joined)
		}
	}
}

func TestFavoriteNeedsItsOwnGrantAndNeverChangesPlayback(t *testing.T) {
	const existing = `  - when: {}
    prefer: [cms]
`
	const save = `  - purpose: save
    grant: follow_favorite
    when: {}
    prefer: [pan, bt]
    action: download
    target_quality: 2160p
`
	const enabled = "download: {auto: true, kinds: [bt]}\nrouting:\n"
	title := &registry.Title{TMDBID: 1, MediaType: "tv"}
	for _, tc := range []struct {
		name, body string
		allow      bool
	}{
		{"old playback rule still first", existing + save, false},
		{"confirmed override", save + existing, true},
		{"legacy download does not opt in", "  - when: {}\n    action: download\n    prefer: [bt]\n", false},
		{"unscoped save does not opt in", strings.Replace(save, "grant: follow_favorite", "", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := loadTestEngine(t, enabled+tc.body, "corrections: []\n")
			d := engine.RouteFor(title, true, RouteFavorite)
			if d.Allows("bt") != tc.allow || d.Allows("pan") {
				t.Fatalf("grant: %+v", d)
			}
			if tc.allow {
				for _, mode := range []RouteMode{RouteAuto, RouteManual, RouteSave} {
					other := engine.RouteFor(title, true, mode)
					if other.Download || !other.Allows("cms") {
						t.Fatalf("mode %v changed: %+v", mode, other)
					}
				}
			}
		})
	}
}

func TestPurposeSpecificRulesStayIndependent(t *testing.T) {
	e := loadTestEngine(t, `download: {auto: false, kinds: [bt]}
routing:
  - purpose: play
    when: {}
    prefer: [cms]
  - purpose: save
    grant: manual
    when: {}
    action: download
    prefer: [bt]
`, "corrections: []\n")
	for _, mode := range []RouteMode{RouteAuto, RouteManual, RouteSave, RouteFavorite} {
		d := e.RouteFor(&registry.Title{}, false, mode)
		if d.Allows("bt") != (mode == RouteManual) {
			t.Fatalf("mode %d: %+v", mode, d)
		}
	}
}
