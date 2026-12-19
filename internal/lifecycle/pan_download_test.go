package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// transferPermitRules is the explicit disk-landing permission the pan tests need:
// without both halves (download.auto + download.kinds here, action: download +
// prefer in the rule) an automated round only streams and never downloads.
const transferPermitRules = `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
lifecycle:
  prune:
    enabled: false
`

// seedSource records one source row for the lifecycle tests.
func (env *testEnv) seedSource(t *testing.T, tmdbID int64, kind, locator string, priority int) {
	t.Helper()
	source := &registry.Source{
		TMDBID: int64Ptr(tmdbID), Kind: stringPtr(kind), Locator: stringPtr(locator),
		Alive: boolPtr(true), Priority: intPtr(priority),
	}
	if _, err := env.st.UpsertSource(context.Background(), source); err != nil {
		t.Fatalf("UpsertSource(%s): %v", kind, err)
	}
}

// TestSourcedPanSourceDownloadsToMP4: a pan source is
// handed to the downloader and the recorded artifact is a real mp4 file, not a
// strm, and the CMS materializer is never invoked.
func TestSourcedPanSourceDownloadsToMP4(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 801, registry.StateSourced, "网盘剧")
	const locator = "/mnt/example-drive/网盘剧 (2024)"
	env.seedSource(t, 801, "pan", locator, 10)

	var got DownloadRequest
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, req DownloadRequest) (*DownloadResult, error) {
			got = req
			// A downloader that honours DeleteAfterCopy would delete here; the
			// engine must ask for no deletion, so the cloud copy survives a failed
			// registration.
			deleted := 0
			if req.DeleteAfterCopy {
				deleted = 12
			}
			return &DownloadResult{
				Files: []registry.Artifact{{
					Path:    stringPtr("/srv/reelkeeper/media/tv/网盘剧 (2024)/网盘剧 S01E01.mp4"),
					Kind:    stringPtr("mp4"),
					Season:  intPtr(1),
					Episode: intPtr(1),
				}},
				Bytes:   3 << 30,
				Deleted: deleted,
			}, nil
		})),
		WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
			t.Fatal("materializer must not run for a pan source; pan is a download source")
			return nil, nil
		})),
	)

	step, err := engine.Advance(ctx, 801)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionMaterialize || step.To != registry.StateMaterialized {
		t.Fatalf("step = %+v, want materialize → Materialized", step)
	}
	if env.state(t, 801) != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", env.state(t, 801))
	}

	if got.MountPath != locator {
		t.Fatalf("download MountPath = %q, want the pan locator %q", got.MountPath, locator)
	}
	if got.Title == nil || got.Title.TMDBID != 801 {
		t.Fatalf("download Title = %+v, want title 801", got.Title)
	}
	// deletion is not part of this round. The copy is only reproducible
	// once the artifact rows exist, and the pan-handoff task owns trusted cleanup.
	if got.DeleteAfterCopy {
		t.Fatal("the engine must not ask the downloader to delete the cloud copy before the artifact rows exist")
	}
	if !strings.Contains(step.Detail, "staging retained") {
		t.Fatalf("detail does not report that the source was retained: %s", step.Detail)
	}
	if strings.Contains(step.Detail, "deleted=12") || strings.Contains(step.Detail, "deleted=1") {
		t.Fatalf("detail claims a deletion this round did not ask for: %s", step.Detail)
	}

	artifacts, err := env.aux.ListArtifactsByTitle(ctx, 801)
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 1 {
		t.Fatalf("artifacts = %+v, want one row", artifacts)
	}
	artifact := artifacts[0]
	if artifact.Kind == nil || *artifact.Kind != "mp4" {
		t.Fatalf("artifact kind = %v, want mp4 (never strm)", artifact.Kind)
	}
	if artifact.Path == nil || *artifact.Path == "" {
		t.Fatalf("artifact path = %v, want a real file path", artifact.Path)
	}
	if artifact.Episode == nil || *artifact.Episode != 1 {
		t.Fatalf("artifact episode = %v, want 1", artifact.Episode)
	}
}

// TestSourcedPanWithoutDownloaderIsBlocked: the engine never falls back to the
// CMS materializer (which would write a strm) when no downloader is installed.
func TestSourcedPanWithoutDownloaderIsBlocked(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 802, registry.StateSourced, "网盘剧")
	env.seedSource(t, 802, "pan", "/vol02/mount/网盘剧", 10)

	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
		t.Fatal("materializer must not run for a pan source")
		return nil, nil
	})))

	step, err := engine.Advance(ctx, 802)
	if err == nil || !errors.Is(err, ErrNoDownloader) {
		t.Fatalf("Advance error = %v, want ErrNoDownloader", err)
	}
	if step.Action != ActionBlocked {
		t.Fatalf("step = %+v, want blocked", step)
	}
	if env.state(t, 802) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", env.state(t, 802))
	}
	artifacts, listErr := env.aux.ListArtifactsByTitle(ctx, 802)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(artifacts) != 0 {
		t.Fatalf("artifacts = %+v, want none", artifacts)
	}
}

// TestSourcedPanRejectsStrmArtifact enforces "no network-drive playback": even
// a misbehaving downloader cannot sneak a strm into the library.
func TestSourcedPanRejectsStrmArtifact(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 803, registry.StateSourced, "网盘剧")
	env.seedSource(t, 803, "pan", "/vol02/mount/网盘剧", 10)

	engine := env.newEngine(WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
		return &DownloadResult{Files: []registry.Artifact{{
			Path: stringPtr("/srv/reelkeeper/media/tv/网盘剧/S01E01.strm"),
			Kind: stringPtr("strm"),
		}}}, nil
	})))

	step, err := engine.Advance(ctx, 803)
	if err == nil {
		t.Fatal("a strm artifact from the pan downloader must be rejected")
	}
	if step.Action != ActionBlocked {
		t.Fatalf("step = %+v, want blocked", step)
	}
	if env.state(t, 803) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", env.state(t, 803))
	}
	artifacts, listErr := env.aux.ListArtifactsByTitle(ctx, 803)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(artifacts) != 0 {
		t.Fatalf("artifacts = %+v, want none", artifacts)
	}
}

// TestSourcedPanEmptyResultIsBlocked: an empty download is not a success.
func TestSourcedPanEmptyResultIsBlocked(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 804, registry.StateSourced, "网盘剧")
	env.seedSource(t, 804, "pan", "/vol02/mount/网盘剧", 10)

	engine := env.newEngine(WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
		return &DownloadResult{}, nil
	})))
	if _, err := engine.Advance(ctx, 804); err == nil || !errors.Is(err, ErrNoArtifacts) {
		t.Fatalf("Advance error = %v, want ErrNoArtifacts", err)
	}
	if env.state(t, 804) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", env.state(t, 804))
	}
}

// TestSourcedCMSPathUnchanged at the routing level: a CMS
// source still goes through the materializer and still produces a strm.
func TestSourcedCMSPathUnchanged(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 805, registry.StateSourced, "CMS剧")
	env.seedSource(t, 805, "cms", "demoalpha|42", 10)

	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			t.Fatal("downloader must not run for a cms source")
			return nil, nil
		})),
		WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
			if len(req.Sources) != 1 || req.Sources[0].Kind == nil || *req.Sources[0].Kind != "cms" {
				t.Fatalf("materializer sources = %+v, want the cms row", req.Sources)
			}
			return &MaterializeResult{Artifacts: []registry.Artifact{{
				Path: stringPtr("/srv/reelkeeper/media/tv/CMS剧/S01E01.strm"),
				Kind: stringPtr("strm"),
			}}}, nil
		})),
	)

	if _, err := engine.Advance(ctx, 805); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	artifacts, err := env.aux.ListArtifactsByTitle(ctx, 805)
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 1 || artifacts[0].Kind == nil || *artifacts[0].Kind != "strm" {
		t.Fatalf("artifacts = %+v, want the unchanged cms strm row", artifacts)
	}
}

// TestSourcedCMSPriorityKeepsMaterializerFirst: when a CMS row outranks a pan
// row, the engine must keep the existing CMS path. Pan is a download fallback,
// not a replacement for a working stream source.
func TestSourcedCMSPriorityKeepsMaterializerFirst(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 806, registry.StateSourced, "混合剧")
	env.seedSource(t, 806, "cms", "demoalpha|42", 20)
	env.seedSource(t, 806, "pan", "/vol02/mount/混合剧", 10)

	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			t.Fatal("downloader must not run when the cms source wins by priority")
			return nil, nil
		})),
		WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
			return &MaterializeResult{Artifacts: []registry.Artifact{{
				Path: stringPtr("/srv/reelkeeper/media/tv/混合剧/S01E01.strm"),
				Kind: stringPtr("strm"),
			}}}, nil
		})),
	)
	if _, err := engine.Advance(ctx, 806); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if env.state(t, 806) != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", env.state(t, 806))
	}
}
