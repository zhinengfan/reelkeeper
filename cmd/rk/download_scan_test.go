package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

func TestScanAfterSaveIsOptInAndScoped(t *testing.T) {
	setTestAuthX(t)
	t.Setenv("FNTV_BASE", "")
	t.Setenv(fntv.TokenEnv, "fixture")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v/api/v1/mdb/scan/shows" {
			t.Errorf("unexpected library scan: %s %s", r.Method, r.URL.Path)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":true}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	doc := &config.Sources{FNTv: config.FNTVConfig{Base: server.URL, TVLibraryGUID: "shows"}}
	if scanAfterSave(dir, doc) != nil {
		t.Fatal("a legacy library GUID alone enabled scanning")
	}
	doc.FNTv.ScanOnIngest = true
	ctx := context.Background()
	failed := scanAfterSave(dir, doc)
	for i := 0; i < 3; i++ {
		if failed.Notify(ctx, "movie") == nil {
			t.Fatal("scan failure lost")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("failed server got %d requests", calls.Load())
	}
	if err := scanAfterSave(dir, doc).Notify(ctx, "movie"); err != nil || calls.Load() != 2 {
		t.Fatalf("retry got %d requests: %v", calls.Load(), err)
	}
	t.Setenv(fntv.TokenEnv, "")
	if scanAfterSave(dir, doc).Notify(ctx, "movie") == nil || calls.Load() != 2 {
		t.Fatal("scan without credentials")
	}
}
