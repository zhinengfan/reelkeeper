package download

import (
	"context"
	"errors"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/pack"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
)

type DriveClient interface {
	Manifest(context.Context, drive.OfficialShare) ([]drive.OfficialFile, error)
	SelectionRef([]drive.OfficialFile) string
	Transfer(context.Context, drive.OfficialShare, []drive.OfficialFile, string) (drive.OfficialTransfer, error)
	InspectTransfer(context.Context, []drive.OfficialFile, drive.OfficialTransfer) ([]drive.OfficialTarget, error)
	Fetch(context.Context, drive.OfficialTarget, string) (drive.OfficialFetch, error)
	InspectFetch(context.Context, drive.OfficialTarget, string) (drive.OfficialFetch, error)
}

type remoteDelivery struct {
	Share     Share
	File      drive.OfficialFile
	Selection string
}

func (s Share) input() drive.OfficialShare {
	return drive.OfficialShare{URL: s.URL, Password: s.Password}
}

func (v remoteDelivery) selected() []drive.OfficialFile { return []drive.OfficialFile{v.File} }

func (v remoteDelivery) valid(s deliverySpec, d Drive) bool {
	return d.Official && v.Share.Provider == d.Provider && v.Share.URL != "" && s.File == v.File.Name &&
		s.Bytes == v.File.Size && s.Quality == bt.ReleaseResolution(s.File) && v.File.ID != "" && v.File.Version != "" &&
		len(v.File.Ref) == 64 && len(v.Selection) == 64 && pack.DeliveryMatches(s.File, s.Season, s.Episode, false) &&
		(d.Client == nil || v.Selection == d.Client.SelectionRef(v.selected()))
}

func (r *Runner) loadShare(ctx context.Context, ref string) (Share, error) {
	var share Share
	if r.readPrivate(ctx, ref+".payload", ref, &share) != nil || share.URL == "" || share.Provider == "" {
		return Share{}, errDeliveryRecord
	}
	if !drive.SupportsShareTransfer(share.Provider) {
		return Share{}, drive.ErrOfficialUnsupported
	}
	return share, nil
}

func (r *Runner) planShare(ctx context.Context, now time.Time, req ManualRequest) (ManualBatch, error) {
	s, err := r.loadShare(ctx, req.ShareRef)
	if err != nil {
		return ManualBatch{}, err
	}
	local := *r
	local.cfg.Drives = nil
	for _, d := range r.cfg.Drives {
		if d.Official && d.Provider == s.Provider && (req.DriveID == "" || req.DriveID == d.ID) {
			local.cfg.Drives = append(local.cfg.Drives, d)
		}
	}
	if len(local.cfg.Drives) == 0 {
		return ManualBatch{}, errTarget
	}
	local.shareRef = req.ShareRef
	return local.planManual(ctx, now, req)
}

func DriveReason(err error, fallback string) string {
	switch {
	case errors.Is(err, drive.ErrOfficialAuth), errors.Is(err, drive.ErrOfficialAccount):
		return "drive_authorization"
	case errors.Is(err, drive.ErrOfficialConsent):
		return "drive_confirmation"
	case errors.Is(err, drive.ErrOfficialPrivateArgs):
		return "drive_isolation"
	case errors.Is(err, drive.ErrOfficialQuota):
		return "drive_quota"
	case errors.Is(err, drive.ErrOfficialBusy):
		return "drive_busy"
	case errors.Is(err, drive.ErrOfficialUnsupported), errors.Is(err, drive.ErrOfficialProfile):
		return "drive_unavailable"
	case errors.Is(err, drive.ErrOfficialEvidence):
		return "drive_evidence"
	}
	return fallback
}

func (r *Runner) findRemote(ctx context.Context, j registry.DownloadJob, auth jobAuthorization, reason string, excluded map[string]string) deliveryCandidate {
	var best deliverySpec
	var chosen Drive
	available := false
	for _, d := range r.cfg.Drives {
		if d.Official {
			if d.Client == nil {
				reason = "drive_unavailable"
			} else {
				available = true
			}
		}
	}
	if !available || r.shareRef == "" && r.cfg.SearchShares == nil {
		return deliveryCandidate{Reason: reason}
	}
	titles, _, err := r.trustedTitles(ctx, auth.title)
	if err != nil || len(titles) == 0 {
		return deliveryCandidate{Reason: "title_metadata"}
	}
	ctx, cancel := context.WithTimeout(ctx, bt.SearchBudget)
	defer cancel()
	var page SharePage
	if r.shareRef != "" {
		s, err := r.loadShare(ctx, r.shareRef)
		if err != nil {
			return deliveryCandidate{Reason: "delivery_record"}
		}
		page.Shares = []Share{s}
	} else {
		name := titles[0]
		if zh := auth.title.NameZH; zh != nil && *zh != "" {
			name = *zh
		}
		page, err = r.cfg.SearchShares(ctx, name, j.PanCursor)
		if err != nil {
			reason = "drive_search_failed"
			page.Next.Failed = true
		}
	}
	for _, s := range page.Shares {
		for _, d := range r.cfg.Drives {
			if !d.Official || d.Provider != s.Provider || d.Client == nil {
				continue
			}
			if ctx.Err() != nil {
				reason = "drive_search_partial"
				break
			}
			files, err := d.Client.Manifest(ctx, s.input())
			if err != nil {
				reason = DriveReason(err, "drive_manifest")
				continue
			}
			spec, found := selectRemote(d, s, files, titles, j, auth, excluded)
			if found != "" {
				if reason == "delivery_missing" || reason == "delivery_policy" {
					reason = found
				}
				continue
			}
			if chosen.ID == "" || auth.quality.Priority(spec.Quality) > auth.quality.Priority(best.Quality) {
				chosen, best = d, spec
				if best.Quality == auth.quality.Preferred {
					return deliveryCandidate{Drive: chosen, Spec: best}
				}
			}
		}
	}
	if chosen.ID != "" {
		return deliveryCandidate{Drive: chosen, Spec: best}
	}
	if reason != "delivery_missing" && reason != "delivery_policy" {
		page.Next.Failed = true
	} else if page.Next.Offset > 0 && !page.Next.Failed {
		reason = "drive_search_progress"
	} else if page.Partial {
		reason = "drive_search_partial"
	}
	return deliveryCandidate{Reason: reason, Next: page.Next.Token()}
}

func selectRemote(d Drive, share Share, files []drive.OfficialFile, titles []string, j registry.DownloadJob, auth jobAuthorization, excluded map[string]string) (deliverySpec, string) {
	var best deliverySpec
	reason := "delivery_missing"
	ambiguous := false
	for _, f := range files {
		if !safeDeliveryName(f.Name, *j.Season, *j.Episode) || !pack.DeliveryMatches(f.Name, *j.Season, *j.Episode, false) ||
			candidateTitleFilterReason(Candidate{Title: f.Name}, titles, auth.title.Year) != "" {
			continue
		}
		label := bt.ReleaseResolution(f.Name)
		if f.Size > auth.config.MaxEpisodeBytes() || auth.quality.Rejection(label) != "" {
			if reason == "delivery_missing" {
				reason = "delivery_policy"
			}
			continue
		}
		remote := &remoteDelivery{Share: share, File: f}
		remote.Selection = d.Client.SelectionRef(remote.selected())
		spec := deliverySpec{completion: completion{DriveID: d.ID, TMDBID: j.TMDBID, Season: *j.Season, Episode: *j.Episode, File: f.Name, Bytes: f.Size, Quality: label}, Identity: d.Identity, Remote: remote}
		if !spec.matches(j, d) {
			reason = "drive_evidence"
			continue
		}
		if rejected := excluded[spec.versionID(d.Provider)]; rejected != "" {
			if reason == "delivery_missing" || reason == "delivery_policy" {
				reason = rejected
			}
			continue
		}
		if best.Remote == nil || auth.quality.Priority(label) > auth.quality.Priority(best.Quality) {
			best = spec
			ambiguous = false
		} else if auth.quality.Priority(label) == auth.quality.Priority(best.Quality) && best.Remote.File != f {
			ambiguous = true
		}
	}
	if ambiguous {
		return deliverySpec{}, "drive_ambiguous"
	}
	if best.Remote == nil {
		return deliverySpec{}, reason
	}
	return best, ""
}
