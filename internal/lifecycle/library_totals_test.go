package lifecycle

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// countTotalsFeiniu is the smallest 飞牛 API that writes two user_state rows: one
// favorite (trim_id tt900001) and one play record (示例剧集2 S01E01).
func countTotalsFeiniu(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, `{"code":0,"data":{"total":1,"list":[
				{"guid":"fav-1","type":"TV","title":"示例长片",
				 "trim_id":"tt900001","is_favorite":1,"episode_number":0}
			]}}`)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, `{"code":0,"data":[
				{"guid":"play-1","type":"Episode","tv_title":"示例剧集2","title":"逃出火场",
				 "trim_id":null,"season_number":1,"episode_number":1}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// CountUserStates is the log half of library sync: `rk serve` prints the totals the
// routing rules will actually see (favorited / watched), not just what one sync
// wrote. A row whose title the registry does not know still counts: 飞牛 said
// the user favorited it.
func TestCountUserStatesTotals(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 3001, registry.StateAvailable, "示例剧集2")

	// Empty table first: zero counts, never an error (a deployment that has not
	// synced yet is a normal state).
	if counts, err := CountUserStates(ctx, env.newEngine()); err != nil {
		t.Fatalf("CountUserStates on an empty table: %v", err)
	} else if counts != (UserStateCounts{}) {
		t.Fatalf("empty table counts = %+v, want zero", counts)
	}

	engine := env.newEngine()
	server := countTotalsFeiniu(t)
	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok-048"})
	result, err := SyncLibrary(ctx, engine, client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.Records != 2 || result.UserStates != 2 {
		t.Fatalf("sync records=%d user_states=%d, want 2/2", result.Records, result.UserStates)
	}

	counts, err := CountUserStates(ctx, engine)
	if err != nil {
		t.Fatalf("CountUserStates: %v", err)
	}
	if counts.Rows != 2 || counts.Favorited != 1 || counts.Watching != 1 {
		t.Fatalf("counts = %+v, want rows=2 favorited=1 watching=1", counts)
	}
}

// A non-RegistryStore user-state store (a fake in a unit test) cannot be counted;
// the caller must see an error, not a silent zero.
func TestCountUserStatesWithoutRegistryHandle(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	engine := New(env.st, env.rules) // no WithUserStates
	if _, err := CountUserStates(context.Background(), engine); err == nil {
		t.Fatal("CountUserStates without a user-state store returned no error")
	}
	if _, err := CountUserStates(context.Background(), nil); err == nil {
		t.Fatal("CountUserStates(nil engine) returned no error")
	}
}
