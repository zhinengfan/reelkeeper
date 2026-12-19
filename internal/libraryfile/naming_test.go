package libraryfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func namePtr(value string) *string { return &value }
func yearPtr(value int) *int       { return &value }

func TestMediaFileNameMatchesExistingNaming(t *testing.T) {
	cases := []struct {
		title     string
		season    int
		episode   int
		quality   string
		extension string
		want      string
	}{
		{"某剧", 1, 2, ".4K", ".mkv", "某剧 S01E02.4K.mkv"},
		{"Show", 12, 3, "", ".mp4", "Show S12E03.mp4"},
		{"Show", 1, 1, ".1080p", ".MP4", "Show S01E01.1080p.mp4"},
		{"Show", 1, 1, "", ".m4v", "Show S01E01.mp4"},
		{"Show: The Beginning", 1, 1, "", ".mkv", "Show： The Beginning S01E01.mkv"},
		{"Show/Escape", 1, 1, "", ".mkv", "Show_Escape S01E01.mkv"},
	}
	for _, tc := range cases {
		got, err := MediaFileName(tc.title, tc.season, tc.episode, tc.quality, tc.extension)
		if err != nil {
			t.Fatalf("MediaFileName(%q, %d, %d, %q, %q): %v", tc.title, tc.season, tc.episode, tc.quality, tc.extension, err)
		}
		if got != tc.want {
			t.Fatalf("MediaFileName(%q…) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

func TestMediaFileNameRejectsUnusableInput(t *testing.T) {
	cases := []struct {
		name      string
		title     string
		season    int
		episode   int
		quality   string
		extension string
	}{
		{"empty title", "", 1, 1, "", ".mkv"},
		{"blank title", "   ", 1, 1, "", ".mkv"},
		{"NUL title", "Show\x00Name", 1, 1, "", ".mkv"},
		{"control character title", "Show\nName", 1, 1, "", ".mkv"},
		{"long title", strings.Repeat("x", 256), 1, 1, "", ".mkv"},
		{"season zero", "Show", 0, 1, "", ".mkv"},
		{"negative season", "Show", -1, 1, "", ".mkv"},
		{"episode zero", "Show", 1, 0, "", ".mkv"},
		{"negative episode", "Show", 1, -2, "", ".mkv"},
		{"extension without dot", "Show", 1, 1, "", "mkv"},
		{"empty extension", "Show", 1, 1, "", ""},
		{"extension with separator", "Show", 1, 1, "", ".mk/v"},
		{"non-media extension", "Show", 1, 1, "", ".strm"},
		{"executable extension", "Show", 1, 1, "", ".exe"},
		{"quality without dot", "Show", 1, 1, "4K", ".mkv"},
		{"quality with space", "Show", 1, 1, ".4 K", ".mkv"},
		{"quality only dots", "Show", 1, 1, "...", ".mkv"},
	}
	for _, tc := range cases {
		if _, err := MediaFileName(tc.title, tc.season, tc.episode, tc.quality, tc.extension); err == nil {
			t.Errorf("%s: MediaFileName accepted unusable input (%q S%02dE%02d %q %q)",
				tc.name, tc.title, tc.season, tc.episode, tc.quality, tc.extension)
		}
	}
}

func TestExpectedMediaPathMatchesStrmContract(t *testing.T) {
	root := t.TempDir()
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	title := &registry.Title{TMDBID: 7, MediaType: "tv", NameZH: namePtr("某剧"), Year: yearPtr(2023)}

	got, err := ExpectedMediaPath(guard, title, 1, 5, ".1080p", ".mkv")
	if err != nil {
		t.Fatalf("ExpectedMediaPath: %v", err)
	}
	want := filepath.Join(root, "tv", "某剧 (2023)", "某剧 S01E05.1080p.mkv")
	if got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}

	// The strm contract uses the same directory and display name; only the
	// suffix differs. A title must not land in different directories depending
	// on which channel published it.
	strm, err := ExpectedStrmPath(root, title, 1, 5)
	if err != nil {
		t.Fatalf("ExpectedStrmPath: %v", err)
	}
	if filepath.Dir(strm) != filepath.Dir(got) {
		t.Fatalf("strm directory %q differs from media directory %q", filepath.Dir(strm), filepath.Dir(got))
	}

	noYear := &registry.Title{TMDBID: 8, MediaType: "tv", NameEN: namePtr("Fallback")}
	got, err = ExpectedMediaPath(guard, noYear, 2, 10, "", ".mp4")
	if err != nil {
		t.Fatalf("ExpectedMediaPath without year: %v", err)
	}
	if want := filepath.Join(root, "tv", "Fallback", "Fallback S02E10.mp4"); got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
}

func TestExpectedMediaPathRejectsUnusableInput(t *testing.T) {
	root := t.TempDir()
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	named := &registry.Title{TMDBID: 1, MediaType: "tv", NameZH: namePtr("Show")}

	if _, err := ExpectedMediaPath(nil, named, 1, 1, "", ".mkv"); err == nil {
		t.Error("nil guard accepted")
	}
	if _, err := ExpectedMediaPath(guard, nil, 1, 1, "", ".mkv"); err == nil {
		t.Error("nil title accepted")
	}
	if _, err := ExpectedMediaPath(guard, &registry.Title{TMDBID: 2}, 1, 1, "", ".mkv"); err == nil {
		t.Error("title without a name accepted")
	}
	if _, err := ExpectedMediaPath(guard, named, 0, 1, "", ".mkv"); err == nil {
		t.Error("season zero accepted")
	}
	if _, err := ExpectedMediaPath(guard, named, 1, 1, "", "mkv"); err == nil {
		t.Error("extension without a dot accepted")
	}
	movie := &registry.Title{TMDBID: 3, MediaType: "movie", NameZH: namePtr("Film")}
	if _, err := ExpectedMediaPath(guard, movie, 1, 1, "", ".mkv"); err == nil {
		t.Error("movie title accepted by the TV episode path API")
	}
	zeroYear := &registry.Title{TMDBID: 4, MediaType: "tv", NameZH: namePtr("Show"), Year: yearPtr(0)}
	got, err := ExpectedMediaPath(guard, zeroYear, 1, 1, "", ".mkv")
	if err != nil {
		t.Fatalf("ExpectedMediaPath with zero year: %v", err)
	}
	if want := filepath.Join(root, "tv", "Show", "Show S01E01.mkv"); got != want {
		t.Fatalf("zero-year path = %q, want %q", got, want)
	}
}

func TestExpectedMediaPathKeepsPathUnderGuardedRoot(t *testing.T) {
	root := t.TempDir()
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	// A hostile title is sanitized, so the path cannot climb out even though
	// the raw name contains traversal.
	hostile := &registry.Title{TMDBID: 3, MediaType: "tv", NameZH: namePtr("../../evil")}
	got, err := ExpectedMediaPath(guard, hostile, 1, 1, "", ".mkv")
	if err != nil {
		t.Fatalf("ExpectedMediaPath: %v", err)
	}
	if !WithinRoot(guard.Lexical(), got) {
		t.Fatalf("path %q escaped media root %q", got, guard.Lexical())
	}
	if _, err := os.Stat(filepath.Dir(got)); !os.IsNotExist(err) {
		t.Fatalf("ExpectedMediaPath created a directory: %v", err)
	}
}

func TestExpectedMediaPathRejectsReplacedRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "media")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	guard, err := NewRootGuard(root)
	if err != nil {
		t.Fatalf("NewRootGuard: %v", err)
	}
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	title := &registry.Title{TMDBID: 4, MediaType: "tv", NameZH: namePtr("Show")}
	if _, err := ExpectedMediaPath(guard, title, 1, 1, "", ".mkv"); !errors.Is(err, ErrRootChanged) {
		t.Fatalf("ExpectedMediaPath = %v, want ErrRootChanged", err)
	}
}
