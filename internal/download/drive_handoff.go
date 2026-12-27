package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/zhinengfan/reelkeeper/internal/download/pack"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

const maxDeliveryMetadata = 64 << 10

var errDeliveryFile = errors.New("download: handoff file or completion evidence is missing, unsafe or changed")
var errHandoffDigest = errors.New("download: handoff digest does not match the completed file")
var errHandoffSource = errors.New("download: cannot confirm the selected handoff file")

type completion struct {
	DriveID string `json:"drive"`
	TMDBID  int64  `json:"tmdb"`
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	File    string `json:"file"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
	Quality string `json:"quality,omitempty"`
}

type deliverySpec struct {
	completion
	Identity      string
	Device, Inode uint64
	Modified      int64
	Remote        *remoteDelivery `json:",omitempty"`
}

func (s deliverySpec) matches(j registry.DownloadJob, d Drive) bool {
	return s.DriveID == d.ID && s.Identity == d.Identity && s.TMDBID == j.TMDBID && s.Season == *j.Season && s.Episode == *j.Episode && s.Bytes > 0 && safeDeliveryName(s.File, s.Season, s.Episode) && (s.Remote == nil || s.Remote.valid(s, d))
}

func safeDeliveryName(file string, season, episode int) bool {
	if !filepath.IsLocal(file) || filepath.Clean(file) != file || strings.ContainsAny(file, "\\:") || strings.IndexFunc(file, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(file), "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".part") || strings.HasSuffix(part, ".tmp") || strings.HasSuffix(part, ".partial") {
			return false
		}
	}
	return pack.DeliveryMatches(file, season, episode, true)
}

func (d Drive) guard() (*libraryfile.RootGuard, error) {
	info, err := os.Lstat(d.Root)
	if err != nil || !info.IsDir() {
		return nil, errDeliveryFile
	}
	return libraryfile.NewRootGuard(d.Root)
}

func (d Drive) handoff(j registry.DownloadJob, maxBytes int64) (deliverySpec, error) {
	var spec deliverySpec
	guard, err := d.guard()
	if err != nil {
		return spec, errDeliveryFile
	}
	name := fmt.Sprintf("%d-s%d-e%d.json", j.TMDBID, *j.Season, *j.Episode)
	file, err := guard.OpenRegular(filepath.Join(d.Root, ".rk-ready", name))
	if errors.Is(err, os.ErrNotExist) && guard.Check() == nil {
		return spec, nil
	}
	if err != nil {
		return spec, errDeliveryFile
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxDeliveryMetadata+1))
	if err != nil || len(data) > maxDeliveryMetadata || guard.Check() != nil {
		return spec, errDeliveryFile
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&spec.completion) != nil || dec.Decode(new(any)) != io.EOF {
		return spec, errDeliveryFile
	}
	spec.Identity = d.Identity
	digest, err := hex.DecodeString(spec.SHA256)
	if !spec.matches(j, d) || spec.Bytes > maxBytes || err != nil || len(digest) != sha256.Size {
		return spec, errDeliveryFile
	}
	spec.SHA256 = strings.ToLower(spec.SHA256)
	err = spec.bind(guard, false)
	return spec, err
}

func (s *deliverySpec) bind(root *libraryfile.RootGuard, manual bool) error {
	src, err := root.OpenRegular(filepath.Join(root.Lexical(), s.File))
	if err != nil {
		return errDeliveryFile
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil || info.Size() <= 0 || !manual && info.Size() != s.Bytes {
		return errDeliveryFile
	}
	dev, ino, ok := deviceInode(info)
	if !ok {
		return errDeliveryFile
	}
	s.Device, s.Inode, s.Modified, s.Bytes = dev, ino, info.ModTime().UnixNano(), info.Size()
	if label := bt.ReleaseResolution(s.File); label != "" {
		if s.Quality != "" && s.Quality != label {
			return errDeliveryFile
		}
		s.Quality = label
	}
	if s.Quality != "" {
		if _, ok := rules.QualityRank(s.Quality); !ok {
			return errDeliveryFile
		}
	}
	return nil
}

func (s deliverySpec) unchanged(src *os.File) bool {
	info, err := src.Stat()
	if err != nil || info.Size() != s.Bytes || info.ModTime().UnixNano() != s.Modified {
		return false
	}
	dev, ino, ok := deviceInode(info)
	return ok && dev == s.Device && ino == s.Inode
}

func (s deliverySpec) copy(ctx context.Context, d Drive, dst io.Writer) (string, error) {
	root, err := d.guard()
	if err != nil {
		return "", errDeliveryFile
	}
	name := filepath.Join(root.Lexical(), s.File)
	src, err := root.OpenRegular(name)
	if err != nil {
		return "", errHandoffSource
	}
	defer src.Close()
	if !s.unchanged(src) {
		return "", errHandoffSource
	}
	h := sha256.New()
	n, err := libraryfile.CopyContext(ctx, io.MultiWriter(h, dst), io.LimitReader(src, s.Bytes))
	if err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if n != s.Bytes || !s.unchanged(src) {
		return "", errHandoffSource
	}
	reopened, err := root.OpenRegular(name)
	if err != nil {
		return "", errHandoffSource
	}
	defer reopened.Close()
	if !s.unchanged(reopened) {
		return "", errHandoffSource
	}
	if s.SHA256 != "" && s.SHA256 != sum {
		return "", errHandoffDigest
	}
	return sum, nil
}

func (r *Runner) planHandoff(ctx context.Context, now time.Time, req ManualRequest) (ManualBatch, error) {
	if req.All || len(req.Episodes) != 1 || req.DriveID == "" || !safeDeliveryName(req.File, req.Season, req.Episodes[0]) {
		return ManualBatch{}, errDeliveryFile
	}
	var d Drive
	local := *r
	if req.Source == rules.SourceKindBT {
		bound, ok := r.withInstance(req.DriveID)
		if !ok {
			return ManualBatch{}, errTarget
		}
		local = *bound
		local.delivery = bound.downloadFolder()
		d = *local.delivery
		local.kinds = []string{rules.SourceKindBT}
		for _, private := range []string{r.cfg.PrivateDir, r.cfg.StagingDir, r.cfg.MediaRoot, r.cfg.LockDir} {
			if libraryfile.WithinRoot(private, d.Root) || libraryfile.WithinRoot(d.Root, private) {
				return ManualBatch{}, errDeliveryFile
			}
		}
	} else {
		for _, drive := range r.cfg.Drives {
			if req.DriveID == drive.ID && drive.Root != "" {
				d = drive
				break
			}
		}
		if d.ID == "" {
			return ManualBatch{}, errTarget
		}
		local.cfg.Drives = []Drive{d}
		local.kinds = []string{rules.SourceKindPan}
	}
	check := req
	check.LocalPreview, check.DryRun = true, true
	batch, err := local.planManual(ctx, now, check)
	if err != nil {
		return batch, err
	}
	root, err := d.guard()
	if err != nil {
		return batch, errDeliveryFile
	}
	spec := deliverySpec{completion: completion{DriveID: d.ID, TMDBID: req.TMDBID, Season: req.Season, Episode: req.Episodes[0], File: req.File}, Identity: d.Identity}
	if spec.bind(root, true) != nil || spec.Bytes > r.policyConfig().MaxEpisodeBytes() {
		return batch, errDeliveryFile
	}
	spec.SHA256, err = spec.copy(ctx, d, io.Discard)
	if err != nil {
		return batch, errDeliveryFile
	}
	batch.Files = []ImportFile{{Name: filepath.Base(req.File), Bytes: spec.Bytes, Episode: spec.Episode, Selected: true}}
	if req.DryRun {
		return batch, nil
	}
	stored, err := r.privateRecord(ctx, spec)
	if err != nil {
		return batch, err
	}
	local.handoff = &stored
	return local.planManual(ctx, now, req)
}
