package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type BTAdapterConfig struct {
	Prowlarr   *bt.ProwlarrClient
	QB         *bt.QBClient
	InstanceID string
}

type BTAdapter struct {
	prowlarr   *bt.ProwlarrClient
	qb         *bt.QBClient
	instanceID string
}

func NewBTAdapter(cfg BTAdapterConfig) (*BTAdapter, error) {
	if cfg.Prowlarr == nil || cfg.QB == nil {
		return nil, errors.New("download: BT adapter requires existing Prowlarr and qB clients")
	}
	if strings.TrimSpace(cfg.InstanceID) == "" {
		return nil, errors.New("download: BT adapter instance id is required")
	}
	return &BTAdapter{prowlarr: cfg.Prowlarr, qb: cfg.QB, instanceID: strings.TrimSpace(cfg.InstanceID)}, nil
}

func (a *BTAdapter) Kind() string       { return "bt" }
func (a *BTAdapter) InstanceID() string { return a.instanceID }
func (a *BTAdapter) Capabilities() Capabilities {
	return Capabilities{Search: true, Hydrate: true, Submit: true, Inspect: true, ListFiles: true, Cancel: true, Delete: false, ExternalReuse: false}
}

func (a *BTAdapter) Search(ctx context.Context, query SearchQuery) ([]Candidate, error) {
	queries := make([]string, 0, len(query.Titles)*2)
	offset := 0
	if query.BySeason && query.Attempt > 0 && len(query.Titles) > 0 {
		offset = query.Attempt % len(query.Titles)
	}
	for i := range query.Titles {
		title := strings.TrimSpace(query.Titles[(i+offset)%len(query.Titles)])
		if title == "" {
			continue
		}
		if query.BySeason {
			queries = append(queries, fmt.Sprintf("%s S%02d", title, query.Season), title)
			if i == 0 && query.Attempt > 0 {
				queries = append(queries, fmt.Sprintf("%s S%02dE%02d", title, query.Season, query.Episode))
			}
		} else {
			queries = append(queries, fmt.Sprintf("%s S%02dE%02d", title, query.Season, query.Episode), title)
		}
	}
	categories := []int{5000}
	if query.MediaType == "movie" {
		categories = []int{2000}
	}
	releases, failures := a.prowlarr.SearchQueries(ctx, queries, categories, query.Observe)
	if len(releases) == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	out := make([]Candidate, 0, len(releases))
	for _, release := range releases {
		kind := "torrent"
		if release.DownloadURL == "" {
			kind = "magnet"
		}
		attrs := bt.Attributes(release)
		if release.MagnetURL != "" {
			attrs["magnet_url"] = release.MagnetURL
		}
		if release.DownloadURL != "" {
			attrs["download_url"] = release.DownloadURL
		}
		out = append(out, Candidate{
			Title: release.Title, Indexer: release.Indexer, GUID: release.GUID,
			MediaType: release.MediaType, Quality: bt.ReleaseResolution(release.Title),
			Size: release.Size, Seeders: release.Seeders, PayloadKind: kind,
			Attributes: attrs,
		})
	}
	return out, nil
}

var v1HashPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func (a *BTAdapter) Hydrate(ctx context.Context, candidate *Candidate) error {
	if candidate == nil {
		return errors.New("download: hydrate nil candidate")
	}
	var err error
	if len(candidate.Payload) > 0 {
		if candidate.ExternalID == "" {
			switch candidate.PayloadKind {
			case "magnet":
				candidate.ExternalID, err = bt.MagnetInfoHash(string(candidate.Payload))
			case "torrent":
				candidate.ExternalID, err = bt.InfoHashV1(candidate.Payload)
			default:
				err = errors.New("unknown payload kind")
			}
		}
	} else {
		switch candidate.PayloadKind {
		case "magnet":
			candidate.Payload = []byte(candidate.Attributes["magnet_url"])
			candidate.ExternalID, err = bt.MagnetInfoHash(string(candidate.Payload))
		case "torrent":
			candidate.Payload, err = a.prowlarr.Download(ctx, candidate.Attributes["download_url"])
			if err == nil {
				candidate.ExternalID, err = bt.InfoHashV1(candidate.Payload)
			}
		default:
			err = errors.New("candidate has no magnet or torrent payload")
		}
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnknownHash, err)
	}
	if candidate.PayloadKind == "torrent" && candidate.Attributes["magnet_url"] != "" {
		expected, err := bt.MagnetInfoHash(candidate.Attributes["magnet_url"])
		if err != nil || !strings.EqualFold(expected, candidate.ExternalID) {
			return fmt.Errorf("%w: magnet and torrent identity disagree", ErrUnknownHash)
		}
	}
	if !v1HashPattern.MatchString(candidate.ExternalID) {
		return fmt.Errorf("%w: infohash is not v1", ErrUnknownHash)
	}
	candidate.ExternalID = strings.ToLower(candidate.ExternalID)
	sum := sha256.Sum256(candidate.Payload)
	candidate.PayloadSHA256 = hex.EncodeToString(sum[:])
	return nil
}

func (a *BTAdapter) Submit(ctx context.Context, request SubmitRequest) error {
	if !v1HashPattern.MatchString(request.Handle.ID) {
		return fmt.Errorf("%w: submit requires known v1 infohash", ErrUnknownHash)
	}
	sum := sha256.Sum256(request.Payload)
	if request.PayloadSHA256 == "" || !strings.EqualFold(request.PayloadSHA256, hex.EncodeToString(sum[:])) {
		return errors.New("download: submit payload sha256 mismatch")
	}
	opts := bt.AddOptions{SavePath: request.SavePath, Category: request.Category, Tags: request.Tags, Stopped: request.Stopped}
	switch request.PayloadKind {
	case "magnet":
		return a.qb.AddWithOptions(ctx, string(request.Payload), "", opts)
	case "torrent":
		return a.qb.AddFileWithOptions(ctx, request.Handle.ID+".torrent", request.Payload, opts)
	default:
		return errors.New("download: unsupported payload kind")
	}
}

func (a *BTAdapter) Inspect(ctx context.Context, handle ExternalHandle) (ExternalState, bool, error) {
	info, err := a.qb.Info(ctx, handle.ID)
	if err != nil {
		if errors.Is(err, bt.ErrTorrentNotFound) {
			return ExternalState{}, false, nil
		}
		return ExternalState{}, false, err
	}
	state := strings.ToLower(strings.TrimSpace(info.State))
	var tags []string
	for _, tag := range strings.Split(info.Tags, ",") {
		if tag = strings.TrimSpace(tag); tag != "" {
			tags = append(tags, tag)
		}
	}
	complete := info.Progress >= 1 && state != "error" && state != "missingfiles"
	return ExternalState{
		Handle: ExternalHandle{InstanceID: a.instanceID, ID: strings.ToLower(info.Hash)},
		State:  info.State, SavePath: info.SavePath, Category: info.Category, Tags: tags,
		Size: info.Size, Downloaded: info.Downloaded, Progress: info.Progress,
		Complete: complete, Error: info.State, LastActivity: info.CompletionOn,
	}, true, nil
}

func (a *BTAdapter) ListFiles(ctx context.Context, handle ExternalHandle) ([]ExternalFile, error) {
	files, err := a.qb.Files(ctx, handle.ID)
	if err != nil {
		return nil, err
	}
	out := make([]ExternalFile, 0, len(files))
	for _, file := range files {
		index := -1
		if file.Index != nil {
			index = *file.Index
		}
		out = append(out, ExternalFile{Index: index, Name: file.Name, Size: file.Size, Completed: int64(float64(file.Size) * file.Progress), Progress: file.Progress, Priority: file.Priority})
	}
	return out, nil
}

func (a *BTAdapter) SelectionSupported(ctx context.Context) (bool, error) {
	return a.qb.SelectionSupported(ctx)
}

func (a *BTAdapter) SetFilePriority(ctx context.Context, h ExternalHandle, indexes []int, priority int) error {
	if h.InstanceID != a.instanceID {
		return ErrExternalConflict
	}
	return a.qb.SetFilePriority(ctx, h.ID, indexes, priority)
}

func (a *BTAdapter) Start(ctx context.Context, h ExternalHandle) error {
	if h.InstanceID != a.instanceID {
		return ErrExternalConflict
	}
	return a.qb.Start(ctx, h.ID)
}

func (a *BTAdapter) Stop(ctx context.Context, h ExternalHandle) error {
	if h.InstanceID != a.instanceID {
		return ErrExternalConflict
	}
	return a.qb.Stop(ctx, h.ID)
}

// Cancel is intentionally local-only. qBittorrent has no delete/stop call here;
// the task and its data remain in place and continue seeding.
func (a *BTAdapter) Cancel(context.Context, ExternalHandle) error { return nil }
