package libraryfile

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type MediaExtProfile uint8

const (
	MediaExtPan MediaExtProfile = 1 << iota
	MediaExtBT
)

var mediaExtensions = map[string]MediaExtProfile{
	".mp4": MediaExtPan | MediaExtBT, ".m4v": MediaExtPan | MediaExtBT, ".mkv": MediaExtPan | MediaExtBT,
	".avi": MediaExtPan | MediaExtBT, ".ts": MediaExtPan | MediaExtBT, ".wmv": MediaExtPan | MediaExtBT,
	".flv": MediaExtPan | MediaExtBT, ".webm": MediaExtPan | MediaExtBT, ".mov": MediaExtPan | MediaExtBT,
	".m2ts": MediaExtBT, ".rmvb": MediaExtBT, ".mpg": MediaExtBT, ".mpeg": MediaExtBT,
}

func IsVideoExt(name string, profile MediaExtProfile) bool {
	return mediaExtensions[strings.ToLower(filepath.Ext(name))]&profile != 0
}

func NormalizeMediaExt(extension string, profile MediaExtProfile) (string, error) {
	ext := strings.ToLower(strings.TrimSpace(extension))
	if mediaExtensions[ext]&profile == 0 {
		return "", fmt.Errorf("libraryfile: unsupported media extension %q", extension)
	}
	if profile == MediaExtBT && ext == ".m4v" {
		return ".mp4", nil
	}
	return ext, nil
}

// MediaFileName returns the existing library name for one TV episode. Titles
// are sanitized like strm names; coordinates and container suffixes must be
// explicit so a caller cannot invent a special or traverse out of the library.
func MediaFileName(title string, season, episode int, quality, extension string) (string, error) {
	if strings.TrimSpace(title) == "" {
		return "", fmt.Errorf("libraryfile: media file name requires a title")
	}
	if strings.ContainsRune(title, 0) {
		return "", fmt.Errorf("libraryfile: media title contains NUL")
	}
	if season <= 0 || episode <= 0 {
		return "", fmt.Errorf("libraryfile: episode coordinates S%02dE%02d are not usable", season, episode)
	}
	name := SafeName(title)
	if !safePathComponent(name) {
		return "", fmt.Errorf("libraryfile: title %q has no usable file name", title)
	}
	tag, err := normalizeQuality(quality)
	if err != nil {
		return "", err
	}
	ext, err := NormalizeMediaExt(extension, MediaExtBT)
	if err != nil {
		return "", err
	}
	fileName := fmt.Sprintf("%s S%02dE%02d%s%s", name, season, episode, tag, ext)
	if len(fileName) > 255 {
		return "", fmt.Errorf("libraryfile: media file name is %d bytes; maximum is 255", len(fileName))
	}
	return fileName, nil
}

// ExpectedMediaPath is the absolute path for one TV episode under guard:
// {mediaRoot}/tv/{name} ({year})/{name} S01E01{quality}{extension}.
// The actual write must still re-check the guard immediately before publication.
func ExpectedMediaPath(guard *RootGuard, title *registry.Title, season, episode int, quality, extension string) (string, error) {
	if guard == nil {
		return "", fmt.Errorf("libraryfile: ExpectedMediaPath requires a root guard")
	}
	if err := guard.Check(); err != nil {
		return "", err
	}
	if title == nil {
		return "", fmt.Errorf("libraryfile: ExpectedMediaPath requires a title")
	}
	if title.MediaType != "" && title.MediaType != "tv" {
		return "", fmt.Errorf("libraryfile: ExpectedMediaPath requires a TV title, got %q", title.MediaType)
	}
	name := DisplayName(title)
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("libraryfile: title %v has no usable name", titleID(title))
	}
	fileName, err := MediaFileName(name, season, episode, quality, extension)
	if err != nil {
		return "", err
	}
	dirName := TitleDirName(title)

	if !safePathComponent(dirName) || len(dirName) > 255 {
		return "", fmt.Errorf("libraryfile: title %v has an unusable directory name", titleID(title))
	}
	path := filepath.Join(guard.Lexical(), "tv", dirName, fileName)
	if !WithinRoot(guard.Lexical(), path) && !WithinRoot(guard.Real(), path) {
		return "", fmt.Errorf("libraryfile: media path %q is outside media root %q", path, guard.Lexical())
	}
	return path, nil
}

func safePathComponent(name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return utf8.ValidString(name)
}

// normalizeQuality accepts the display tag the materializer appends and nothing
// that could introduce another path component.
func normalizeQuality(quality string) (string, error) {
	tag := strings.TrimSpace(quality)
	if tag == "" {
		return "", nil
	}
	if len(tag) < 2 || len(tag) > 16 || tag[0] != '.' {
		return "", fmt.Errorf("libraryfile: quality tag %q must be a dot plus 1-15 safe characters", quality)
	}
	for _, r := range tag[1:] {
		safe := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_'
		if !safe {
			return "", fmt.Errorf("libraryfile: quality tag %q contains an unsafe character", quality)
		}
	}
	if strings.Trim(tag[1:], ".") == "" {
		return "", fmt.Errorf("libraryfile: quality tag %q is empty", quality)
	}
	return tag, nil
}

func TitleDirName(title *registry.Title) string {
	year := ""
	if title.Year != nil && *title.Year > 0 {
		year = strconv.Itoa(*title.Year)
	}
	return DirName(DisplayName(title), year)
}
