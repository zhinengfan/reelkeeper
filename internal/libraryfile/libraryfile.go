// Package libraryfile names, inspects and publishes files in the media library.
package libraryfile

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// StrmShape is the address shape found in a strm file.
type StrmShape string

const (
	// ShapeStable is the stable address: /hls?tmdb=&type=&season=&ep=. It
	// names the work, not a site, so the coordinates in the file are
	// trustworthy even after the deployment moves.
	ShapeStable StrmShape = "stable"
	// ShapeUnknown means the content is not an rk strm address at all.
	ShapeUnknown StrmShape = "unknown"
)

// Ownership is what a strm file claims about itself.
type Ownership struct {
	Shape StrmShape
	// URL is the first non-empty line of the file (the whole file in practice).
	URL       string
	TMDBID    int64
	MediaType string
	Season    int
	Episode   int
}

// Managed reports whether the file carries the rk playback address.
func (o Ownership) Managed() bool { return o.Shape == ShapeStable }

// MatchesCoordinates reports whether the file names the registered episode.
func (o Ownership) MatchesCoordinates(tmdbID int64, season, episode int) bool {
	return o.Managed() && o.TMDBID == tmdbID && o.Season == season && o.Episode == episode
}

// DisplayName is the title name used for the media directory and the strm file
// name: Chinese first, English as the fallback.
func DisplayName(title *registry.Title) string {
	if title == nil {
		return ""
	}
	if title.NameZH != nil && strings.TrimSpace(*title.NameZH) != "" {
		return strings.TrimSpace(*title.NameZH)
	}
	if title.NameEN != nil {
		return strings.TrimSpace(*title.NameEN)
	}
	return ""
}

// SafeName strips characters that cannot appear in a cross-platform filename.
// Linux would accept "/" only as a separator, so it must never reach the name.
func SafeName(title string) string {
	name := strings.NewReplacer(
		"/", "_", "\\", "_", "\x00", "", ":", "：", "*", "_", "?", "？",
		"\"", "'", "<", "＜", ">", "＞", "|", "｜",
	).Replace(strings.TrimSpace(title))
	name = strings.Trim(name, " .")
	if name == "" {
		return "未命名"
	}
	return name
}

// DirName is the per-title directory name: "{剧名} ({年份})", or just the name
// when the year is unknown.
func DirName(title, year string) string {
	name := SafeName(title)
	year = strings.TrimSpace(year)
	if year == "" {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, year)
}

// StrmFileName is "{剧名} S01E01.strm".
func StrmFileName(title string, season, episode int) string {
	return fmt.Sprintf("%s S%02dE%02d.strm", SafeName(title), season, episode)
}

// ExpectedStrmPath is the path rk's materializer writes for one episode of a
// title: {mediaRoot}/tv/{name} ({year})/{name} S01E01.strm.
//
// It is the trusted half of the ownership check: the reconcile path may only register a
// file whose path equals this value for registry coordinates it can vouch for.
// A title with no usable name, or a non-positive coordinate, yields an error
// instead of a guessed path.
func ExpectedStrmPath(mediaRoot string, title *registry.Title, season, episode int) (string, error) {
	if strings.TrimSpace(mediaRoot) == "" {
		return "", fmt.Errorf("libraryfile: media root is empty")
	}
	if !filepath.IsAbs(mediaRoot) {
		return "", fmt.Errorf("libraryfile: media root %q must be absolute", mediaRoot)
	}
	if season <= 0 || episode <= 0 {
		return "", fmt.Errorf("libraryfile: episode coordinates S%02dE%02d are not usable", season, episode)
	}
	name := DisplayName(title)
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("libraryfile: title %v has no usable name", titleID(title))
	}
	year := ""
	if title.Year != nil && *title.Year > 0 {
		year = strconv.Itoa(*title.Year)
	}
	dir := filepath.Join(mediaRoot, "tv", DirName(name, year))
	return filepath.Join(dir, StrmFileName(name, season, episode)), nil
}

func titleID(title *registry.Title) any {
	if title == nil {
		return "<nil>"
	}
	return title.TMDBID
}

// ParseStrmContent parses one strm body. Only the first non-empty line is
// considered, matching every other rk reader (a file is one URL plus a
// newline).
//
// The URL must be an absolute http(s) /hls address. Anything else — a raw m3u8,
// a relative path, an mp4 embedded as text — is ShapeUnknown, and episode-level repair never
// treats such a file as its own.
//
// A stable movie address (`/hls?tmdb=&type=movie`, no season/ep) is ShapeUnknown
// on purpose: a movie has no episode coordinate, so the episode-level repair has
// nothing to reconcile it against. Movie artifacts stay `rk doctor`'s business.
func ParseStrmContent(content string) Ownership {
	return parseStrmIdentity(content, false)
}

// ParseStrmIdentity is ParseStrmContent plus the stable *movie* address
// (`/hls?tmdb=&type=movie`), which it returns as ShapeStable with MediaType
// "movie" and Season/Episode 0.
//
// The two contracts differ on purpose. Reconcile works at episode
// granularity, so a movie strm has nothing to reconcile and ParseStrmContent keeps
// reporting ShapeUnknown for it. `rk artifact verify` works at artifact
// granularity and must be able to prove that a movie artifact's file still names
// the same work — without that, a replaced file could have another film's address
// recorded as verified. Both call the same parser; only the movie shape differs.
func ParseStrmIdentity(content string) Ownership {
	return parseStrmIdentity(content, true)
}

// parseStrmIdentity is the one strm parser.
func parseStrmIdentity(content string, withMovie bool) Ownership {
	line := firstNonEmptyLine(content)
	ownership := Ownership{Shape: ShapeUnknown, URL: line}
	if line == "" {
		return ownership
	}
	parsed, err := url.Parse(line)
	if err != nil || parsed.Host == "" {
		return ownership
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ownership
	}
	if parsed.Path != "/hls" {
		return ownership
	}
	query := parsed.Query()
	if query.Has("u") || query.Has("site") || query.Has("vod") {
		return ownership
	}

	if tmdbText := strings.TrimSpace(query.Get("tmdb")); tmdbText != "" {
		tmdbID, tmdbErr := strconv.ParseInt(tmdbText, 10, 64)
		if tmdbErr != nil || tmdbID <= 0 {
			return ownership
		}
		mediaType := strings.ToLower(strings.TrimSpace(query.Get("type")))
		seasonText, episodeText := strings.TrimSpace(query.Get("season")), strings.TrimSpace(query.Get("ep"))
		season, seasonErr := strconv.Atoi(seasonText)
		episode, episodeErr := strconv.Atoi(episodeText)
		switch mediaType {
		case "", "tv":
			if seasonErr != nil || episodeErr != nil || season <= 0 || episode <= 0 {
				return ownership
			}
			ownership.Shape = ShapeStable
			ownership.TMDBID = tmdbID
			ownership.MediaType = mediaType
			ownership.Season = season
			ownership.Episode = episode
		case "movie":
			if !withMovie ||
				(seasonText != "" && (seasonErr != nil || season != 1)) ||
				(episodeText != "" && (episodeErr != nil || episode != 1)) {
				return ownership
			}
			ownership.Shape = ShapeStable
			ownership.TMDBID = tmdbID
			ownership.MediaType = "movie"
		}
	}
	return ownership
}

func firstNonEmptyLine(content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// FileKind is the protection classification of one path on disk.
type FileKind string

const (
	// KindMissing: nothing at the path (or a parent is missing).
	KindMissing FileKind = "missing"
	// KindManagedStrm: a regular file whose content is a recognized rk /hls address. The reconcile path may register it; nothing else may overwrite it blindly.
	KindManagedStrm FileKind = "managed-strm"
	// KindForeign: a regular file that is not an rk strm (a real mp4, another
	// tool's link, an empty file). It is never moved, rewritten or registered.
	KindForeign FileKind = "foreign"
	// KindNotRegular: a directory, socket, device … at the path.
	KindNotRegular FileKind = "not-regular"
	// KindUnreadable: stat/read/open failed, so ownership cannot be decided.
	KindUnreadable FileKind = "unreadable"
	// KindOutsideRoot: the path escapes the media root. It is never stat'ed.
	KindOutsideRoot FileKind = "outside-root"
	// KindEmptyPath: no path was recorded.
	KindEmptyPath FileKind = "empty-path"
	// KindDanglingLink: a symbolic link occupies the path but its target does
	// not exist. It must not be treated as KindMissing: creating a file there
	// would have to replace the link (the link itself is someone's state), and
	// following the link would write wherever it points.
	KindDanglingLink FileKind = "dangling-link"
)

// Inspection is the result of looking at one path.
type Inspection struct {
	Path      string    `json:"path"`
	Kind      FileKind  `json:"kind"`
	Reason    string    `json:"reason,omitempty"`
	Ownership Ownership `json:"ownership"`
}

// Inspect classifies path inside mediaRoot without writing anything.
//
// Containment is checked before any stat, so a path with ".." cannot probe
// outside the library. Symbolic links are resolved before the containment check
// is repeated: a link inside the library that points outside it is
// KindOutsideRoot, not KindManagedStrm.
func Inspect(mediaRoot, path string) Inspection {
	inspection, _ := inspectPath(mediaRoot, path)
	return inspection
}

// InspectWithContent is Inspect plus the exact bounded body that produced
// Ownership. The two facts come from one read: callers that must record or
// re-check "the bytes I judged" (withdrawal plans) cannot use Inspect followed by
// a second ReadFile, because a file swapped in between would pair one file's
// ownership with another file's bytes. The returned content is empty for every
// kind that did not read a regular file (missing/outside/not-regular).
func InspectWithContent(mediaRoot, path string) (Inspection, string) {
	return inspectPath(mediaRoot, path)
}

// inspectPath is the one classifier behind Inspect/InspectWithContent.
func inspectPath(mediaRoot, path string) (Inspection, string) {
	inspection := Inspection{Path: path, Kind: KindEmptyPath}
	if path == "" {
		inspection.Reason = "path is empty"
		return inspection, ""
	}
	root := filepath.Clean(mediaRoot)
	realRoot := root
	if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
		realRoot = resolved
	}
	candidate := path
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	candidate = filepath.Clean(candidate)
	// A media root may itself be a symlink (a mount alias). Accept a path under
	// either the configured spelling or the resolved root, so a valid file is not
	// reported as missing/outside just because it used the other spelling.
	if !WithinRoot(root, candidate) && !WithinRoot(realRoot, candidate) {
		inspection.Kind = KindOutsideRoot
		inspection.Reason = fmt.Sprintf("path %q escapes media root %q", candidate, root)
		return inspection, ""
	}

	info, err := os.Stat(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			// os.Stat follows the link. If the path itself exists, it is a
			// dangling symlink (or a link to a missing target), which is an
			// occupied path, not an empty one.
			if _, lstatErr := os.Lstat(candidate); lstatErr == nil {
				inspection.Kind = KindDanglingLink
				inspection.Reason = "path is occupied by a symbolic link whose target does not exist"
				return inspection, ""
			}
			inspection.Kind = KindMissing
			inspection.Reason = "no such file or directory (parent directory may be missing too)"
			return inspection, ""
		}
		inspection.Kind = KindUnreadable
		inspection.Reason = "cannot stat: " + err.Error()
		return inspection, ""
	}
	if !info.Mode().IsRegular() {
		inspection.Kind = KindNotRegular
		inspection.Reason = fmt.Sprintf("exists but is not a regular file (mode %s)", info.Mode().String())
		return inspection, ""
	}
	realPath, evalErr := filepath.EvalSymlinks(candidate)
	if evalErr != nil {
		inspection.Kind = KindUnreadable
		inspection.Reason = "cannot resolve symbolic links: " + evalErr.Error()
		return inspection, ""
	}
	if !WithinRoot(realRoot, realPath) {
		inspection.Kind = KindOutsideRoot
		inspection.Reason = fmt.Sprintf("symbolic link target %q escapes media root %q", realPath, root)
		return inspection, ""
	}

	var content string
	readErr := errStrmTooLarge
	if info.Size() <= maxStrmBytes {
		content, readErr = readSmallFile(candidate)
	}
	if errors.Is(readErr, errStrmTooLarge) {
		inspection.Kind = KindForeign
		inspection.Reason = errStrmTooLarge.Error()
		return inspection, ""
	}
	if readErr != nil {
		inspection.Kind = KindUnreadable
		inspection.Reason = "cannot read: " + readErr.Error()
		return inspection, ""
	}
	inspection.Ownership = ParseStrmContent(content)
	if inspection.Ownership.Managed() {
		inspection.Kind = KindManagedStrm
		return inspection, content
	}
	inspection.Kind = KindForeign
	inspection.Reason = "content is not an rk /hls strm address"
	return inspection, content
}

const maxStrmBytes = 64 << 10

var errStrmTooLarge = fmt.Errorf("strm exceeds %d bytes", maxStrmBytes)

// readSmallFile returns a complete body or an error.
var readSmallFile = readSmallFileImpl

func readSmallFileImpl(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxStrmBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxStrmBytes {
		return "", errStrmTooLarge
	}
	return string(body), nil
}

// WithinRoot reports whether candidate is root or below it. A plain string
// prefix check would accept /vol2/media2 for root /vol2/media, so Rel is used.
func WithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}
