package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type TransmissionDownloader struct {
	instanceID string
	client     *bt.TransmissionClient
}

func NewTransmissionDownloader(id string, client *bt.TransmissionClient) (*TransmissionDownloader, error) {
	if strings.TrimSpace(id) == "" || client == nil {
		return nil, errors.New("download: Transmission client and instance id are required")
	}
	return &TransmissionDownloader{instanceID: id, client: client}, nil
}

func (a *TransmissionDownloader) Kind() string       { return "bt" }
func (a *TransmissionDownloader) InstanceID() string { return a.instanceID }
func (a *TransmissionDownloader) Capabilities() Capabilities {
	if a.client.ReadOnly() {
		return Capabilities{}
	}
	return Capabilities{Submit: true, Inspect: true, ListFiles: true, Cancel: true}
}

func (a *TransmissionDownloader) Probe(ctx context.Context) error {
	return a.client.Probe(ctx)
}

func (a *TransmissionDownloader) SelectionSupported(ctx context.Context) (bool, error) {
	return a.client.SelectionSupported(ctx)
}

// Transmission has labels but no category. Reserve one label for that fact
// so a read after restart never substitutes the current configuration.
const transmissionCategory = "rk-category:"

func transmissionAttempt(tags []string) bool {
	found := false
	for _, tag := range tags {
		if value, ok := strings.CutPrefix(tag, "rk-attempt-"); ok {
			if _, err := hex.DecodeString(value); err != nil || len(value) != 32 || found {
				return false
			}
			found = true
		}
	}
	return found
}

func (a *TransmissionDownloader) Submit(ctx context.Context, req SubmitRequest) error {
	if req.Handle.InstanceID != a.instanceID {
		return errors.Join(bt.ErrCommandNotSent, ErrExternalConflict)
	}
	if !v1HashPattern.MatchString(req.Handle.ID) {
		return errors.Join(bt.ErrCommandNotSent, ErrUnknownHash)
	}
	sum := sha256.Sum256(req.Payload)
	if req.PayloadKind != "torrent" || !strings.EqualFold(req.PayloadSHA256, hex.EncodeToString(sum[:])) {
		return errors.Join(bt.ErrCommandNotSent, ErrInvalidFile)
	}
	if strings.TrimSpace(req.Category) == "" || !transmissionAttempt(req.Tags) || slices.ContainsFunc(req.Tags, func(t string) bool { return strings.HasPrefix(t, transmissionCategory) }) {
		return errors.Join(bt.ErrCommandNotSent, ErrExternalConflict)
	}
	labels := append(slices.Clone(req.Tags), transmissionCategory+req.Category)
	err := a.client.Add(ctx, req.Handle.ID, req.Payload, bt.AddOptions{SavePath: req.SavePath, Stopped: req.Stopped, Tags: labels})
	if errors.Is(err, bt.ErrTransmissionDuplicate) {
		return errors.Join(ErrExternalConflict, err)
	}
	return err
}

func (a *TransmissionDownloader) state(t bt.TransmissionTorrent) ExternalState {
	state := ExternalState{
		Handle:   ExternalHandle{InstanceID: a.instanceID, ID: t.Hash},
		SavePath: t.SavePath, Size: t.Size, Downloaded: t.Size - t.Left, LastActivity: t.Activity,
	}
	state.State = [...]string{"stoppedDL", "checkingDL", "checkingDL", "queuedDL", "downloading", "queuedUP", "uploading"}[t.Status]
	if t.Size > 0 {
		state.Progress = float64(state.Downloaded) / float64(t.Size)
		state.Complete = t.Left == 0 && t.Status != 1 && t.Status != 2 && t.Error != 3
	}
	if t.Status == 0 && state.Complete {
		state.State = "stoppedUP"
	}
	// Tracker reports do not stop a transfer from other peers.
	switch t.Error {
	case 1:
		state.Error = "tracker_warning"
	case 2:
		state.Error = "tracker_error"
	case 3:
		state.State, state.Error = "error", "local_error"
	}
	for _, tag := range t.Labels {
		if value, ok := strings.CutPrefix(tag, transmissionCategory); ok {
			if state.Category != "" || value == "" {
				state.Category = ""
				return state
			}
			state.Category = value
		} else {
			state.Tags = append(state.Tags, tag)
		}
	}
	return state
}

func (a *TransmissionDownloader) Inspect(ctx context.Context, h ExternalHandle) (ExternalState, bool, error) {
	if h.InstanceID != a.instanceID {
		return ExternalState{}, false, ErrExternalConflict
	}
	row, err := a.client.Info(ctx, h.ID)
	if errors.Is(err, bt.ErrTorrentNotFound) {
		return ExternalState{}, false, nil
	}
	if err != nil {
		return ExternalState{}, false, err
	}
	return a.state(row), true, nil
}

func (a *TransmissionDownloader) ListFiles(ctx context.Context, h ExternalHandle) ([]ExternalFile, error) {
	if h.InstanceID != a.instanceID {
		return nil, ErrExternalConflict
	}
	files, err := a.client.Files(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	out := make([]ExternalFile, len(files))
	for i, f := range files {
		out[i] = ExternalFile{Index: i, Name: f.Name, Size: f.Size, Completed: f.Completed, Progress: float64(f.Completed) / float64(f.Size)}
		if f.Wanted {
			out[i].Priority = 1
		}
	}
	return out, nil
}

func (a *TransmissionDownloader) ProbePath(ctx context.Context, root, category string) error {
	rows, err := a.client.List(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		s := a.state(row)
		if !s.Complete || s.Category != category || filepath.Clean(s.SavePath) != root {
			continue
		}
		files, err := a.ListFiles(ctx, s.Handle)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(files, func(f ExternalFile) bool { return f.Priority > 0 && f.Completed != f.Size }) {
			continue
		}
		if err := CompareFiles(root, files); !errors.Is(err, ErrPathUnverified) {
			return err
		}
	}
	return ErrPathUnverified
}

// The runner matches the exact stored nonce, path and selection. Refuse
// controls if the task has since disappeared or lost its ownership markers.
func (a *TransmissionDownloader) controlTarget(ctx context.Context, h ExternalHandle) (bt.TransmissionTorrent, error) {
	if h.InstanceID != a.instanceID {
		return bt.TransmissionTorrent{}, errors.Join(bt.ErrCommandNotSent, ErrExternalConflict)
	}
	row, err := a.client.Info(ctx, h.ID)
	if err != nil {
		return row, errors.Join(bt.ErrCommandNotSent, err)
	}
	state := a.state(row)
	if !transmissionAttempt(state.Tags) || state.Category == "" || !torrentStopped(state.State) && !torrentRunning(state.State) {
		return row, errors.Join(bt.ErrCommandNotSent, ErrExternalConflict)
	}
	return row, nil
}

func (a *TransmissionDownloader) SetFilePriority(ctx context.Context, h ExternalHandle, indexes []int, priority int) error {
	target, err := a.controlTarget(ctx, h)
	if err != nil {
		return err
	}
	return a.client.SetFilePriority(ctx, target, indexes, priority)
}

func (a *TransmissionDownloader) Start(ctx context.Context, h ExternalHandle) error {
	target, err := a.controlTarget(ctx, h)
	if err != nil {
		return err
	}
	return a.client.Start(ctx, target)
}

func (a *TransmissionDownloader) Stop(ctx context.Context, h ExternalHandle) error {
	target, err := a.controlTarget(ctx, h)
	if err != nil {
		return err
	}
	return a.client.Stop(ctx, target)
}

// Cancellation is local. The runner reconciles remaining file selections.
func (a *TransmissionDownloader) Cancel(context.Context, ExternalHandle) error { return nil }
