package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/download/pack"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type selectionError string

func (e selectionError) Error() string { return string(e) }

const (
	invalidSelection selectionError = "invalid_manifest"
	unowned          selectionError = "external_conflict"
	unconfirmed      selectionError = "selection_unconfirmed"
	pausedSelection  selectionError = "manual_pause"
	changedSelection selectionError = "selection_changed"
)

func selectionReason(err error) string {
	var code selectionError
	if errors.As(err, &code) {
		return string(code)
	}
	return "selection_pending"
}

type transfer struct {
	runner    *Runner
	driver    FileSelector
	row       registry.DownloadTorrent
	handle    ExternalHandle
	bindings  []store.TorrentBinding
	manifest  map[string]int64
	requested map[string]bool
}

func (r *Runner) loadTransfer(ctx context.Context, hash string) (*transfer, error) {
	d, ok := r.cfg.Adapter.(FileSelector)
	if !ok {
		return nil, selectionError("file_selection_unavailable")
	}
	row, err := r.cfg.Store.GetDownloadTorrentByIdentity(ctx, r.cfg.AdapterKind, r.cfg.AdapterInstanceID, hash)
	if err != nil {
		return nil, err
	}
	if row.SelectionState == "" || row.Ownership == registry.TorrentOwnershipExternal || row.ExpectedSavePath == nil || *row.ExpectedSavePath != r.cfg.SavePath || row.ExpectedCategory == nil || *row.ExpectedCategory != r.cfg.Category {
		return nil, unowned
	}
	bindings, err := r.cfg.Store.TorrentBindings(ctx, row)
	if err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		return nil, invalidSelection
	}
	for _, b := range bindings {
		if b.Route != "" && !r.matchesSelectionTarget(b) {
			return nil, unowned
		}
	}
	return &transfer{runner: r, driver: d, row: row, handle: r.adapterHandle(hash), bindings: bindings}, nil
}

// A bound pack uses only the saved BT target, even if a spare drive is gone.
func (r *Runner) matchesSelectionTarget(b store.TorrentBinding) bool {
	var route jobRoute
	if json.Unmarshal([]byte(b.Route), &route) != nil || !route.includesBT() || route.ShareRef != "" || route.Handoff != nil {
		return false
	}
	if route.Torrent != nil && (len(route.Kinds) != 1 || b.Authorization != registry.JobAuthorizationManual || route.Torrent.SHA256 != b.PayloadSHA256) {
		return false
	}
	return route.matchesBTTarget(r)
}

func (t *transfer) submitted() bool {
	for _, b := range t.bindings {
		if b.Submitted {
			return true
		}
	}
	return false
}

func (t *transfer) owns(state ExternalState) bool {
	if !exactExternalState(state, t.handle, t.runner.cfg.SavePath, t.runner.cfg.Category) {
		return false
	}
	for _, b := range t.bindings {
		if b.Submitted && strings.HasPrefix(b.Tag, "rk-attempt-") && len(b.Tag) == len("rk-attempt-")+32 && slices.Contains(state.Tags, b.Tag) {
			return true
		}
	}
	return false
}

func (t *transfer) readManifest(ctx context.Context) error {
	if t.manifest != nil {
		return nil
	}
	first := t.bindings[0]
	payload, err := t.runner.cfg.Payloads.Read(ctx, first.PayloadRef, first.PayloadSHA256)
	if err != nil {
		return err
	}
	hash, err := bt.InfoHashV1(payload)
	if err != nil || hash != t.handle.ID {
		return invalidSelection
	}
	files, err := bt.TorrentManifest(payload)
	if err != nil {
		return invalidSelection
	}
	identified, _, err := pack.Identify(first.Season, files)
	if err != nil {
		return invalidSelection
	}
	for _, b := range t.bindings {
		if b.TMDBID != first.TMDBID || b.Season != first.Season || b.Bytes <= 0 || identified[b.Episode] != (pack.File{Name: b.Name, Size: b.Bytes}) {
			return invalidSelection
		}
	}
	t.manifest = make(map[string]int64, len(files))
	for _, f := range files {
		t.manifest[f.Name] = f.Size
	}
	return nil
}

// File order is not stable in the Web API. Match by exact path and size,
// then use the reported index for filePrio and for subsequent comparisons.
func (t *transfer) readFiles(ctx context.Context) ([]ExternalFile, error) {
	if err := t.readManifest(ctx); err != nil {
		return nil, err
	}
	files, err := t.runner.cfg.Adapter.ListFiles(ctx, t.handle)
	if err != nil {
		return nil, err
	}
	if len(files) != len(t.manifest) {
		return nil, invalidSelection
	}
	seen := map[string]bool{}
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b ExternalFile) int { return strings.Compare(a.Name, b.Name) })
	indexes := map[int]bool{}
	for _, f := range files {
		if f.Size <= 0 || t.manifest[f.Name] != f.Size || seen[f.Name] || f.Index < 0 || indexes[f.Index] || (f.Priority != 0 && f.Priority != 1) {
			return nil, invalidSelection
		}
		seen[f.Name], indexes[f.Index] = true, true
	}
	if t.row.SelectionHash == "" {
		if t.row.SelectionState != "staged" {
			return nil, changedSelection
		}
		for _, f := range files {
			if f.Priority != 1 {
				return nil, changedSelection
			}
		}
	} else if fileFingerprint(files) != t.row.SelectionHash {
		return nil, changedSelection
	}
	return files, nil
}

func fileFingerprint(files []ExternalFile) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%d:%d:%d:%q\n", f.Index, f.Priority, f.Size, f.Name)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (t *transfer) wanted(ctx context.Context, files []ExternalFile, firstStart bool) (map[string]bool, error) {
	byName := make(map[string]ExternalFile, len(files))
	for _, f := range files {
		byName[f.Name] = f
	}
	wanted := map[string]bool{}
	for _, b := range t.bindings {
		if !b.Current || b.LedgerState == registry.AttemptEpisodeRejected || b.LedgerState == registry.AttemptEpisodeWithdrawn {
			continue
		}
		f := byName[b.Name]
		if b.Index != nil && *b.Index != f.Index {
			return nil, changedSelection
		}
		published := b.LedgerState == registry.AttemptEpisodePublished && b.JobState == registry.JobIngesting
		if published || b.LedgerState == registry.AttemptEpisodeRegistered || b.LedgerState == registry.AttemptEpisodeRetired {
			if f.Progress != 1 {
				return nil, changedSelection
			}
			if f.Priority == 1 {
				wanted[b.Name] = true
			}
			continue
		}
		if b.JobState.ClosesCoordinate() {
			continue
		}
		job, err := t.runner.cfg.Store.GetJob(ctx, b.JobID)
		if err != nil {
			return nil, err
		}
		if b.LedgerState == registry.AttemptEpisodePlanned && job.Paused() {
			continue
		}
		auth, err := t.runner.authorize(ctx, job)
		// A missing snapshot can defer a new selection, never withdraw a running one.
		if errors.Is(err, errFavoritePending) && (firstStart || f.Priority == 0) {
			continue
		}
		if deniedGrant(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !auth.decision.Allows(rules.SourceKindBT) || !auth.config.AllowPack.Allows(job.Authorization == registry.JobAuthorizationManual) ||
			f.Size > auth.config.MaxEpisodeBytes() || auth.quality.Rejection(b.Quality) != "" {
			continue
		}
		wanted[b.Name] = true
	}
	return wanted, nil
}

func (r *Runner) boundFile(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, state ExternalState) (ExternalFile, error) {
	t, err := r.loadTransfer(ctx, *attempt.ExternalID)
	if err != nil {
		return ExternalFile{}, err
	}
	if !t.owns(state) {
		return ExternalFile{}, unowned
	}
	if t.row.SelectionState != "running" {
		return ExternalFile{}, unconfirmed
	}
	files, err := t.readFiles(ctx)
	if err != nil {
		return ExternalFile{}, err
	}
	for _, b := range t.bindings {
		if b.AttemptID != attempt.ID || !b.Current || b.JobID != job.ID || b.LedgerState == registry.AttemptEpisodeRejected {
			continue
		}
		for _, f := range files {
			if f.Name == b.Name && f.Priority == 1 && (b.Index == nil || *b.Index == f.Index) {
				return f, nil
			}
		}
	}
	return ExternalFile{}, changedSelection
}
