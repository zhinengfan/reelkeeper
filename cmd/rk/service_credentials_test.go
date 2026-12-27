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
	"github.com/zhinengfan/reelkeeper/internal/setup"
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
	sync := testRoundLibrarySync(t, path, nil)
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

func TestDeploymentAddressWinsAcrossLibraryChecks(t *testing.T) {
	var oldCalls, scans, checks atomic.Int32
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer old.Close()
	active := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			fmt.Fprint(w, `{"code":0,"data":true}`)
		case "/v/api/v1/mdb/list":
			if r.Header.Get("Authorization") == "test-deployment" {
				checks.Add(1)
			}
			fmt.Fprint(w, `{"code":0,"data":[]}`)
		case "/v/api/v1/mdb/scan/series":
			if r.Header.Get("Authorization") == "test-deployment" {
				scans.Add(1)
			}
			fmt.Fprint(w, `{"code":0,"data":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer active.Close()
	setTestAuthX(t)
	t.Setenv(fntv.BaseEnv, active.URL)
	t.Setenv(fntv.TokenEnv, "test-deployment")
	path := scanTestSources(t, "fntv:\n  base: "+old.URL+"\n  scan_on_ingest: true\n  tv_library_guid: series\n")
	dir := filepath.Dir(path)
	g := &globalOptions{config: dir}
	ctx := context.Background()
	doc := sourceDocument(path)
	if doc == nil {
		t.Fatal("missing sources")
	}
	base, _, err := resolveLibraryBase("", fntv.TokenFromEnv(), g)
	if err != nil || base != active.URL {
		t.Errorf("library sync base %s: %v", base, err)
	}
	if _, err := triggerQueueScan(ctx, g, "series"); err != nil {
		t.Error(err)
	}
	if err := scanAfterSave(dir, doc).Notify(ctx, ""); err != nil {
		t.Error(err)
	}
	probes := connectionChecks(ctx, &setup.Plan{Sources: doc, Vault: config.Credentials{DataDir: dir}}, setup.TestScope{Library: true})
	if len(probes) != 1 || probes[0].State != "ok" {
		t.Errorf("setup: %+v", probes)
	}
	report, err := collectStatus(ctx, statusOptions{dbPath: newStatusTestFixture(t).dbPath, sourcesPath: path})
	if err != nil || report.FNTV.Base != active.URL || !report.FNTV.Reachable {
		t.Errorf("status: %+v %v", report.FNTV, err)
	}
	if oldCalls.Load() != 0 || scans.Load() != 2 || checks.Load() != 1 {
		t.Fatalf("unexpected requests old=%d scans=%d checks=%d", oldCalls.Load(), scans.Load(), checks.Load())
	}
}
