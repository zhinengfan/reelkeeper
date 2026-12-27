package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func emptyConfig(t *testing.T) *rules.Snapshot {
	t.Helper()
	for _, name := range []string{"TMDB_API_KEY", fntv.BaseEnv, fntv.TokenEnv, fntv.AuthXSaltEnv, fntv.AuthXAPIKeyEnv} {
		t.Setenv(name, "")
	}
	s, err := rules.ReadSnapshot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func commitSetup(t *testing.T, base *rules.Snapshot, p *Plan) *rules.Snapshot {
	t.Helper()
	if err := p.Vault.Persist(); err != nil {
		t.Fatal(err)
	}
	rev, err := rules.CommitDocuments(context.Background(), base, p.Updates, "human", func(dir string) error {
		if issues := rules.ValidateDir(dir); rules.HasErrors(issues) {
			t.Fatal(issues)
		}
		_, err := config.LoadSources(filepath.Join(dir, rules.SourcesFile))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Retire(); err != nil {
		t.Fatal(err)
	}
	next, err := rules.ReadSnapshot(base.Dir)
	if err != nil || rev != next.Revision() {
		t.Fatalf("revision did not commit: %v", err)
	}
	return next
}

func TestCredentialLifecycle(t *testing.T) {
	s := emptyConfig(t)
	draft := Draft{
		Metadata:            &Key{APIKey: "mock-meta"},
		Library:             &Library{Base: "https://library.invalid", Token: "mock-user", Salt: "mock-salt", Key: Key{APIKey: "mock-signing"}},
		Indexers:            []Indexer{{ID: "catalog", Driver: "torznab", URL: "https://catalog.invalid", Key: Key{APIKey: "mock-cat"}}},
		Downloaders:         []Downloader{{ID: "device", Driver: "qbittorrent", URL: "http://device.invalid", Username: "mock-login", Password: "mock-pass", SavePath: "/incoming", Category: "fixture"}},
		DefaultDownloaderID: "device",
	}
	p, err := (DownloadOverrides{}).Prepare(s, draft)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range p.Updates {
		if bytes.Contains(v, []byte("mock-")) {
			t.Fatal("secret in configuration")
		}
	}
	d := p.Sources.Downloaders[0]
	if pass, err := p.Vault.Value(d.Scope(), d.Credential, "password", ""); err != nil || pass != "mock-pass" {
		t.Fatal("trial credentials unavailable")
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "credentials")); !os.IsNotExist(err) {
		t.Fatalf("preview wrote credentials: %v", err)
	}
	next := commitSetup(t, s, p)
	disk := config.Credentials{DataDir: s.Dir}
	if _, err := disk.Value("other", d.Credential, "username", ""); err == nil {
		t.Fatal("credential crossed scope")
	}
	draft = Draft{Downloaders: draft.Downloaders}
	draft.Downloaders[0].Password = "mock-rotated"
	draft.Downloaders[0].Username = ""
	rotated, err := (DownloadOverrides{}).Prepare(next, draft)
	if err != nil {
		t.Fatal(err)
	}
	fresh := commitSetup(t, next, rotated)
	if _, err := disk.Value(d.Scope(), d.Credential, "password", ""); err == nil {
		t.Fatal("retired credential is readable")
	}
	renewed := rotated.Sources.Downloaders[0]
	if user, err := disk.Value(d.Scope(), renewed.Credential, "username", ""); err != nil || user != "mock-login" {
		t.Fatal("rotation lost the user")
	}
	draft.Downloaders[0].URL = "https://other.invalid"
	if _, err := (DownloadOverrides{}).Prepare(fresh, draft); !errors.Is(err, ErrIdentity) {
		t.Fatal(err)
	}
	draft.Downloaders[0].URL = d.URL
	draft.Downloaders[0].Revoke = true
	draft.Downloaders[0].Password = ""
	revoked, err := (DownloadOverrides{}).Prepare(fresh, draft)
	if err != nil {
		t.Fatal(err)
	}
	commitSetup(t, fresh, revoked)
	if _, err := disk.Value(d.Scope(), renewed.Credential, "password", ""); err == nil {
		t.Fatal("revocation left a usable secret")
	}
}

func TestManagedAndUntrustedSettings(t *testing.T) {
	s := emptyConfig(t)
	t.Setenv("TMDB_API_KEY", "injected")
	t.Setenv(fntv.TokenEnv, "injected")
	for _, draft := range []Draft{
		{Metadata: &Key{APIKey: "replacement"}},
		{Metadata: &Key{Revoke: true}},
		{Library: &Library{Base: "https://other.invalid", Sync: true}},
	} {
		if _, err := (DownloadOverrides{}).Prepare(s, draft); !errors.Is(err, ErrManaged) {
			t.Fatal(err)
		}
	}
	for _, draft := range []Draft{
		{MediaRoot: "/"},
		{MediaRoot: "/${ENVIRONMENT}"},
		{ServeURL: "https://portal.invalid/?x=y"},
		{CMS: []CMS{{ID: "new", Name: "unknown", URL: "https://${ADDRESS}.invalid"}}},
		{Schedule: &Schedule{PlanSeconds: -1}},
		{Schedule: &Schedule{SyncSeconds: 1 << 60}},
		{Saving: &Saving{Follow: true, Kinds: []string{"pan"}}},
		{Match: &FavoriteMatch{ID: "selection", TMDBID: 123}},
	} {
		if _, err := (DownloadOverrides{}).Prepare(s, draft); err == nil {
			t.Fatal("unsafe draft accepted")
		}
	}
}

func TestFavoriteDoesNotEnableOtherGrants(t *testing.T) {
	s := emptyConfig(t)
	orig := map[string]string{
		rules.SourcesFile: "# source note\ncustom: untouched\nplayback:\n  budget: 10s # preserved\n",
		rules.RulesFile:   "routing:\n  - when: {origin: CN}\n    action: stream\n  - when: {origin: KR} # region\n    prefer: [cms, bt]\n  - action: download\n    prefer: [bt]\n",
	}
	for name, body := range orig {
		if err := os.WriteFile(filepath.Join(s.Dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := rules.ReadSnapshot(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	d := Draft{MediaRoot: "/library", Schedule: &Schedule{Enabled: true, PlanSeconds: 90}, Saving: &Saving{Follow: true, Seasons: []int{2}, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p", Packs: true}}
	p, err := (DownloadOverrides{}).Prepare(s, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.ChangedRules) != 2 || len(p.ProtectedRules) != 1 {
		t.Fatalf("conflicts: %v %v", p.ChangedRules, p.ProtectedRules)
	}
	next := commitSetup(t, s, p)
	for _, text := range []string{"# source note", "custom: untouched", "# preserved"} {
		if !strings.Contains(string(next.Files[rules.SourcesFile]), text) {
			t.Fatal("lost unedited data")
		}
	}
	if !strings.Contains(string(next.Files[rules.RulesFile]), "# region") {
		t.Fatal("lost rule comment")
	}
	engine, err := rules.Load(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	origin := "KR"
	title := &registry.Title{Origin: &origin}
	if engine.RouteFor(title, true, rules.RouteAuto).Download || engine.RouteFor(title, true, rules.RouteSave).Download || engine.RouteFor(title, true, rules.RouteManual).Download || !engine.RouteFor(title, true, rules.RouteFavorite).Download {
		t.Fatal("save grant leaked or was shadowed by playback")
	}
	origin = "CN"
	if engine.RouteFor(title, true, rules.RouteFavorite).Download {
		t.Fatal("explicit prohibition bypassed")
	}
	again, err := (DownloadOverrides{}).Prepare(next, d)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := next.With(again.Updates)
	if err != nil || repeated.Revision() != next.Revision() {
		t.Fatalf("non-repeatable publication: %v", err)
	}
}

func TestReadSavingHonorsManagedIntent(t *testing.T) {
	for _, tc := range []struct {
		name, routing string
		want          bool
	}{
		{"disabled", "managed_by: setup, purpose: save, grant: intent, action: stream", false},
		{"enabled", "managed_by: setup, purpose: save, grant: intent, action: download, prefer: [bt]", true},
		{"legacy", "action: download, prefer: [bt]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte("download: {auto: true, kinds: [bt], auto_grants: [intent]}\nrouting: [{" + tc.routing + "}]\n")
			s, err := ReadSaving(raw)
			if err != nil || s.Intent != tc.want {
				t.Fatalf("intent=%t, want %t: %v", s.Intent, tc.want, err)
			}
		})
	}
}

func TestAutomationGrantFilter(t *testing.T) {
	s := emptyConfig(t)
	raw := []byte("download: {auto: true, kinds: [bt], auto_grants: [follow_favorite]}\nrouting: [{action: download, prefer: [bt]}]\n")
	if err := os.WriteFile(filepath.Join(s.Dir, rules.RulesFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	engine, err := rules.Load(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	title := &registry.Title{}
	if engine.RouteFor(title, true, rules.RouteSave).Download || !engine.RouteFor(title, true, rules.RouteManual).Download {
		t.Fatal("legacy intent silently enabled")
	}
}

func TestLibraryScanRequiresExplicitTarget(t *testing.T) {
	base := emptyConfig(t)
	lib := Library{Base: "https://library.invalid"}
	value := "../other"
	lib.ScanLibrary = &value
	if _, err := (DownloadOverrides{}).Prepare(base, Draft{Library: &lib}); err == nil {
		t.Fatal("accepted an invalid scan target")
	}
	value = "shows"
	p, err := (DownloadOverrides{}).Prepare(base, Draft{Library: &lib})
	if err != nil {
		t.Fatal(err)
	}
	base = commitSetup(t, base, p)
	view, err := (DownloadOverrides{}).ReadView(base)
	if err != nil || view.Draft.Library == nil || view.Draft.Library.ScanLibrary == nil || *view.Draft.Library.ScanLibrary != value {
		t.Fatal("scan target missing", err)
	}
	lib.Revoke = true
	p, err = (DownloadOverrides{}).Prepare(base, Draft{Library: &lib})
	if err != nil || p.Sources.FNTv.ScanOnIngest {
		t.Fatal("scan survived credential revocation", err)
	}
}

func TestIncompleteSetupRequiresValidCorrection(t *testing.T) {
	base := emptyConfig(t)
	base.Files[rules.SourcesFile] = []byte("cms:\n  - key: unfinished\n")
	if _, err := (DownloadOverrides{}).Prepare(base, Draft{MediaRoot: t.TempDir()}); !errors.Is(err, ErrInvalid) {
		t.Fatal("published a partial correction", err)
	}
	p, err := (DownloadOverrides{}).Prepare(base, Draft{CMS: []CMS{{ID: "unfinished", Name: "Local", URL: "https://media.invalid/api/"}}})
	if err != nil || len(p.Sources.CMS) != 1 || !p.Sources.CMS[0].Alive {
		t.Fatal("failed to repair incomplete site", err)
	}
	base.Files[rules.SourcesFile] = []byte("cms: [")
	if _, err := (DownloadOverrides{}).Prepare(base, Draft{}); err == nil {
		t.Fatal("malformed document accepted")
	}
}

func TestDeploymentLibraryPreservesPrivateServer(t *testing.T) {
	prior := emptyConfig(t)
	original := Library{Base: "https://home.invalid", Token: "first-session", Sync: true}
	first, err := (DownloadOverrides{}).Prepare(prior, Draft{Library: &original})
	if err != nil {
		t.Fatal(err)
	}
	saved := commitSetup(t, prior, first)
	t.Setenv(fntv.BaseEnv, "https://active.invalid/")
	t.Setenv(fntv.TokenEnv, "test-env")
	view, err := (DownloadOverrides{}).ReadView(saved)
	if err != nil || view.Draft.Library == nil || view.Draft.Library.Base != fntv.BaseFromEnv() || len(view.Configured) > 0 {
		t.Fatalf("active view %+v error %v", view, err)
	}
	for _, lib := range []Library{
		{Base: original.Base}, {Base: fntv.BaseFromEnv(), Key: Key{Revoke: true}}, {Base: fntv.BaseFromEnv(), Salt: "replacement"},
	} {
		if _, err := (DownloadOverrides{}).Prepare(saved, Draft{Library: &lib}); !errors.Is(err, ErrManaged) {
			t.Errorf("expected managed address: %v", err)
		}
	}
	draft := Draft{Library: view.Draft.Library, MediaRoot: "/data/media"}
	plan, err := (DownloadOverrides{}).Prepare(saved, draft)
	if err != nil {
		t.Fatal(err)
	}
	next := commitSetup(t, saved, plan)
	if bytes.Contains(next.Files[rules.SourcesFile], []byte("active.invalid")) {
		t.Fatal("overwrote private server")
	}
	t.Setenv(fntv.BaseEnv, "")
	t.Setenv(fntv.TokenEnv, "")
	view, err = (DownloadOverrides{}).ReadView(next)
	if err != nil || view.Draft.Library == nil || view.Draft.Library.Base != original.Base || len(view.Configured) != 1 || view.Configured[0] != "library.token" {
		t.Fatalf("private settings lost %+v %v", view, err)
	}
}

func TestDeploymentLibraryCanEnableSyncOnFirstInstall(t *testing.T) {
	first := emptyConfig(t)
	t.Setenv(fntv.BaseEnv, "https://library.invalid/")
	t.Setenv(fntv.TokenEnv, "test-env")
	lib := &Library{Base: "https://library.invalid", Sync: true}
	p, err := (DownloadOverrides{}).Prepare(first, Draft{Library: lib})
	if err != nil || !p.Sources.SyncUserStateEnabled() || p.Sources.FNTv.Base != "" || p.Sources.FNTv.Credential != "" {
		t.Fatalf("cannot use injected credentials: %v", err)
	}
}

func TestLegacyBTRequiresOfflineUpgrade(t *testing.T) {
	base := emptyConfig(t)
	base.Files[rules.SourcesFile] = []byte(`bt:
  - key: origin
    url: https://index.invalid
    downloader:
      kind: qbittorrent
      url: https://download.invalid
      save_path: /data/incoming
      category: series
`)
	for _, draft := range []Draft{
		{DefaultDownloaderID: "other"},
		{Indexers: []Indexer{{ID: "other"}}},
		{Downloaders: []Downloader{{ID: "other"}}},
	} {
		if _, err := (DownloadOverrides{}).Prepare(base, draft); !errors.Is(err, ErrLegacy) {
			t.Fatalf("online change to legacy target: %v", err)
		}
	}
	p, err := (DownloadOverrides{}).Prepare(base, Draft{MediaRoot: t.TempDir()})
	if err != nil || len(p.Sources.BT) != 1 || p.Sources.BT[0].Key != "origin" || len(p.Sources.Downloaders) != 0 {
		t.Fatalf("unrelated change altered the legacy target: %v", err)
	}
}

func TestManagedDownloadDefaults(t *testing.T) {
	for _, tc := range []struct {
		o              DownloadOverrides
		path, category string
	}{
		{DownloadOverrides{SavePath: "/shared"}, "/shared", "series"},
		{DownloadOverrides{Category: "shared"}, "/saved", "shared"},
	} {
		d := Downloader{ID: "home", URL: "https://client.invalid", Driver: "transmission", SavePath: "/saved", Category: "series"}
		if tc.o.SavePath != "" {
			d.SavePath = ""
		}
		if tc.o.Category != "" {
			d.Category = ""
		}
		base := emptyConfig(t)
		plan, err := tc.o.Prepare(base, Draft{Downloaders: []Downloader{d}, DefaultDownloaderID: d.ID})
		if err != nil {
			t.Fatal(err)
		}
		next, err := base.With(plan.Updates)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range []DownloadOverrides{tc.o, {}} {
			view, err := o.ReadView(next)
			if err != nil || len(view.Draft.Downloaders) != 1 {
				t.Fatal("missing downloader", err)
			}
			if got := view.Draft.Downloaders[0]; got.Category != tc.category || got.SavePath != tc.path {
				t.Fatalf("wrong defaults %+v", got)
			}
		}
	}
}

func TestDeploymentLibraryRetiresOnlyAtOriginalEndpoint(t *testing.T) {
	s := emptyConfig(t)
	const base = "https://screen.example/library"
	t.Setenv(fntv.BaseEnv, base)
	o := DownloadOverrides{}
	lib := Library{Sync: true, Token: "fixture-user", Salt: "fixture-salt", Key: Key{APIKey: "fixture-signing"}}
	p, err := o.Prepare(s, Draft{Library: &lib})
	if err != nil {
		t.Fatal(err)
	}
	s = commitSetup(t, s, p)
	original := p.Sources.FNTv.Credential
	t.Setenv(fntv.BaseEnv, "https://elsewhere.example")
	lib.Base = fntv.BaseFromEnv()
	for _, edit := range []Library{lib, {Key: Key{Revoke: true}}, {Base: lib.Base, Token: "replacement", Sync: true}} {
		if _, err := o.Prepare(s, Draft{Library: &edit}); err == nil {
			t.Error("permitted a credential change under a different deployment address")
		}
	}
	t.Setenv(fntv.BaseEnv, "https://SCREEN.example/library/")
	view, err := o.ReadView(s)
	if err != nil || len(view.Configured) != 3 {
		t.Fatal("equivalent deployment address lost the saved login", err)
	}
	view.Draft.Library.Token = "renewed"
	p, err = o.Prepare(s, Draft{Library: view.Draft.Library})
	if err != nil {
		t.Fatal(err)
	}
	s = commitSetup(t, s, p)
	if p.Sources.FNTv.Base != "" || p.Sources.FNTv.Credential == original {
		t.Fatal("rotation persisted an environment address or reused the old credential")
	}
	vault := config.Credentials{DataDir: s.Dir}
	scope := config.FNTVConfig{Base: base}.Scope()
	for field, want := range map[string]string{"token": "renewed", "salt": lib.Salt, "api_key": lib.APIKey} {
		if got, err := vault.Value(scope, p.Sources.FNTv.Credential, field, ""); err != nil || got != want {
			t.Fatal("partial update lost a library credential", field)
		}
	}
	t.Setenv(fntv.BaseEnv, base)
	p, err = o.Prepare(s, Draft{Library: &Library{Key: Key{Revoke: true}}})
	if err != nil {
		t.Fatal(err)
	}
	commitSetup(t, s, p)
	if files, err := os.ReadDir(filepath.Join(s.Dir, "credentials")); err != nil || len(files) != 0 {
		t.Fatal("revocation left old library credentials on disk")
	}
}
