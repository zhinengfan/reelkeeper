package download

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

// Download Center exposes task IDs and optional select_files, but the CLI
// does not establish atomic selection or distinguish a new task from a duplicate.
var ErrFNOSManualHandoff = fmt.Errorf("%w: fnOS cannot confirm task ownership. "+
	"Check Download Center for an existing task before adding one. Use the configured folder. "+
	"Skip packs unless you can select only the authorized episodes before starting. "+
	"Hand off only completed files", ErrUnsupported)

var errFNOSNotSent = errors.Join(bt.ErrCommandNotSent, ErrFNOSManualHandoff)

type FNOSDownloader struct {
	instanceID string
	client     *bt.FNOSClient
}

func NewFNOSDownloader(id string, client *bt.FNOSClient) (*FNOSDownloader, error) {
	if strings.TrimSpace(id) == "" || client == nil {
		return nil, errors.New("download: fnOS client and instance id are required")
	}
	return &FNOSDownloader{instanceID: id, client: client}, nil
}

func (a *FNOSDownloader) Kind() string                                     { return "bt" }
func (a *FNOSDownloader) InstanceID() string                               { return a.instanceID }
func (a *FNOSDownloader) Capabilities() Capabilities                       { return Capabilities{} }
func (a *FNOSDownloader) Probe(ctx context.Context) error                  { return a.client.Probe(ctx) }
func (a *FNOSDownloader) SelectionSupported(context.Context) (bool, error) { return false, nil }

func (a *FNOSDownloader) ProbePath(ctx context.Context, root, _ string) error {
	rows, err := a.client.CompletedFiles(ctx, root)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return ErrPathUnverified
	}
	files := make([]ExternalFile, len(rows))
	for i, f := range rows {
		files[i] = ExternalFile{Name: f.Name, Size: f.Size, Progress: f.Progress, Priority: *f.Priority}
	}
	return CompareFiles(root, files)
}

func (a *FNOSDownloader) Inspect(context.Context, ExternalHandle) (ExternalState, bool, error) {
	return ExternalState{}, false, ErrFNOSManualHandoff
}

func (a *FNOSDownloader) ListFiles(context.Context, ExternalHandle) ([]ExternalFile, error) {
	return nil, ErrFNOSManualHandoff
}

func (a *FNOSDownloader) Submit(context.Context, SubmitRequest) error {
	return errFNOSNotSent
}

func (a *FNOSDownloader) SetFilePriority(context.Context, ExternalHandle, []int, int) error {
	return errFNOSNotSent
}

func (a *FNOSDownloader) Start(context.Context, ExternalHandle) error {
	return errFNOSNotSent
}

func (a *FNOSDownloader) Stop(context.Context, ExternalHandle) error {
	return errFNOSNotSent
}

func (a *FNOSDownloader) Cancel(context.Context, ExternalHandle) error {
	return ErrFNOSManualHandoff
}
