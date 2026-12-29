package download

import (
	"os"
	"slices"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestImportTorrentPreviewsThenSelectsOnlyTheRequestedEpisode(t *testing.T) {
	f, a := packFixture(t)
	hash := a.addPack(t, f, "A", 11, 14)
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12}, Torrent: a.candidates[0].Payload, DryRun: true}
	r := f.runner(t)
	preview, err := r.PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(preview.Files) != 4 || preview.Files[1].Episode != 12 || !preview.Files[1].Selected || len(f.jobs(t)) != 0 || a.submit != 0 || a.search != 0 {
		t.Fatalf("preview=%+v, search=%d submit=%d err=%v", preview, a.search, a.submit, err)
	}
	if files, err := os.ReadDir(f.privateDir); err != nil || len(files) > 0 {
		t.Fatal("wrote a private payload during preview", err)
	}
	req.DryRun = false
	if _, err := r.PlanEpisodes(f.ctx, f.now, req); err == nil || len(f.jobs(t)) != 0 {
		t.Fatal("missing consent for unknown seeders")
	}
	req.AcceptUnknownSeeders = true
	batch, err := r.PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(batch.Plans) != 1 || !batch.Plans[0].Created {
		t.Fatalf("%+v %v", batch, err)
	}
	a.candidates = nil
	f.runUntil(t, f.runner(t), registry.JobDownloading, 4)
	if a.submit != 1 || a.search != 0 || !slices.Equal(a.selected(hash), []int{12}) {
		t.Fatalf("submitted %d, selected %v, searches %d", a.submit, a.selected(hash), a.search)
	}
}

func TestImportNumberedEpisodePreview(t *testing.T) {
	f := newFixture(t)
	_, raw := singleTorrent(t, "[Team] Test Show - 01 [1080p].mkv", 100)
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, Torrent: raw, DryRun: true}
	preview, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(preview.Files) != 1 || preview.Files[0].Episode != 1 || !preview.Files[0].Selected || len(f.jobs(t)) != 0 {
		t.Fatalf("files=%+v candidates=%+v err=%v", preview.Files, preview.Candidates, err)
	}
}

func TestImportRejectsMagnetAndMissingSelectionCapability(t *testing.T) {
	f, a := packFixture(t)
	a.addPack(t, f, "A", 11, 14)
	f.cfg.Adapter = f.adapter
	for _, raw := range [][]byte{a.candidates[0].Payload, []byte("magnet:?xt=urn:btih:unverified")} {
		req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12}, Torrent: raw, AcceptUnknownSeeders: true}
		if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req); err == nil || a.submit != 0 || len(f.jobs(t)) != 0 {
			t.Fatalf("unverified submission err=%v", err)
		}
	}
}

func TestLocalTorrentBypassesOnlyTheManualSeederFloor(t *testing.T) {
	f := newFixture(t)
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, Torrent: f.payload, AcceptUnknownSeeders: true}
	if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req); err != nil {
		t.Fatal(err)
	}
	f.runUntil(t, f.runner(t), registry.JobCompleted, 8)
	if f.adapter.search != 0 || f.adapter.submit != 1 {
		t.Fatalf("searches=%d submits=%d", f.adapter.search, f.adapter.submit)
	}
}

func TestAgentTorrentChecksLiveSelectionBeforeSending(t *testing.T) {
	f, a := packFixture(t)
	a.addPack(t, f, "A", 11, 14)
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12}, Torrent: a.candidates[0].Payload,
		RestrictedAgent: true, AcceptUnknownSeeders: true}
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(batch.Plans) != 1 || !batch.Plans[0].Created {
		t.Fatalf("queue handoff: %v", err)
	}
	a.unsupported = true
	id := batch.Plans[0].Job.ID
	for range 4 {
		if _, _, err := f.runner(t).AdvanceJob(f.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if a.submit != 0 {
		t.Fatal("submitted pack to a downloader without selection support")
	}
}
