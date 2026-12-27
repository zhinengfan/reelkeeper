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
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

func officialDrive(vault config.Credentials, d config.Drive, create bool) (*drive.Official, error) {
	if !d.Official || !d.ValidFolder() || !config.ValidServiceID(d.ID) {
		return nil, drive.ErrOfficialUnsupported
	}
	program, skill := "bdpan", "baidu-drive"
	if d.Provider == "quark" {
		program, skill = "node", "quarkclouddrive"
	}
	prefix := "RK_" + strings.ToUpper(d.Provider)
	path := os.Getenv(prefix + "_EXECUTABLE")
	if path == "" {
		path, _ = exec.LookPath(program)
	}
	base := os.Getenv(prefix + "_SKILL_DIR")
	if base == "" {
		base = filepath.Join("/opt/reelkeeper/skills", skill)
	}
	if !filepath.IsAbs(path) || !filepath.IsAbs(base) {
		return nil, drive.ErrOfficialUnsupported
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, drive.ErrOfficialUnsupported
	}
	home, err := vault.DriveHome(d.Provider, d.ID, create)
	if err != nil {
		return nil, drive.ErrOfficialProfile
	}
	return drive.NewOfficial(drive.OfficialConfig{
		Provider: d.Provider, InstanceID: d.ID, AccountRef: d.Account, Destination: d.RemoteFolder(), Home: home,
		Executable: path, SkillDir: base, PrivateArgs: os.Getenv("RK_DRIVE_PRIVATE_ARGS") == "1",
	})
}

func configuredDrives(catalog config.Services, vault config.Credentials) ([]download.Drive, []string) {
	var drives []download.Drive
	var warnings []string
	for _, d := range catalog.Drives {
		if d.Disabled {
			continue
		}
		row := download.Drive{ID: d.ID, Provider: d.Provider, Root: d.Root, Identity: d.Identity(), Official: d.Official}
		if d.Official {
			if client, err := officialDrive(vault, d, false); err == nil {
				row.Client = client
			} else {
				warnings = append(warnings, "drive "+d.ID+" requires tool setup or authorization")
			}
		}
		drives = append(drives, row)
	}
	return drives, warnings
}

func checkDrive(ctx context.Context, d config.Drive, vault config.Credentials) setupCheck {
	client, err := officialDrive(vault, d, false)
	if err != nil {
		return checkResult("drive", d.ID, download.DriveReason(err, "drive_unavailable"), false)
	}
	c, err := client.Probe(ctx)
	ok := err == nil && c.AccountMatched && c.CanList && c.CanTransfer && c.CanInspect && c.CanFetch
	result := checkResult("drive", d.ID, download.DriveReason(err, "drive_capability"), ok)
	if c.QuotaKnown {
		result.FreeBytes = c.FreeBytes
	}
	return result
}

type driveSearchSite struct {
	key    string
	client *pan.Client
}

func driveSearch(dir, path string, doc *config.Sources, timeout time.Duration, health *roundHealth) func(context.Context, string) ([]download.Share, bool, error) {
	var sites []driveSearchSite
	var setupErr error
	if doc.BuiltinSearch {
		sites = append(sites, driveSearchSite{pan.BuiltinBase, builtinSearch(doc, timeout)})
	} else if len(doc.Pan) > 0 {
		var remote []pan.Site
		remote, setupErr = pan.LoadSites(path)
		for _, s := range remote {
			if s.Base == "" || s.Base == pan.BuiltinBase || s.Key == pan.BuiltinBase {
				continue
			}
			sites = append(sites, driveSearchSite{s.Key, pan.New(pan.Config{Base: s.Base, Types: s.CloudTypes(), Timeout: timeout})})
		}
	}
	if len(sites) == 0 && setupErr == nil {
		return nil
	}
	policy, policyErr := config.LoadSelectionForOrDefault(dir, selector.KindPan)
	return func(ctx context.Context, title string) ([]download.Share, bool, error) {
		if setupErr != nil || policyErr != nil {
			return nil, true, errors.New("invalid drive search configuration")
		}
		var shares []download.Share
		partial, completed := false, false
		seen := map[string]bool{}
		for _, site := range sites {
			report, err := site.client.SearchWithStatus(ctx, title, 0)
			health.cloud(site.key, report, err)
			partial = partial || report.Partial || report.Remaining > 0 || err != nil
			if err != nil {
				continue
			}
			completed = true
			results := dedupePanResults(report.Results)
			if len(results) == 0 {
				continue
			}
			_, accepted, err := panScoredRows(pan.Candidates(site.key, results), selector.Query{Title: title}, policy)
			if err != nil && !errors.Is(err, selector.ErrAllFiltered) && !errors.Is(err, selector.ErrBelowThreshold) {
				partial = true
				continue
			}
			for _, row := range accepted {
				v := results[row.Index]
				if seen[v.URL] || (v.Type != "baidu" && v.Type != "quark") {
					continue
				}
				seen[v.URL] = true
				shares = append(shares, download.Share{Provider: v.Type, URL: v.URL, Password: v.Password})
			}
		}
		if !completed {
			return nil, true, errors.New("drive search unavailable")
		}
		return shares, partial, nil
	}
}
