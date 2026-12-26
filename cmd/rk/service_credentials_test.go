package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

func TestCredentialsSharedBySyncScanAndDiscovery(t *testing.T) {
	for _, key := range []string{fntv.BaseEnv, fntv.TokenEnv, fntv.AuthXSaltEnv, fntv.AuthXAPIKeyEnv, "TMDB_API_KEY"} {
		t.Setenv(key, "")
	}
	dir := t.TempDir()
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer other.Close()
	var signed atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), "fixture-ticket") && r.Header.Get("Authx") != "" {
			signed.Add(1)
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	vault := config.Credentials{DataDir: dir}
	account := config.FNTVConfig{Base: origin.URL}
	ref, err := vault.Save(account.Scope(), map[string]string{"token": "fixture-ticket", "salt": "sample", "api_key": "sample"})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := vault.Save("tmdb", map[string]string{"api_key": "metadata-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sources.yaml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("fntv:\n  base: %s\n  credential_ref: %s\ntmdb_credential: %s\n", origin.URL, ref, meta)), 0600); err != nil {
		t.Fatal(err)
	}
	sync := newRoundLibrarySync(path, nil)
	if sync.skipReason != "" || sync.client == nil || sync.client.SigningError() != nil {
		t.Fatalf("sync unavailable %s", sync.skipReason)
	}
	g := &globalOptions{config: dir}
	if _, err := triggerQueueScan(context.Background(), g, "lib"); err == nil || leaked.Load() != 0 || signed.Load() != 1 {
		t.Fatalf("scan should contact only the configured server with a signature. signed=%d cross-site=%d err=%v", signed.Load(), leaked.Load(), err)
	}
	if _, err := scanSettings(path, other.URL); err == nil {
		t.Fatal("new endpoint inherited credential")
	}
	if metadataConfig(g, "").APIKey != "metadata-fixture" || metadataConfig(g, other.URL).APIKey != "" {
		t.Fatal("metadata key lost or forwarded")
	}
	t.Setenv(fntv.TokenEnv, "injected")
	cfg, err := scanSettings(path, origin.URL)
	if err != nil || cfg.Token != "injected" {
		t.Fatal("deployment did not override panel")
	}
}
