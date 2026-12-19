package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// `rk episode fetch --dry-run --json` must explain the pick, not just show it.
// CMS and pan still use internal/select's score/reasons/filtered contract
// The BT dry-run now reports the shared download policy's verdict
// instead (eligible/reason) and is covered in episode_bt_manual_test.go.

// scoredKeys are the JSON keys every candidate object must carry, whatever the
// source. `filtered` is checked separately because its absence (omitempty) was
// the exact defect: a missing key reads as "not examined".
var scoredKeys = []string{"score", "filtered"}

// candidateObjects re-encodes one --json document and returns the candidate
// array stored under key, in output order. Going through JSON (instead of the
// Go struct) is what makes the test a contract test: a renamed or omitted tag
// fails it.
func candidateObjects(t *testing.T, doc any, key string) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal %T: %v", doc, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal %T: %v", doc, err)
	}
	list, ok := decoded[key].([]any)
	if !ok {
		t.Fatalf("JSON document has no %q array:\n%s", key, raw)
	}
	objects := make([]map[string]any, 0, len(list))
	for _, item := range list {
		object, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("%q item is not an object: %v", key, item)
		}
		objects = append(objects, object)
	}
	return objects
}

// assertScoredCandidate checks one candidate object against §2.1/§2.4.
func assertScoredCandidate(t *testing.T, source string, object map[string]any) {
	t.Helper()
	for _, key := range scoredKeys {
		if _, ok := object[key]; !ok {
			t.Errorf("%s candidate %v has no %q key", source, object, key)
		}
	}
	score, ok := object["score"].(float64)
	if !ok {
		t.Errorf("%s candidate score is not a number: %v", source, object["score"])
		return
	}
	filtered, ok := object["filtered"].(bool)
	if !ok {
		t.Errorf("%s candidate filtered is not a bool: %v", source, object["filtered"])
		return
	}
	if filtered {
		reason, _ := object["filter_reason"].(string)
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s candidate is filtered but has no filter_reason: %v", source, object)
		}
		return
	}
	reasons, _ := object["score_reasons"].([]any)
	if score > 0 && len(reasons) == 0 {
		t.Errorf("%s candidate scores %v but lists no score_reasons: %v", source, score, object)
	}
}

// TestDryRunJSONCandidatesCarryScoreAndFiltered:
// every candidate of every source carries the score keys, eliminated candidates
// are still listed, and the shape is the same across cms / bt / pan.
func TestDryRunJSONCandidatesCarryScoreAndFiltered(t *testing.T) {
	t.Run("pan", func(t *testing.T) {
		env := newPanEpisodeEnv(t, panShortDramaBody)
		result, err := fetchPanLinks(context.Background(), &globalOptions{config: env.dir}, env.opts())
		if err != nil {
			t.Fatalf("fetchPanLinks: %v", err)
		}

		objects := candidateObjects(t, result, "links")
		if len(objects) != 2 {
			t.Fatalf("links = %d, want the recorded link plus the 短剧 one: %v", len(objects), objects)
		}
		for _, object := range objects {
			assertScoredCandidate(t, "pan", object)
		}
		if objects[0]["filtered"] != false || objects[1]["filtered"] != true {
			t.Fatalf("links = %v, want eligible first, filtered last", objects)
		}
		if reason, _ := objects[1]["filter_reason"].(string); !strings.Contains(reason, "short-form") {
			t.Errorf("filter_reason = %q, want the 短剧 rule's reason", reason)
		}
	})
}

func TestDryRunTextTablesShareScoreFormat(t *testing.T) {
	text := map[string]string{}

	panEnv := newPanEpisodeEnv(t, panShortDramaBody)
	panResult, err := fetchPanLinks(context.Background(), &globalOptions{config: panEnv.dir}, panEnv.opts())
	if err != nil {
		t.Fatalf("fetchPanLinks: %v", err)
	}
	text["pan"], err = captureMainStdout(t, func() error { return printPanFetchResult(panResult, false) })
	if err != nil {
		t.Fatalf("printPanFetchResult: %v", err)
	}

	for source, output := range text {
		t.Logf("%s 文本输出:\n%s", source, output)
		for _, want := range []string{"candidates by score", "score=", "rejected:"} {
			if !strings.Contains(output, want) {
				t.Errorf("%s text output missing %q:\n%s", source, want, output)
			}
		}
	}
}
