package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type QBDownloader struct {
	qb         *bt.QBClient
	instanceID string
}

func NewQBDownloader(id string, qb *bt.QBClient) (*QBDownloader, error) {
	if qb == nil || strings.TrimSpace(id) == "" {
		return nil, errors.New("download: qBittorrent client and instance id are required")
	}
	return &QBDownloader{qb: qb, instanceID: id}, nil
}

func (a *QBDownloader) Probe(ctx context.Context) error {
	_, err := a.qb.List(ctx)
	return err
}

func (a *QBDownloader) Kind() string       { return "bt" }
func (a *QBDownloader) InstanceID() string { return a.instanceID }
func (a *QBDownloader) Capabilities() Capabilities {
	return Capabilities{Submit: true, Inspect: true, ListFiles: true, Cancel: true, Delete: false, ExternalReuse: false}
}

func (a *QBDownloader) Submit(ctx context.Context, request SubmitRequest) error {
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

func (a *QBDownloader) Inspect(ctx context.Context, handle ExternalHandle) (ExternalState, bool, error) {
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

func (a *QBDownloader) ListFiles(ctx context.Context, handle ExternalHandle) ([]ExternalFile, error) {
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

func (a *QBDownloader) SelectionSupported(ctx context.Context) (bool, error) {
	return a.qb.SelectionSupported(ctx)
}

func (a *QBDownloader) SetFilePriority(ctx context.Context, h ExternalHandle, indexes []int, priority int) error {
	if h.InstanceID != a.instanceID {
		return ErrExternalConflict
	}
	return a.qb.SetFilePriority(ctx, h.ID, indexes, priority)
}

func (a *QBDownloader) Start(ctx context.Context, h ExternalHandle) error {
	if h.InstanceID != a.instanceID {
		return ErrExternalConflict
	}
	return a.qb.Start(ctx, h.ID)
}

func (a *QBDownloader) Stop(ctx context.Context, h ExternalHandle) error {
	if h.InstanceID != a.instanceID {
		return ErrExternalConflict
	}
	return a.qb.Stop(ctx, h.ID)
}

// Cancel is intentionally local-only. qBittorrent has no delete/stop call here;
// the task and its data remain in place and continue seeding.
func (a *QBDownloader) Cancel(context.Context, ExternalHandle) error { return nil }
