package download

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/download/pack"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

const MaxTorrentBytes = 16 << 20

var ErrTorrentSelection = errors.New("download: torrent does not cover the eligible selection")

type ImportFile struct {
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	Episode  int    `json:"episode,omitempty"`
	Selected bool   `json:"selected"`
}

type torrentInput struct {
	bytes    []byte
	payloads PayloadStore
	stored   *StoredPayload
}

func (i torrentInput) Search(ctx context.Context, _ SearchQuery) ([]Candidate, error) {
	raw := i.bytes
	if i.stored != nil {
		var err error
		raw, err = i.payloads.Read(ctx, i.stored.Ref, i.stored.SHA256)
		if err != nil {
			return nil, err
		}
	}
	files, err := bt.TorrentManifest(raw)
	if err != nil {
		return nil, err
	}
	title, _, _ := strings.Cut(files[0].Name, "/")
	size, _ := bt.ValidateManifest(files)
	return []Candidate{{Title: title, Indexer: "local", MediaType: "tv", Size: size, Seeders: -1, Quality: bt.ReleaseResolution(title),
		PayloadKind: "torrent", Payload: raw, Imported: true}}, nil
}

func (i torrentInput) Hydrate(ctx context.Context, c *Candidate) error {
	return (ReleaseIndex{}).Hydrate(ctx, c)
}

func (r *Runner) importTorrent(ctx context.Context, now time.Time, req ManualRequest) (ManualBatch, error) {
	var empty ManualBatch
	if len(req.Torrent) == 0 || len(req.Torrent) > MaxTorrentBytes {
		return empty, errors.New("download: provide a nonempty .torrent file up to 16 MiB")
	}
	if !req.DryRun && !req.AcceptUnknownSeeders {
		return empty, errors.New("download: seeders unknown on local torrents; explicitly accept unknown seeders for this import")
	}
	files, err := bt.TorrentManifest(req.Torrent)
	if err != nil {
		return empty, fmt.Errorf("download: a verified v1 torrent manifest is required: %w", err)
	}
	identified, _, err := pack.Identify(req.Season, files)
	if err != nil {
		return empty, err
	}
	preview := *r
	preview.kinds = []string{rules.SourceKindBT}
	preview.cfg.Indexer = torrentInput{bytes: req.Torrent}
	check := req
	check.DryRun = true
	batch, err := preview.planManual(ctx, now, check)
	if err != nil {
		return batch, err
	}
	byName := map[string]int{}
	for ep, file := range identified {
		byName[file.Name] = ep
	}
	chosen := map[int]bool{}
	for _, c := range batch.Candidates {
		if len(files) == 1 && len(c.Confirmed) == 1 {
			byName[files[0].Name] = c.Confirmed[0]
		}
		for _, ep := range c.Selected {
			chosen[ep] = true
		}
	}
	for _, file := range files {
		ep := byName[file.Name]
		batch.Files = append(batch.Files, ImportFile{Name: decision.DisplayName(file.Name), Bytes: file.Size, Episode: ep, Selected: chosen[ep]})
	}
	if req.DryRun && !req.RestrictedAgent {
		return batch, nil
	}
	if len(chosen) == 0 {
		return batch, ErrTorrentSelection
	}
	var episodes []int
	for _, item := range batch.Plans {
		if item.SkipReason != "" {
			continue
		}
		if !chosen[item.Episode] {
			return batch, fmt.Errorf("%w: episode %d is not eligible in this torrent", ErrTorrentSelection, item.Episode)
		}
		episodes = append(episodes, item.Episode)
	}
	if req.DryRun {
		return batch, nil
	}
	stored, err := r.cfg.Payloads.Put(ctx, "import", req.Torrent)
	if err != nil {
		return batch, err
	}
	confirmed := *r
	confirmed.kinds = preview.kinds
	confirmed.input = &stored
	req.All, req.Episodes = false, episodes
	return confirmed.planManual(ctx, now, req)
}
