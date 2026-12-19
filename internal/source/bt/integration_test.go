//go:build integration

// Real-environment checks for the BT adapter. They are excluded from the
// default test run and never mutate anything: the Prowlarr call is a search,
// and the qBittorrent calls are login/version/list only.
//
// Run with:
//
//	PROWLARR_API_KEY=... go test -tags integration -run TestIntegrationProwlarr -v ./internal/source/bt/
package bt

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func integrationProwlarr(t *testing.T) *ProwlarrClient {
	t.Helper()
	key := os.Getenv("PROWLARR_API_KEY")
	if key == "" {
		t.Skip("PROWLARR_API_KEY is not set; skipping the real Prowlarr check")
	}
	// No default host: an unset PROWLARR_URL must skip, never fall back to the
	// reference deployment's LAN address.
	base := os.Getenv("PROWLARR_URL")
	if base == "" {
		t.Skip("PROWLARR_URL is not set; skipping the real Prowlarr check (no default host)")
	}
	client, err := NewProwlarr(ProwlarrConfig{
		URL:     base,
		APIKey:  key,
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewProwlarr: %v", err)
	}
	return client
}

func integrationQB(t *testing.T) *QBClient {
	t.Helper()
	base := os.Getenv("QB_URL")
	if base == "" {
		t.Skip("QB_URL is not set; skipping the real qBittorrent check (no default host)")
	}
	client, err := NewQB(QBConfig{
		URL:      base,
		Username: os.Getenv("QB_USERNAME"),
		Password: os.Getenv("QB_PASSWORD"),
		Timeout:  30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewQB: %v", err)
	}
	return client
}

func TestIntegrationProwlarrSearch(t *testing.T) {
	client := integrationProwlarr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	start := time.Now()
	releases, err := client.Search(ctx, "The Last of Us", []int{5000})
	if err != nil {
		if errors.Is(err, ErrUnauthorized) {
			t.Fatalf("Prowlarr rejected PROWLARR_API_KEY: %v", err)
		}
		t.Skipf("real Prowlarr unreachable, integration test skipped: %v", err)
	}
	t.Logf("search returned %d releases in %s", len(releases), time.Since(start).Round(time.Millisecond))

	best, alternatives := Select(releases, SelectPolicy{})
	if best == nil {
		t.Skip("no release passed the default policy; nothing to report")
	}
	t.Logf("policy pick: [%s] %q seeders=%d size=%.2f GiB (%d alternatives)",
		best.Indexer, best.Title, best.Seeders, float64(best.Size)/(1<<30), len(alternatives))
	if best.MagnetURL == "" && best.DownloadURL == "" {
		t.Errorf("policy pick has neither magnet nor download URL: %+v", best)
	}
	if hash, err := MagnetInfoHash(best.MagnetURL); err == nil {
		t.Logf("policy pick infohash: %s", hash)
	}

	// Compare the indexer's seeder estimate with what qBittorrent's swarm sees
	// for torrents that already exist locally. This is the seeder-count gap
	// evidence (Prowlarr's estimate vs what the swarm really has).
	qb := integrationQB(t)
	if err := qb.Login(ctx); err != nil {
		t.Logf("qBittorrent login failed, seeder comparison skipped: %v", err)
		return
	}
	torrents, err := qb.List(ctx)
	if err != nil {
		t.Logf("qBittorrent list failed, seeder comparison skipped: %v", err)
		return
	}
	local := make(map[string]TorrentInfo, len(torrents))
	for _, torrent := range torrents {
		local[torrent.Hash] = torrent
	}
	t.Logf("qBittorrent has %d torrents", len(torrents))

	compared := 0
	for _, release := range releases {
		hash, err := MagnetInfoHash(release.MagnetURL)
		if err != nil {
			continue
		}
		match, ok := local[hash]
		if !ok {
			continue
		}
		compared++
		t.Logf("seeder estimate vs reality: %q indexer=%d qB=%d (leechers qB=%d)",
			release.Title, release.Seeders, match.Seeds, match.Peers)
		if compared >= 10 {
			break
		}
	}
	if compared == 0 {
		t.Log("no searched release is already in qBittorrent; seeder accuracy cannot be measured without adding a torrent")
	}
}

func TestIntegrationQBittorrent(t *testing.T) {
	client := integrationQB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
	defer cancel()

	if err := client.Login(ctx); err != nil {
		t.Skipf("real qBittorrent unreachable or rejected credentials: %v", err)
	}
	version, err := client.Version(ctx)
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	t.Logf("qBittorrent version: %s", version)

	torrents, err := client.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	t.Logf("qBittorrent reports %d torrents", len(torrents))
	for i, torrent := range torrents {
		if i >= 3 {
			break
		}
		t.Logf("  %s state=%s progress=%.1f%% save_path=%s", torrent.Hash, torrent.State, torrent.Progress*100, torrent.SavePath)
	}
}
