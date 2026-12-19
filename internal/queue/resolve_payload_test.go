package queue

import (
	"context"
	"errors"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestRetryTitlePayload(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		id    any
		name  any
		state registry.State
	}{
		{KindNoSource, " 42 ", "测试", registry.StateMatched},
		{KindDownloadStuck, 42, map[string]string{"zh": "测试"}, registry.StateSourced},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			st := openTestStore(t)
			createTitle(t, st, 42, registry.StateFailed)
			id := pushDecision(t, st, tc.kind, map[string]any{"tmdb_id": tc.id, "name": tc.name})
			_, err := Resolve(context.Background(), st, ResolveOptions{ID: id, Action: ActionRetry})
			if err != nil {
				t.Fatal(err)
			}
			title, err := st.GetTitle(context.Background(), 42)
			if err != nil || title.State != tc.state || getDecision(t, st, id).ResolvedAt == nil {
				t.Fatalf("title = %+v, err = %v, want %s and a closed decision", title, err, tc.state)
			}
		})
	}
}

func TestScanRetryLibraryGUID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{"both identifiers", map[string]any{"library_guid": "tv-guid", "library": "Television"}},
		{"extra metadata", map[string]any{"library_guid": "tv-guid", "tmdb_id": "42"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			id := pushDecision(t, st, KindScanFailed, tc.payload)
			var targets []string
			_, err := Resolve(context.Background(), st, ResolveOptions{ID: id, Action: ActionRetry, Scan: func(_ context.Context, guid string) (int, error) {
				targets = append(targets, guid)
				return 1, nil
			}})
			if err != nil || len(targets) != 1 || targets[0] != "tv-guid" {
				t.Fatalf("targets = %q, error = %v, want one scan of tv-guid", targets, err)
			}
		})
	}
}

func TestPlaybackIgnoreWithoutScope(t *testing.T) {
	st := openTestStore(t)
	id := pushDecision(t, st, KindPlaybackUnhealthy, map[string]any{"scope_key": "old"})
	ctx := context.Background()
	check := func(context.Context, PlaybackScope) (PlaybackOutcome, error) {
		t.Fatal("unexpected playback check")
		return PlaybackOutcome{}, nil
	}
	if _, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionRetry, Playback: check}); err == nil {
		t.Fatal("retry without a scope succeeded")
	}
	result, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionIgnore, Playback: check, Note: "retired"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Playback != nil || result.PlaybackVerified {
		t.Fatalf("unexpected playback evidence: %+v", result)
	}
	body := decodeResolution(t, getDecision(t, st, id))
	if body["action"] != ActionIgnore || body["note"] != "retired" {
		t.Fatalf("resolution = %v", body)
	}
}

func TestRetryInvalidTitleIDStaysPending(t *testing.T) {
	for _, value := range []any{"1.5", 1.5, "9223372036854775808", -1, nil} {
		st := openTestStore(t)
		id := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": value})
		_, err := Resolve(context.Background(), st, ResolveOptions{ID: id, Action: ActionRetry})
		if !errors.Is(err, ErrMissingTMDBID) || getDecision(t, st, id).ResolvedAt != nil {
			t.Errorf("tmdb_id = %v: got %v, want missing positive ID and pending", value, err)
		}
	}
}
