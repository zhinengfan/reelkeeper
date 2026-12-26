package drive

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
)

// Fetch writes to a private, attempt-specific staging root outside the media
// library. A completed item can be inspected after a lost response. A partial
// item is never overwritten, resumed by name, or accepted based on size alone.
func (d *Official) Fetch(ctx context.Context, target OfficialTarget, stage string) (OfficialFetch, error) {
	r := OfficialFetch{State: NotSent}
	unlock, err := d.acquire(ctx)
	if err != nil {
		return r, err
	}
	defer unlock()
	root, err := d.fetchRoot(target, stage)
	if err != nil {
		return r, err
	}
	dir := filepath.Join(root.Real(), target.Ref)
	if _, err := os.Lstat(dir); err == nil || !errors.Is(err, os.ErrNotExist) {
		return d.inspectFetch(ctx, target, root)
	}
	if _, err := d.runtime(ctx); err != nil {
		return r, err
	}
	if err := d.verifyTarget(ctx, target); err != nil {
		return r, err
	}
	if root.Check() != nil || os.Mkdir(dir, 0700) != nil {
		return r, ErrOfficialStage
	}
	reserved, err := os.Lstat(dir)
	if err != nil || !reserved.IsDir() {
		return r, ErrOfficialStage
	}
	local := filepath.Join(root.Real(), d.fetchPath(target))
	var started bool
	if d.cfg.Provider == "baidu" {
		started, err = d.baiduFetch(ctx, target, dir, local)
	} else {
		started, err = d.quarkFetch(ctx, target, dir, local)
	}
	if !started {
		// Only remove our own empty reservation if the child never ran.
		if root.CheckDir(dir, reserved) == nil {
			_ = os.Remove(dir)
		}
		return r, err
	}
	r.State = Unknown
	if err != nil {
		return r, err
	}
	if err := d.verifyTarget(ctx, target); err != nil {
		return r, err
	}
	sum, err := d.digest(ctx, root, target, true)
	if err != nil {
		return r, err
	}
	// The marker is separate from the provider's file. It is written only
	// after the CLI result, remote version and local bytes all agree.
	if root.CheckDir(dir, reserved) != nil {
		return r, ErrOfficialStage
	}
	if err := writeOfficialMarker(dir, target.Ref, sum); err != nil {
		return r, err
	}
	return OfficialFetch{State: Confirmed, RelativePath: d.fetchPath(target), Size: target.Size, SHA256: sum}, nil
}

func (d *Official) verifyTarget(ctx context.Context, t OfficialTarget) error {
	if err := d.checkAccount(ctx); err != nil {
		return err
	}
	files, err := d.destinationFiles(ctx)
	if err != nil {
		return err
	}
	f, ok := files[t.Name]
	if !ok || f.ID != t.ID || f.Size != t.Size || f.Version != t.Version {
		return ErrOfficialEvidence
	}
	return nil
}

func (d *Official) fetchRoot(t OfficialTarget, stage string) (*libraryfile.RootGuard, error) {
	if t.Ref != d.targetRef(t) || t.SourceRef == "" || !officialName(t.Name) ||
		!officialID.MatchString(t.ID) || t.Version == "" || t.Size <= 0 {
		return nil, ErrOfficialEvidence
	}
	return officialPrivateDir(stage)
}

func (d *Official) fetchPath(t OfficialTarget) string {
	if d.cfg.Provider == "quark" {
		return filepath.Join(t.Ref, ".quarkclouddrive", t.Name)
	}
	return filepath.Join(t.Ref, t.Name)
}

func writeOfficialMarker(dir, ref, sum string) error {
	f, err := os.OpenFile(filepath.Join(dir, ".complete"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ErrOfficialStage
	}
	_, err = io.WriteString(f, ref+"\n"+sum+"\n")
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return ErrOfficialStage
	}
	return nil
}

// InspectFetch only reads local evidence. A missing completion marker after a
// crash does not prove that a fetch was never sent.
func (d *Official) InspectFetch(ctx context.Context, target OfficialTarget, stage string) (OfficialFetch, error) {
	root, err := d.fetchRoot(target, stage)
	if err != nil {
		return OfficialFetch{State: Unknown}, err
	}
	return d.inspectFetch(ctx, target, root)
}

func (d *Official) inspectFetch(ctx context.Context, t OfficialTarget, root *libraryfile.RootGuard) (OfficialFetch, error) {
	r := OfficialFetch{State: Unknown}
	f, err := root.OpenRegular(filepath.Join(root.Real(), t.Ref, ".complete"))
	if err != nil {
		return r, ErrOfficialStage
	}
	defer f.Close()
	info, err := f.Stat()
	const markerBytes = 2 * (2*sha256.Size + 1)
	if err != nil || !singleOfficialLink(info) || info.Size() != markerBytes {
		return r, ErrOfficialStage
	}
	marker, err := io.ReadAll(io.LimitReader(f, markerBytes+1))
	if err != nil {
		return r, ErrOfficialStage
	}
	path := d.fetchPath(t)
	sum, err := d.digest(ctx, root, t, false)
	if err != nil {
		return r, err
	}
	if string(marker) != t.Ref+"\n"+sum+"\n" {
		return r, ErrOfficialStage
	}
	return OfficialFetch{State: Confirmed, RelativePath: path, Size: t.Size, SHA256: sum}, nil
}

type officialFileReader struct {
	ctx  context.Context
	file *os.File
}

func (r officialFileReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(p)
}

func (d *Official) digest(ctx context.Context, root *libraryfile.RootGuard, target OfficialTarget, sync bool) (string, error) {
	path := filepath.Join(root.Real(), d.fetchPath(target))
	f, err := root.OpenRegular(path)
	if err != nil {
		return "", ErrOfficialStage
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !singleOfficialLink(before) || before.Size() != target.Size {
		return "", ErrOfficialStage
	}
	h := sha256.New()
	var dst io.Writer = h
	// MD5 is bdpan's file checksum. Local recovery always uses SHA-256.
	checkBaidu := d.cfg.Provider == "baidu" && strings.HasPrefix(target.Version, "hash:")
	checksum := md5.New()
	if checkBaidu {
		dst = io.MultiWriter(dst, checksum)
	}
	n, err := io.CopyN(dst, officialFileReader{ctx, f}, target.Size)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || n != target.Size || checkBaidu && "hash:"+officialRef(hex.EncodeToString(checksum.Sum(nil))) != target.Version {
		return "", ErrOfficialStage
	}
	if sync && f.Sync() != nil {
		return "", ErrOfficialStage
	}
	current, err := root.OpenRegular(path)
	if err != nil {
		return "", ErrOfficialStage
	}
	defer current.Close()
	after, err := current.Stat()
	if err != nil || !singleOfficialLink(after) || !os.SameFile(before, after) ||
		before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return "", ErrOfficialStage
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
