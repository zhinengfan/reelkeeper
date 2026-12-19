package libraryfile

// the file-ownership contract is the thing every repair/ migration /
// cleanup path must agree on, so its two halves (naming and strm content) are
// pinned here.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func strPtr(value string) *string { return &value }
func intPtr(value int) *int       { return &value }

func testTitle(name string, year int) *registry.Title {
	title := &registry.Title{TMDBID: 4242, MediaType: "tv", NameZH: strPtr(name)}
	if year > 0 {
		title.Year = intPtr(year)
	}
	return title
}

func TestParseStrmContentShapes(t *testing.T) {
	stable := ParseStrmContent("http://nas:7570/hls?tmdb=4242&type=tv&season=1&ep=9\n")
	if stable.Shape != ShapeStable {
		t.Fatalf("stable shape = %q, want %q (%+v)", stable.Shape, ShapeStable, stable)
	}
	if stable.TMDBID != 4242 || stable.Season != 1 || stable.Episode != 9 || stable.MediaType != "tv" {
		t.Fatalf("stable coordinates = %+v", stable)
	}
	if !stable.MatchesCoordinates(4242, 1, 9) {
		t.Fatal("stable ownership does not match its own coordinates")
	}
	if stable.MatchesCoordinates(4242, 1, 8) || stable.MatchesCoordinates(9999, 1, 9) {
		t.Fatal("stable ownership matched wrong coordinates")
	}

}

func TestExpectedStrmPathPinsMaterializerNaming(t *testing.T) {
	root := t.TempDir()
	path, err := ExpectedStrmPath(root, testTitle("黑暗荣耀", 2022), 1, 3)
	if err != nil {
		t.Fatalf("ExpectedStrmPath: %v", err)
	}
	want := filepath.Join(root, "tv", "黑暗荣耀 (2022)", "黑暗荣耀 S01E03.strm")
	if path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}

	noYear, err := ExpectedStrmPath(root, testTitle("无年份剧", 0), 1, 1)
	if err != nil {
		t.Fatalf("ExpectedStrmPath(no year): %v", err)
	}
	if filepath.Base(filepath.Dir(noYear)) != "无年份剧" {
		t.Fatalf("no-year directory = %q", filepath.Dir(noYear))
	}

	if _, err := ExpectedStrmPath(root, testTitle("", 2022), 1, 1); err == nil {
		t.Fatal("ExpectedStrmPath accepted a title with no name")
	}
	if _, err := ExpectedStrmPath(root, testTitle("剧", 2022), 0, 1); err == nil {
		t.Fatal("ExpectedStrmPath accepted season 0")
	}
	if _, err := ExpectedStrmPath("relative/root", testTitle("剧", 2022), 1, 1); err == nil {
		t.Fatal("ExpectedStrmPath accepted a relative media root")
	}

	// The shared naming rule must keep the writer's sanitising behaviour.
	if got := DirName("a/b:c", "2020"); got != "a_b：c (2020)" {
		t.Fatalf("DirName sanitising = %q", got)
	}
	if got := StrmFileName("", 1, 2); got != "未命名 S01E02.strm" {
		t.Fatalf("StrmFileName fallback = %q", got)
	}
}

func TestInspectClassifiesAndProtects(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(root, "tv", "剧 (2020)"), outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	managed := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
	if err := os.WriteFile(managed, []byte("http://nas:7570/hls?tmdb=1&type=tv&season=1&ep=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E02.strm")
	if err := os.WriteFile(realFile, []byte("this is a real video, not a strm"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E03.strm")

	outsideFile := filepath.Join(outside, "escaped.strm")
	if err := os.WriteFile(outsideFile, []byte("http://nas:7570/hls?tmdb=1&type=tv&season=1&ep=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E04.strm")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	if got := Inspect(root, managed); got.Kind != KindManagedStrm || !got.Ownership.Managed() {
		t.Fatalf("managed file = %+v, want managed-strm", got)
	}
	if got := Inspect(root, realFile); got.Kind != KindForeign {
		t.Fatalf("real file = %+v, want foreign", got)
	}
	if got := Inspect(root, missing); got.Kind != KindMissing || got.Ownership.Managed() {
		t.Fatalf("missing file kind = %s, managed = %v", got.Kind, got.Ownership.Managed())
	}
	if got := Inspect(root, outsideFile); got.Kind != KindOutsideRoot {
		t.Fatalf("outside file = %+v, want outside-root", got)
	}
	if got := Inspect(root, "../outside/escaped.strm"); got.Kind != KindOutsideRoot {
		t.Fatalf("escaping relative path = %+v, want outside-root", got)
	}
	if got := Inspect(root, link); got.Kind != KindOutsideRoot {
		t.Fatalf("escaping symlink = %+v, want outside-root", got)
	}
	if got := Inspect(root, ""); got.Kind != KindEmptyPath {
		t.Fatalf("empty path = %+v, want empty-path", got)
	}
	if got := Inspect(root, filepath.Join(root, "tv")); got.Kind != KindNotRegular {
		t.Fatalf("directory = %+v, want not-regular", got)
	}
	// Inspect must never modify a file it classifies.
	body, err := os.ReadFile(realFile)
	if err != nil || !strings.Contains(string(body), "real video") {
		t.Fatalf("foreign file was modified: %q err=%v", body, err)
	}
}

func TestInspectReadsCompleteStrm(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "show.strm")
	const prefix = "http://nas/hls?tmdb=42&type=tv&season=1&ep=1&tag="
	const limit = 64 << 10
	content := prefix + strings.Repeat("a", limit-len(prefix))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got, body := InspectWithContent(root, path)
	if got.Kind != KindManagedStrm || body != content {
		t.Errorf("at limit: kind = %s, returned %d of %d bytes", got.Kind, len(body), len(content))
	}
	if err := os.WriteFile(path, []byte(content+"b"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, body = InspectWithContent(root, path)
	if got.Kind != KindForeign || body != "" {
		t.Errorf("over limit: kind = %s, returned %d bytes", got.Kind, len(body))
	}
}

func TestInspectFileGrowingPastLimit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "show.strm")
	if err := os.WriteFile(path, []byte("http://nas/hls?site=site&vod=1&ep=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := readSmallFile
	t.Cleanup(func() { readSmallFile = read })
	readSmallFile = func(path string) (string, error) {
		if err := os.Truncate(path, maxStrmBytes+1); err != nil {
			t.Fatal(err)
		}
		return read(path)
	}
	got, body := InspectWithContent(root, path)
	if got.Kind != KindForeign || body != "" {
		t.Fatalf("growing file: kind = %s, returned %d bytes", got.Kind, len(body))
	}
}

func TestWithinRootRejectsSiblingPrefix(t *testing.T) {
	if WithinRoot("/vol2/media", "/vol2/media2/tv") {
		t.Fatal("sibling directory with the same prefix was accepted")
	}
	if !WithinRoot("/vol2/media", "/vol2/media/tv") {
		t.Fatal("real child was rejected")
	}
	if !WithinRoot("/vol2/media", "/vol2/media") {
		t.Fatal("root itself was rejected")
	}
}

// TestInspectWithContentUsesOneRead pins the single-read contract: the ownership
// decision and the bytes returned to the caller (the withdrawal plan's approved
// content) must come from the same bounded read, so a file swapped between them
// cannot pair one file's coordinates with another file's bytes.
func TestInspectWithContentUsesOneRead(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "tv", "剧 (2020)", "剧 S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	first := "http://rk.test:7570/hls?tmdb=42&type=tv&season=1&ep=1\n"
	if err := os.WriteFile(path, []byte(first), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	original := readSmallFile
	reads := 0
	readSmallFile = func(p string) (string, error) {
		reads++
		// The second read (if any) would see another episode; a single-read
		// classifier must never produce this body.
		if reads > 1 {
			return "http://rk.test:7570/hls?tmdb=42&type=tv&season=2&ep=9\n", nil
		}
		return first, nil
	}
	t.Cleanup(func() { readSmallFile = original })

	inspection, content := InspectWithContent(root, path)
	if reads != 1 {
		t.Fatalf("InspectWithContent read the file %d times, want exactly 1", reads)
	}
	if content != first {
		t.Fatalf("returned content = %q, want the first read", content)
	}
	if inspection.Kind != KindManagedStrm || inspection.Ownership.TMDBID != 42 ||
		inspection.Ownership.Season != 1 || inspection.Ownership.Episode != 1 {
		t.Fatalf("ownership = %+v kind=%s, want S01E01 of tmdb 42 from the same read", inspection.Ownership, inspection.Kind)
	}
}
