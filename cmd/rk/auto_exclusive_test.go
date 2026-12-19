package main

// The reconcile rebuild uses autoMaterializer in exclusive
// mode. It must never replace a file that already occupies the canonical strm
// path, must treat a dangling symlink as occupied, and must still write the free
// episodes of a mixed request.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func exclusiveTestSetup(t *testing.T) (mediaRoot string, title *registry.Title, sources []registry.Source, dir string) {
	t.Helper()
	mediaRoot = t.TempDir()
	year := 2022
	name := "独占剧"
	title = &registry.Title{TMDBID: 6101, MediaType: "tv", NameZH: &name, Year: &year}
	dir = filepath.Join(mediaRoot, "tv", "独占剧 (2022)")
	for episode := 1; episode <= 2; episode++ {
		season, number := 1, episode
		locator := "siteA|42"
		sources = append(sources, registry.Source{
			TMDBID: &title.TMDBID, Season: &season, Episode: &number,
			Kind: stringPointerForTest("cms"), Locator: &locator,
			Alive: boolPointerForTest(true),
		})
	}
	return mediaRoot, title, sources, dir
}

func TestAutoMaterializerExclusiveProtectsOccupiedEpisodes(t *testing.T) {
	ctx := context.Background()
	mediaRoot, title, sources, dir := exclusiveTestSetup(t)
	materializer := &autoMaterializer{
		mediaRoot:       mediaRoot,
		serveURL:        writeSetting{Value: "http://rk.test:7570", Valid: true},
		exclusiveCreate: true,
	}
	occupied := filepath.Join(dir, "独占剧 S01E02.strm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(occupied, []byte("USER FILE"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := materializer.Materialize(ctx, lifecycle.MaterializeRequest{
		Title: title, Sources: sources,
		Episodes: []lifecycle.EpisodeRef{{Season: 1, Episode: 1}, {Season: 1, Episode: 2}},
	})
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	if len(result.Artifacts) != 1 || len(result.Refused) != 1 {
		t.Fatalf("result = %+v, want one written and one refused", result)
	}
	if result.Refused[0].Episode.Episode != 2 || !strings.Contains(result.Refused[0].Reason, "refusing to overwrite") {
		t.Fatalf("refusal = %+v", result.Refused[0])
	}
	if body, err := os.ReadFile(occupied); err != nil || string(body) != "USER FILE" {
		t.Fatalf("occupied file changed: %q (err=%v)", body, err)
	}
	written, err := os.ReadFile(filepath.Join(dir, "独占剧 S01E01.strm"))
	if err != nil {
		t.Fatalf("free episode not written: %v", err)
	}
	if !strings.Contains(string(written), "tmdb=6101") || !strings.Contains(string(written), "ep=1") {
		t.Fatalf("written strm = %q, want the stable address", written)
	}
	if !strings.Contains(result.Detail, "refused 1") {
		t.Fatalf("detail = %q, want the refusal count", result.Detail)
	}

	// All requested paths occupied: nothing written is a failure, never success.
	allOccupied := filepath.Join(dir, "独占剧 S01E01.strm")
	if err := os.WriteFile(allOccupied, []byte("ANOTHER USER FILE"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err = materializer.Materialize(ctx, lifecycle.MaterializeRequest{
		Title: title, Sources: sources[:1],
		Episodes: []lifecycle.EpisodeRef{{Season: 1, Episode: 1}},
	})
	if err == nil {
		t.Fatal("Materialize reported success after writing nothing")
	}
	if len(result.Artifacts) != 0 || len(result.Refused) != 1 {
		t.Fatalf("result = %+v, want a refusal and no artifact", result)
	}
	if body, _ := os.ReadFile(allOccupied); string(body) != "ANOTHER USER FILE" {
		t.Fatalf("existing file changed: %q", body)
	}
}

func TestAutoMaterializerExclusiveProtectsDanglingLink(t *testing.T) {
	ctx := context.Background()
	mediaRoot, title, sources, dir := exclusiveTestSetup(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "独占剧 S01E01.strm")
	if err := os.Symlink(filepath.Join(dir, "gone"), link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	materializer := &autoMaterializer{
		mediaRoot:       mediaRoot,
		serveURL:        writeSetting{Value: "http://rk.test:7570", Valid: true},
		exclusiveCreate: true,
	}
	_, err := materializer.Materialize(ctx, lifecycle.MaterializeRequest{
		Title: title, Sources: sources[:1], Episodes: []lifecycle.EpisodeRef{{Season: 1, Episode: 1}},
	})
	if err == nil {
		t.Fatal("Materialize replaced a dangling symlink")
	}
	if target, readErr := os.Readlink(link); readErr != nil || !strings.HasSuffix(target, "gone") {
		t.Fatalf("dangling link changed: %q (err=%v)", target, readErr)
	}
}

func TestAutoMaterializerExclusiveRefusesParentSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	mediaRoot := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{mediaRoot, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(mediaRoot, "tv")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	year := 2022
	name := "逃逸剧"
	title := &registry.Title{TMDBID: 6201, MediaType: "tv", NameZH: &name, Year: &year}
	season, number := 1, 1
	locator := "siteA|42"
	sources := []registry.Source{{
		TMDBID: &title.TMDBID, Season: &season, Episode: &number,
		Kind: stringPointerForTest("cms"), Locator: &locator, Alive: boolPointerForTest(true),
	}}
	materializer := &autoMaterializer{
		mediaRoot:       mediaRoot,
		serveURL:        writeSetting{Value: "http://rk.test:7570", Valid: true},
		exclusiveCreate: true,
	}
	_, err := materializer.Materialize(ctx, lifecycle.MaterializeRequest{
		Title: title, Sources: sources, Episodes: []lifecycle.EpisodeRef{{Season: 1, Episode: 1}},
	})
	if err == nil {
		t.Fatal("exclusive materialize followed a parent symlink out of media_root")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "逃逸剧 (2022)", "逃逸剧 S01E01.strm")); !os.IsNotExist(statErr) {
		t.Fatalf("file was written outside media_root: %v", statErr)
	}
}

// swapVerifier simulates the slow write-time L1 check: it runs a callback while
// the materializer is between "about to write" and "writing", then reports
// success. The publish must still be refused if the root changed meanwhile.
type swapVerifier struct {
	once sync.Once
	swap func()
}

func (v *swapVerifier) Verify(_ context.Context, _ int64, _ string, _ int64, _, _ int) (time.Duration, error) {
	v.once.Do(v.swap)
	return time.Millisecond, nil
}

func (v *swapVerifier) VerifyStable(_ context.Context, _ *registry.Title, _, _ int) (time.Duration, error) {
	v.once.Do(v.swap)
	return time.Millisecond, nil
}

// TestAutoMaterializerExclusiveStopsWhenRootSwappedDuringL1 is the deterministic
// race test: the mount is replaced while the L1 callback runs. The planned guard
// (created before the call) must stop the publish after L1, so neither the old
// directory nor the replacement receives a file.
func TestAutoMaterializerExclusiveStopsWhenRootSwappedDuringL1(t *testing.T) {
	for _, tc := range []struct {
		name      string
		useLink   bool
		swapSetup func(t *testing.T, base string) (mediaRoot string, swap func(), oldPath func(string) string, candidate func(string) string)
	}{
		{
			name: "real root",
			swapSetup: func(t *testing.T, base string) (string, func(), func(string) string, func(string) string) {
				root := filepath.Join(base, "media")
				if err := os.MkdirAll(root, 0o755); err != nil {
					t.Fatal(err)
				}
				moved := root + ".old"
				swap := func() {
					if err := os.Rename(root, moved); err != nil {
						t.Fatalf("rename root: %v", err)
					}
					if err := os.Mkdir(root, 0o755); err != nil {
						t.Fatalf("recreate root: %v", err)
					}
				}
				candidate := func(string) string {
					return filepath.Join(root, "tv", "交换剧 (2022)", "交换剧 S01E01.strm")
				}
				oldPath := func(string) string {
					return filepath.Join(moved, "tv", "交换剧 (2022)", "交换剧 S01E01.strm")
				}
				return root, swap, oldPath, candidate
			},
		},
		{
			name:    "symlinked root target",
			useLink: true,
			swapSetup: func(t *testing.T, base string) (string, func(), func(string) string, func(string) string) {
				realRoot := filepath.Join(base, "real")
				linkRoot := filepath.Join(base, "media")
				if err := os.MkdirAll(realRoot, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(realRoot, linkRoot); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
				moved := realRoot + ".old"
				swap := func() {
					if err := os.Rename(realRoot, moved); err != nil {
						t.Fatalf("rename root target: %v", err)
					}
					if err := os.Mkdir(realRoot, 0o755); err != nil {
						t.Fatalf("recreate root target: %v", err)
					}
				}
				candidate := func(string) string {
					return filepath.Join(linkRoot, "tv", "交换剧 (2022)", "交换剧 S01E01.strm")
				}
				oldPath := func(string) string {
					return filepath.Join(moved, "tv", "交换剧 (2022)", "交换剧 S01E01.strm")
				}
				return linkRoot, swap, oldPath, candidate
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			base := t.TempDir()
			mediaRoot, swap, oldPath, candidateFn := tc.swapSetup(t, base)
			guard, err := libraryfile.NewRootGuard(mediaRoot)
			if err != nil {
				t.Fatalf("NewRootGuard: %v", err)
			}
			year := 2022
			name := "交换剧"
			title := &registry.Title{TMDBID: 6301, MediaType: "tv", NameZH: &name, Year: &year}
			season, number := 1, 1
			locator := "siteA|42"
			sources := []registry.Source{{
				TMDBID: &title.TMDBID, Season: &season, Episode: &number,
				Kind: stringPointerForTest("cms"), Locator: &locator, Alive: boolPointerForTest(true),
			}}
			materializer := &autoMaterializer{
				mediaRoot:       mediaRoot,
				serveURL:        writeSetting{Value: "http://legacy-host-7.example:7570", Valid: true},
				exclusiveCreate: true,
				rootGuard:       guard,
				verifier:        &swapVerifier{swap: swap},
			}
			result, err := materializer.Materialize(ctx, lifecycle.MaterializeRequest{
				Title: title, Sources: sources, Episodes: []lifecycle.EpisodeRef{{Season: 1, Episode: 1}},
			})
			if !errors.Is(err, libraryfile.ErrRootChanged) {
				t.Fatalf("Materialize err = %v, want ErrRootChanged", err)
			}
			if result == nil || len(result.Artifacts) != 0 {
				t.Fatalf("result = %+v, want no artifact", result)
			}
			assertNoPath(t, candidateFn(base))
			assertNoPath(t, oldPath(base))
			assertNoTempStrm(t, mediaRoot)
		})
	}
}

// TestMaterializeEpisodesRegistersNothingWhenRootSwappedDuringL1 checks the
// registry half: the materializer error happens before writeArtifacts, so no
// artifact row is inserted and the missing evidence survives.
func TestMaterializeEpisodesRegistersNothingWhenRootSwappedDuringL1(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mediaRoot := filepath.Join(dir, "media")
	if err := os.MkdirAll(mediaRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	aux, err := lifecycle.OpenRegistry(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	defer aux.Close()

	now := time.Now().Unix()
	name, year := "登记剧", 2022
	tmdbID := int64(6401)
	title := &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, Year: &year,
		State: registry.StateAvailable, DiscoveredAt: &now, UpdatedAt: &now,
	}
	if err := st.CreateTitle(ctx, title); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	season, number, priority := 1, 1, 10
	locator := "siteA|42"
	if _, err := st.UpsertSource(ctx, &registry.Source{
		TMDBID: &tmdbID, Season: &season, Episode: &number,
		Kind: stringPointerForTest("cms"), Locator: &locator,
		Alive: boolPointerForTest(true), Priority: &priority,
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}

	guard, err := libraryfile.NewRootGuard(mediaRoot)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	moved := mediaRoot + ".old"
	swap := func() {
		if err := os.Rename(mediaRoot, moved); err != nil {
			t.Fatalf("rename root: %v", err)
		}
		if err := os.Mkdir(mediaRoot, 0o755); err != nil {
			t.Fatalf("recreate root: %v", err)
		}
	}
	materializer := &autoMaterializer{
		mediaRoot:       mediaRoot,
		serveURL:        writeSetting{Value: "http://legacy-host-7.example:7570", Valid: true},
		exclusiveCreate: true,
		rootGuard:       guard,
		verifier:        &swapVerifier{swap: swap},
	}
	engine := lifecycle.New(st, nil,
		lifecycle.WithSourceRows(aux),
		lifecycle.WithArtifacts(aux),
		lifecycle.WithMaterializer(materializer),
	)
	_, err = engine.MaterializeEpisodes(ctx, title, []lifecycle.EpisodeRef{{Season: 1, Episode: 1}})
	if !errors.Is(err, libraryfile.ErrRootChanged) {
		t.Fatalf("MaterializeEpisodes err = %v, want ErrRootChanged", err)
	}
	rows, listErr := st.ListArtifacts(ctx, 0)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(rows) != 0 {
		t.Fatalf("artifact rows = %+v, want none after the root swap", rows)
	}
	assertNoPath(t, filepath.Join(mediaRoot, "tv", "登记剧 (2022)", "登记剧 S01E01.strm"))
	assertNoPath(t, filepath.Join(moved, "tv", "登记剧 (2022)", "登记剧 S01E01.strm"))
}

func assertNoTempStrm(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ".rk-strm-") {
			t.Fatalf("leftover temp strm: %s", path)
		}
		return nil
	})
}

func assertNoPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected file at %q: %v", path, err)
	}
}

func TestSecondPublishStopsAfterRootChange(t *testing.T) {
	root, title, sources, dir := exclusiveTestSetup(t)
	guard, err := libraryfile.NewRootGuard(root)
	if err != nil {
		t.Fatal(err)
	}
	m := &autoMaterializer{mediaRoot: root, exclusiveCreate: true, rootGuard: guard, serveURL: writeSetting{Value: "http://rk.test:7570", Valid: true}}
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: title.TMDBID, Season: 1, Episode: 1}); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(t.TempDir(), "old")
	result, err := m.Materialize(ctx, lifecycle.MaterializeRequest{
		Title: title, Sources: sources, Episodes: []lifecycle.EpisodeRef{{Season: 1, Episode: 1}, {Season: 1, Episode: 2}},
		Register: func(a registry.Artifact) error {
			if _, err := st.RegisterMaterialized(ctx, &a); err != nil {
				return err
			}
			if err := os.Rename(root, moved); err != nil {
				return err
			}
			return os.Mkdir(root, 0755)
		},
	})
	if !errors.Is(err, libraryfile.ErrRootChanged) || result.Failed == nil || result.Failed.Episode != 2 {
		t.Fatalf("%+v %v", result, err)
	}
	rows, err := st.ListArtifacts(ctx, 0)
	if err != nil || len(rows) != 1 || *rows[0].Episode != 1 {
		t.Fatalf("%+v %v", rows, err)
	}
	first, err := st.GetEpisode(ctx, title.TMDBID, 1, 1)
	if err != nil || first.State == nil || *first.State != "materialized" {
		t.Fatalf("%+v %v", first, err)
	}
	assertNoPath(t, filepath.Join(dir, "独占剧 S01E02.strm"))
	assertNoPath(t, filepath.Join(moved, "tv", filepath.Base(dir), "独占剧 S01E02.strm"))
}

func TestAutoDiscoveryProtectsUnregisteredFile(t *testing.T) {
	root, title, sources, dir := exclusiveTestSetup(t)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "独占剧 S01E01.strm")
	if err := os.WriteFile(path, []byte("用户文件"), 0600); err != nil {
		t.Fatal(err)
	}
	m := autoMaterializer{mediaRoot: root, serveURL: writeSetting{Value: "http://rk.test:7570", Valid: true}}
	result, err := m.Materialize(context.Background(), lifecycle.MaterializeRequest{Title: title, Sources: sources, Episodes: []lifecycle.EpisodeRef{{Season: 1, Episode: 1}, {Season: 1, Episode: 2}}})
	if err != nil || len(result.Artifacts) != 1 || len(result.Refused) != 1 {
		t.Fatal(result, err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "用户文件" {
		t.Fatal(string(body), err)
	}
}
