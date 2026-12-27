package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestDBMaintenancePendingTorrent(t *testing.T) {
	release := v3Torrent("1080p", 2)
	f := v3Services(t, false, release)
	f.episode(t, 2, strPtr("20240101"))
	_, err := f.stack.downloadRunner.(*download.Runner).PlanEpisodes(f.ctx, time.Now(), download.ManualRequest{
		TMDBID: v3Title, Season: 2, Episodes: []int{2}, Source: "bt",
		Torrent: release.torrent, AcceptUnknownSeeders: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.stack.Close()
	root := t.TempDir()
	backup := filepath.Join(root, "backup")
	report, err := runMaintenance(t, f.dir, "backup", "--to", backup, "--media-root", f.media, "--program-version", "v3.0")
	if err != nil || report.Registry.Jobs != 1 || report.Registry.Attempts != 0 {
		t.Fatal("expected one job before its first attempt", err)
	}
	if err := os.Rename(f.dir, filepath.Join(root, "offline")); err != nil {
		t.Fatal(err)
	}
	f.dir = filepath.Join(root, "restored")
	if _, err := runMaintenance(t, backup, "restore", "--to", f.dir, "--migration", report.MigrationID,
		"--media-root", f.media, "--program-version", "v3.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := runMaintenance(t, f.dir, "reconcile", "--migration", report.MigrationID, "--media-root", f.media,
		"--program-version", "v3.0", "--downloaders", "clear", "--drives", "clear", "--selections", "clear", "--files", "clear"); err != nil {
		t.Fatal(err)
	}
	f.open(t, "b")
	job := f.until(t, map[int]registry.JobState{2: registry.JobDownloading})[2]
	attempt, _ := f.attempt(t, job)
	if attempt.DownloaderInstanceID != "a" || f.a.counts()["torrents/add"] != 1 || len(f.b.counts())+len(f.index.counts()) != 0 {
		t.Fatal("restored import searched, switched downloaders or submitted more than once")
	}
}
