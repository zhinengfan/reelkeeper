package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

type setupCheck struct {
	Kind      string `json:"kind"`
	ID        string `json:"id,omitempty"`
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
	FreeBytes int64  `json:"free_bytes,omitempty"`
}

func checkResult(kind, id, reason string, ok bool) setupCheck {
	row := setupCheck{Kind: kind, ID: id, State: "ok"}
	if !ok {
		row.State = "blocked"
		row.Reason = reason
	}
	return row
}

func pendingCheck(kind, id, reason string) setupCheck {
	return setupCheck{Kind: kind, ID: id, State: "pending", Reason: reason}
}

func existingAncestor(path string) (string, error) {
	for {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) && filepath.Dir(path) != path {
			path = filepath.Dir(path)
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", setup.ErrInvalid
		}
		return path, nil
	}
}

func storageChecks(ctx context.Context, dir string, opts *serveOptions, doc *config.Sources, scope setup.TestScope) []setupCheck {
	media := strings.TrimSpace(opts.autoMediaRoot)
	if media == "" {
		media = doc.FNTv.MediaRoot
	}
	var result []setupCheck
	if scope.WritePaths {
		result = append(result, checkResult("snapshot", "", "snapshot_lock_or_xattr", store.ProbeSnapshotStorage(dir) == nil))
	} else {
		result = append(result, pendingCheck("snapshot", "", "write_test_required"))
	}
	if scope.Playback {
		result = append(result, checkResult("playback", "", "player_address_required", resolveServeURL(opts.autoServeURL, doc.PlaybackSettings()).Valid))
	}
	if !scope.Playback && !scope.Save {
		return result
	}
	root, err := libraryfile.NewRootGuard(media)
	absolute, absErr := filepath.Abs(dir)
	actual, dirErr := filepath.EvalSymlinks(absolute)
	mediaOK := err == nil && absErr == nil && dirErr == nil && !overlapFolders(actual, root.Real())
	result = append(result, checkResult("media", "", "media_directory_unavailable", mediaOK))
	if mediaOK {
		free, err := download.FreeSpace(ctx, media)
		capacity := checkResult("space", "", "space_unavailable", err == nil && free > 0)
		capacity.FreeBytes = free
		result = append(result, capacity)
	}
	if !scope.Save {
		return result
	}
	if mediaOK {
		if scope.WritePaths {
			staging, err := existingAncestor(filepath.Join(absolute, "downloads", "staging"))
			result = append(result, checkResult("publish", "", "hardlink_unavailable", err == nil && download.ProbeHardlink(staging, media) == nil))
		} else {
			result = append(result, pendingCheck("publish", "", "write_test_required"))
		}
	}
	checkPath := func(kind, id, path string) {
		guard, err := libraryfile.NewRootGuard(path)
		ok := err == nil && dirErr == nil && !overlapFolders(actual, guard.Real()) && (!mediaOK || !overlapFolders(guard.Real(), root.Real()))
		if ok {
			f, e := os.Open(path)
			if e != nil {
				ok = false
			} else {
				ok = f.Close() == nil
			}
		}
		result = append(result, checkResult(kind, id, "directory_unreadable_or_overlapping", ok))
	}
	for _, d := range doc.Downloaders {
		if d.Drain {
			continue
		}
		checkPath("incoming", d.ID, d.SavePath)
	}
	for _, d := range doc.Drives {
		if !d.Disabled && d.Root != "" {
			checkPath("delivery", d.ID, d.Root)
		}
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		cmd := exec.CommandContext(probe, tool, "-version")
		cmd.Env = []string{"LC_ALL=C"}
		err := cmd.Run()
		cancel()
		result = append(result, checkResult(tool, "", "executable_unavailable", err == nil))
	}
	return result
}

func overlapFolders(a, b string) bool {
	return a == b || libraryfile.WithinRoot(a, b) || libraryfile.WithinRoot(b, a)
}

func probeDevice(ctx context.Context, d config.Downloader, vault config.Credentials) ([]setupCheck, bool) {
	const timeout = 6 * time.Second
	adapter, err := buildDriver(d, vault, timeout)
	result := driverProbe(ctx, d.ID, adapter, err, timeout)
	checks := []setupCheck{checkResult("downloader", d.ID, "connection_or_login_failed", result.OK)}
	if d.Driver == "fnos" {
		if !result.OK {
			checks[0] = pendingCheck("downloader", d.ID, "fnos_cli_unavailable")
		}
		checks = append(checks, pendingCheck("execution", d.ID, "manual_delivery_required"))
	}

	if !result.OK {
		return checks, false
	}
	if d.Driver != "fnos" {
		checks = append(checks, checkResult("selection", d.ID, "selection_unavailable", result.Selection))
	}
	check := pendingCheck("mount", d.ID, "no_completed_comparison")
	if _, err := libraryfile.NewRootGuard(d.SavePath); err != nil {
		return append(checks, checkResult("mount", d.ID, "directory_unavailable", false)), false
	}
	if driver, ok := adapter.(download.PathProbe); ok {
		probe, cancel := context.WithTimeout(ctx, timeout)
		err = driver.ProbePath(probe, d.SavePath, d.Category)
		cancel()
		if !errors.Is(err, download.ErrPathUnverified) {
			check = checkResult("mount", d.ID, "path_mismatch", err == nil)
		}
	}
	return append(checks, check), adapter.Capabilities().Submit && check.State != "blocked"
}

func connectionChecks(ctx context.Context, p *setup.Plan, scope setup.TestScope) []setupCheck {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	var checks []setupCheck
	const timeout = 6 * time.Second
	if scope.Save {
		checks = append(checks, saveConnectionChecks(ctx, p, timeout)...)
	}
	if scope.Playback {
		before := len(checks)
		for _, site := range p.Sources.CMS {
			if !site.Alive {
				continue
			}
			reachable := false
			for _, row := range checkCMSSource(ctx, site, timeout) {
				reachable = reachable || row.OK
			}
			checks = append(checks, checkResult("cms", site.Key, "cms_unavailable", reachable))
		}
		if len(checks) == before {
			checks = append(checks, checkResult("cms", "", "cms_required", false))
		}
	}
	if scope.Library {
		base := fntvBase("", p.Sources)
		cfg, err := fntvWithCredentials(p.Vault, p.Sources, base)
		if err == nil && (base == "" || cfg.Token == "" || cfg.Signing == nil || cfg.Signing.APIKey == "" || cfg.Signing.Salt == "") {
			err = setup.ErrInvalid
		}
		if err == nil {
			probe, cancel := context.WithTimeout(ctx, timeout)
			_, err = fntv.New(cfg).LibraryCount(probe)
			cancel()
		}
		checks = append(checks, checkResult("fntv", "", "library_authorization_required", err == nil))
	}
	if scope.Metadata {
		key, err := p.Vault.Value("tmdb", p.Sources.TMDBCredential, "api_key", "TMDB_API_KEY")
		if err == nil && key != "" {
			probe, cancel := context.WithTimeout(ctx, timeout)
			_, err = tmdb.New(tmdb.Config{APIKey: key}).SearchTV(probe, defaultProbeQuery, 0)
			cancel()
		}
		checks = append(checks, checkResult("metadata", "", "metadata_key_unavailable", err == nil && key != ""))
	}
	return checks
}

func saveConnectionChecks(ctx context.Context, p *setup.Plan, timeout time.Duration) []setupCheck {
	var checks []setupCheck
	if p.Sources.BuiltinSearch {
		probe := probeSearch(ctx, p.Sources, 12*time.Second)
		check := checkResult("search", probe.Site, probe.Error, probe.OK)
		if probe.OK && probe.Search.Partial {
			check = pendingCheck("search", probe.Site, "search_partial")
		}
		checks = append(checks, check)
	}
	for _, d := range p.Sources.Downloaders {
		if d.Drain {
			continue
		}
		rows, _ := probeDevice(ctx, d, p.Vault)
		checks = append(checks, rows...)
	}
	for _, d := range p.Sources.Drives {
		if !d.Disabled && d.Official {
			checks = append(checks, checkDrive(ctx, d, p.Vault))
		}
	}
	for _, i := range p.Sources.Indexers {
		if i.Disabled {
			continue
		}
		result := checkIndex(ctx, i, p.Vault, timeout)
		checks = append(checks, checkResult("indexer", i.ID, "search_failed", result.OK))
	}
	return checks
}
