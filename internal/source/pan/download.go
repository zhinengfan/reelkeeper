package pan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// DownloadRequest and DownloadResult are the lifecycle contract. Keeping one
// definition (instead of a second copy here) is what lets *Downloader satisfy
// lifecycle.Downloader directly: the engine dispatches kind=pan sources to it
// without importing this package.
type (
	DownloadRequest = lifecycle.DownloadRequest
	DownloadResult  = lifecycle.DownloadResult
)

// Downloader copies a show from an rclone mount into the NAS-local media
// library and then deletes the cloud copy to free quota.
//
// A non-SVIP
// Quark account cannot direct-play (飞牛 reports 「网盘限制非会员操作」), and the
// free quota is only 10 GB, so the mount is a staging area, not a library.
//
// Why copy first, delete after: a failed copy must never lose the source. Every
// file is copied through a temp file, its size is verified against the source,
// and only after the whole set succeeded is the mount directory removed.
//
// Memory: files are streamed with io.Copy (32 KiB buffer), never read into
// memory, so copying a 20 GB season costs the same as copying a 20 MB file.
type Downloader struct {
	// MountRoot is the default rclone mount root, e.g.
	// /mnt/example-drive. DownloadRequest.MountRoot overrides it.
	MountRoot string

	// MediaRoot is the default NAS-local library root, e.g.
	// /srv/reelkeeper/media. DownloadRequest.MediaRoot overrides it.
	MediaRoot string

	// FreeSpace is a test seam for the pre-flight disk check; nil means
	// defaultFreeSpace (statfs). It must report bytes available on the
	// filesystem that contains path.
	FreeSpace func(path string) (int64, error)

	// RemoveAll is a test seam for source deletion; nil means os.RemoveAll.
	RemoveAll func(path string) error
}

// NewDownloader returns a Downloader with the usual production defaults.
func NewDownloader(mountRoot, mediaRoot string) *Downloader {
	return &Downloader{MountRoot: mountRoot, MediaRoot: mediaRoot}
}

// minFreeRatioNumerator / minFreeRatioDenominator encode the headroom required
// before a download starts: the target filesystem must have at least 1.2× the
// new bytes free, so a copy that also grows the library does not fill the disk
// halfway through. The check uses integer math: ceil(total × 12 / 10), which is
// exactly the documented bound.
const minFreeRatioNumerator = 12
const minFreeRatioDenominator = 10

// downloadEntry is one regular file to copy.
type downloadEntry struct {
	src  string // absolute source path inside the mount
	rel  string // path relative to the show directory, used verbatim in the library
	info os.FileInfo
}

var (
	reSxxExx   = regexp.MustCompile(`(?i)s(\d{1,2})[.\s_-]*e(\d+)`)
	reChineseE = regexp.MustCompile(`第\s*(\d+)\s*[集话話]`)
)

// Download copies the show at req.MountPath into
// {MediaRoot}/{tv|movies}/{剧名} ({年份})/ and, when DeleteAfterCopy is set,
// removes the cloud copy after every file has been verified.
//
// Failure contract:
//   - a copy failure returns an error and never deletes the source;
//   - a delete failure is a warning, not an error: the files are already safe;
//   - too little free space is an error before any file is written.
func (d *Downloader) Download(ctx context.Context, req DownloadRequest) (*DownloadResult, error) {
	result := &DownloadResult{}
	if err := ctx.Err(); err != nil {
		return result, fmt.Errorf("pan download: %w", err)
	}
	if req.Title == nil {
		return result, errors.New("pan download: title is nil")
	}

	mountRoot := firstNonBlank(req.MountRoot, d.defaultMountRoot())
	mediaRoot := firstNonBlank(req.MediaRoot, d.defaultMediaRoot())
	sourceRoot, err := resolveSourceRoot(mountRoot, req.MountPath)
	if err != nil {
		return result, err
	}
	if strings.TrimSpace(mediaRoot) == "" {
		return result, errors.New("pan download: media root is empty")
	}
	if !filepath.IsAbs(mediaRoot) {
		return result, fmt.Errorf("pan download: media root %q must be an absolute NAS-local path", mediaRoot)
	}

	entries, err := collectEntries(sourceRoot)
	if err != nil {
		return result, err
	}
	hasVideo := false
	var total int64
	for _, entry := range entries {
		total += entry.info.Size()
		if libraryfile.IsVideoExt(entry.rel, libraryfile.MediaExtPan) {
			if entry.info.Size() == 0 {
				return result, fmt.Errorf("pan download: video file %q is empty", entry.rel)
			}
			hasVideo = true
		}
	}
	if !hasVideo {
		return result, fmt.Errorf("pan download: %q contains no video files", sourceRoot)
	}

	if err := os.MkdirAll(mediaRoot, 0o755); err != nil {
		return result, fmt.Errorf("pan download: create media root %q: %w", mediaRoot, err)
	}
	guard, err := libraryfile.NewRootGuard(mediaRoot)
	if err != nil {
		return result, err
	}
	targetDir := filepath.Join(mediaRoot, librarySubdir(req.Title.MediaType), libraryfile.TitleDirName(req.Title))
	if _, _, err := libraryfile.EnsureDirWithinRoot(guard, targetDir); err != nil {
		return result, err
	}
	// The title directory itself must be a real directory. A symlink there can
	// point at another title's folder or outside the library, and every file below
	// would be published through it.
	if info, err := os.Lstat(targetDir); err != nil {
		return result, fmt.Errorf("pan download: inspect media directory %q: %w", targetDir, err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return result, fmt.Errorf("pan download: media directory %q is a symlink or not a directory (mode %s); refusing to publish through it",
			targetDir, info.Mode())
	}

	free, err := d.freeSpace(targetDir)
	if err != nil {
		return result, fmt.Errorf("pan download: check free space on %q: %w", targetDir, err)
	}
	required := func(total int64) int64 {
		return (total*minFreeRatioNumerator + minFreeRatioDenominator - 1) / minFreeRatioDenominator
	}
	if free < required(total) {
		for _, entry := range entries {
			reuse, err := libraryfile.CanReuseContent(ctx, guard, entry.src, filepath.Join(targetDir, entry.rel))
			if err != nil {
				return result, err
			}
			if reuse {
				total -= entry.info.Size()
			}
		}
	}
	if total > 0 && free < required(total) {
		return result, fmt.Errorf("pan download: not enough free space on %q: need %d bytes (1.2×%d), have %d",
			targetDir, required(total), total, free)
	}

	now := time.Now().Unix()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, fmt.Errorf("pan download: %w", err)
		}
		destination := filepath.Join(targetDir, entry.rel)
		if !libraryfile.WithinRoot(targetDir, destination) {
			return result, fmt.Errorf("pan download: %q escapes the media directory", entry.rel)
		}
		if !entry.unchanged() {
			return result, fmt.Errorf("pan download: size mismatch or source changed: %q", entry.rel)
		}
		video := libraryfile.IsVideoExt(entry.rel, libraryfile.MediaExtPan)
		published, err := libraryfile.PublishCopyIdempotent(ctx, guard, entry.src, destination, !video)
		if err != nil {
			return result, err
		}
		result.Bytes += published.Size
		if published.Adopted {
			result.Reused++
		}

		if video {
			result.Files = append(result.Files, newArtifact(req.Title, destination, entry.rel, now))
			// The staging file this copy read (or proved identical): the staging
			// audit uses it to show the mount directory is exactly this copy's.
			result.SourceFiles = append(result.SourceFiles, entry.src)
		}
	}

	if req.DeleteAfterCopy {
		for _, entry := range entries {
			if !entry.unchanged() {
				return result, fmt.Errorf("pan download: source changed before deletion: %q", entry.rel)
			}
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		removeFn := d.RemoveAll
		if removeFn == nil {
			removeFn = os.RemoveAll
		}
		if err := removeFn(sourceRoot); err != nil {
			// The library copy is already verified; losing the chance to free
			// quota is a warning, not a failed materialization.
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("source directory retained after copy, cloud space not freed: %v", err))
		} else {
			result.Deleted = len(entries)
		}
	}
	return result, nil
}

func (d *Downloader) defaultMountRoot() string {
	if d == nil {
		return ""
	}
	return d.MountRoot
}

func (d *Downloader) defaultMediaRoot() string {
	if d == nil {
		return ""
	}
	return d.MediaRoot
}

func (d *Downloader) freeSpace(path string) (int64, error) {
	if d != nil && d.FreeSpace != nil {
		return d.FreeSpace(path)
	}
	return defaultFreeSpace(path)
}

// resolveSourceRoot turns MountRoot + MountPath into one absolute directory
// (or single file) and rejects any path that escapes the mount. MountPath is
// the pan source locator and can be absolute when the caller already joined it.
func resolveSourceRoot(mountRoot, mountPath string) (string, error) {
	mountPath = strings.TrimSpace(mountPath)
	if mountPath == "" {
		return "", errors.New("pan download: mount path is empty")
	}
	if strings.ContainsRune(mountPath, 0) {
		return "", errors.New("pan download: mount path contains NUL")
	}
	cleaned := filepath.Clean(filepath.FromSlash(mountPath))

	if filepath.IsAbs(cleaned) {
		if root := strings.TrimSpace(mountRoot); root != "" {
			root = filepath.Clean(root)
			if root == cleaned {
				return "", fmt.Errorf("pan download: mount path %q is the mount root itself; refusing to copy/delete the whole mount", cleaned)
			}
			if !libraryfile.WithinRoot(root, cleaned) {
				return "", fmt.Errorf("pan download: path %q is outside mount root %q", cleaned, root)
			}
		} else if cleaned == string(os.PathSeparator) {
			return "", errors.New("pan download: refusing the filesystem root as a source path")
		}
		return cleaned, nil
	}
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("pan download: mount path %q escapes the mount root", mountPath)
	}
	if strings.TrimSpace(mountRoot) == "" {
		return "", errors.New("pan download: mount root is empty")
	}
	root := filepath.Clean(mountRoot)
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("pan download: mount root %q must be absolute", mountRoot)
	}
	return filepath.Join(root, cleaned), nil
}

// collectEntries lists every regular file under root (or the single file
// itself), keeping the relative path so subtitles and extras land beside their
// episode. Symlinks are skipped: a symlink could point outside the mount.
func collectEntries(root string) ([]downloadEntry, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("pan download: stat source %q: %w", root, err)
	}
	if info.Mode().IsRegular() {
		base := filepath.Base(root)
		return []downloadEntry{{src: root, rel: base, info: info}}, nil
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("pan download: source %q is neither a directory nor a regular file", root)
	}

	entries := make([]downloadEntry, 0, 16)
	err = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return fmt.Errorf("relative path of %q: %w", path, relErr)
		}
		if rel == "." {
			return nil
		}
		entries = append(entries, downloadEntry{src: path, rel: rel, info: info})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("pan download: walk %q: %w", root, err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("pan download: %q contains no files", root)
	}
	return entries, nil
}

// newArtifact records one downloaded video as a real file (kind=mp4, matching
// registry.Artifact's vocabulary even when the container is mkv/avi: 飞牛
// treats every landed video the same way). The SxxExx coordinates are parsed
// from the original file name; an unnumbered file keeps NULL coordinates.
func newArtifact(title *registry.Title, path, rel string, now int64) registry.Artifact {
	kind := "mp4"
	scanned := false
	artifact := registry.Artifact{
		Path:      &path,
		Kind:      &kind,
		WrittenAt: &now,
		Scanned:   &scanned,
	}
	if title.TMDBID != 0 {
		tmdbID := title.TMDBID
		artifact.TMDBID = &tmdbID
	}
	if season, episode, ok := parseEpisodeFromName(filepath.Base(rel)); ok {
		seasonCopy, episodeCopy := season, episode
		artifact.Season = &seasonCopy
		artifact.Episode = &episodeCopy
	}
	return artifact
}

// parseEpisodeFromName extracts SxxExx (or 第N集) from a downloaded file name.
func parseEpisodeFromName(name string) (season, episode int, ok bool) {
	if groups := reSxxExx.FindStringSubmatch(name); groups != nil {
		season, _ = strconv.Atoi(groups[1])
		episode, err := strconv.Atoi(groups[2])
		if err == nil && episode > 0 {
			if season < 1 {
				season = 1
			}
			return season, episode, true
		}
	}
	if groups := reChineseE.FindStringSubmatch(name); groups != nil {
		if episode, err := strconv.Atoi(groups[1]); err == nil && episode > 0 {
			return 1, episode, true
		}
	}
	return 0, 0, false
}

// librarySubdir maps media_type to 飞牛's library directory (fact #18). Pan
// materialization is primarily for tv series; movies stay in movies/ so 飞牛 does not
// scrape them as TV.
func librarySubdir(mediaType string) string {
	if mediaType == "movie" {
		return "movies"
	}
	return "tv"
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (e downloadEntry) unchanged() bool {
	current, err := os.Lstat(e.src)
	return err == nil && os.SameFile(current, e.info) && current.Size() == e.info.Size() && current.ModTime().Equal(e.info.ModTime())
}
