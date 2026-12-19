package pan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// largeFree is injected into every test so the pre-flight check never depends
// on the CI filesystem's real free space.
func largeFree(string) (int64, error) { return 1 << 40, nil }

func panStringPtr(value string) *string { return &value }
func panIntPtr(value int) *int          { return &value }

func panTitle() *registry.Title {
	return &registry.Title{
		TMDBID:    42,
		MediaType: "tv",
		NameZH:    panStringPtr("某剧"),
		NameEN:    panStringPtr("Some Show"),
		Year:      panIntPtr(2024),
	}
}

// writePanFile creates one file with deterministic content and returns its size.
func writePanFile(t *testing.T, path string, size int) int64 {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	content := make([]byte, size)
	for i := range content {
		content[i] = byte('a' + i%26)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return int64(size)
}

func TestDownloadRejectsDestinationOutsideMediaRoot(t *testing.T) {
	for _, component := range []string{"category", "nested"} {
		t.Run(component, func(t *testing.T) {
			mountRoot, mediaRoot, outside := t.TempDir(), t.TempDir(), t.TempDir()
			const video = "某剧.S02E10.mp4"
			rel, target := video, filepath.Join(mediaRoot, "tv")
			if component == "nested" {
				rel = filepath.Join("Season 2", video)
				target = filepath.Join(target, "某剧 (2024)", "Season 2")
			}
			writePanFile(t, filepath.Join(mountRoot, "show", rel), 1024)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, target); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			downloader := &Downloader{FreeSpace: largeFree}
			_, err := downloader.Download(context.Background(), DownloadRequest{
				MountRoot: mountRoot, MountPath: "show", MediaRoot: mediaRoot, Title: panTitle(),
			})
			if err == nil {
				t.Error("download accepted a destination outside the media root")
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatalf("outside directory changed: %v, %v", entries, err)
			}
		})
	}
}

// TestDownloadCopiesAllFilesThenDeletesSource:
// the copy matches the source byte-for-byte, the artifact records the original
// name plus parsed SxxExx, and the mount copy is removed only after success.
func TestDownloadCopiesAllFilesThenDeletesSource(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	sizes := map[string]int{
		"某剧.S02E10.1080p.mkv": 4096,
		"某剧.S02E11.1080p.mp4": 1000,
		"某剧.S02E10.srt":       500,
	}
	for name, size := range sizes {
		writePanFile(t, filepath.Join(show, name), size)
	}
	mediaRoot := t.TempDir()

	downloader := &Downloader{FreeSpace: largeFree}
	result, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot:       mountRoot,
		MountPath:       "某剧 (2024)",
		MediaRoot:       mediaRoot,
		Title:           panTitle(),
		DeleteAfterCopy: true,
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}

	if result.Bytes != 4096+1000+500 {
		t.Fatalf("Bytes = %d, want %d", result.Bytes, 4096+1000+500)
	}
	// The staging files this copy read: the cleanup evidence the engine hands back.
	if len(result.SourceFiles) != 2 {
		t.Fatalf("SourceFiles = %v, want the two copied videos (not the subtitle)", result.SourceFiles)
	}
	for _, source := range result.SourceFiles {
		if !strings.HasPrefix(source, show) {
			t.Errorf("SourceFiles entry %q is not inside the staging %q", source, show)
		}
		if strings.HasSuffix(source, ".srt") {
			t.Errorf("SourceFiles entry %q is a subtitle, not media", source)
		}
	}
	if result.Deleted != len(sizes) {
		t.Fatalf("Deleted = %d, want %d source files", result.Deleted, len(sizes))
	}
	if len(result.Files) != 2 {
		t.Fatalf("Files = %+v, want two video artifacts", result.Files)
	}

	targetDir := filepath.Join(mediaRoot, "tv", "某剧 (2024)")
	byName := make(map[string]registry.Artifact, len(result.Files))
	for _, artifact := range result.Files {
		if artifact.Kind == nil || *artifact.Kind != "mp4" {
			t.Fatalf("artifact kind = %v, want mp4 (a real file, never strm)", artifact.Kind)
		}
		if artifact.Path == nil {
			t.Fatal("artifact path is nil")
		}
		if !strings.HasPrefix(*artifact.Path, targetDir+string(os.PathSeparator)) {
			t.Fatalf("artifact path %q is not under %q", *artifact.Path, targetDir)
		}
		byName[filepath.Base(*artifact.Path)] = artifact
	}

	published := []string{"某剧.S02E10.1080p.mkv", "某剧.S02E11.1080p.mp4", "某剧.S02E10.srt"}
	for _, name := range published {
		path := filepath.Join(targetDir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat copied %s: %v", name, err)
		}
		if info.Size() != int64(sizes[name]) {
			t.Fatalf("%s size = %d, want %d", name, info.Size(), sizes[name])
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("%s mode = %o, want 644 (the media service may run as another user)", name, info.Mode().Perm())
		}
		if name == "某剧.S02E10.srt" {
			if _, ok := byName[name]; ok {
				t.Fatalf("subtitle %s became an artifact; only videos should be recorded", name)
			}
			continue
		}
		artifact, ok := byName[name]
		if !ok {
			t.Fatalf("no artifact for %s (got %+v)", name, byName)
		}
		if artifact.Season == nil || artifact.Episode == nil {
			t.Fatalf("%s artifact has no SxxExx: %+v", name, artifact)
		}
		if *artifact.Season != 2 {
			t.Fatalf("%s season = %d, want 2", name, *artifact.Season)
		}
		wantEpisode := 10
		if strings.Contains(name, "E11") {
			wantEpisode = 11
		}
		if *artifact.Episode != wantEpisode {
			t.Fatalf("%s episode = %d, want %d", name, *artifact.Episode, wantEpisode)
		}
		if artifact.TMDBID == nil || *artifact.TMDBID != 42 {
			t.Fatalf("%s tmdb_id = %v, want 42", name, artifact.TMDBID)
		}
	}

	if _, err := os.Stat(show); !os.IsNotExist(err) {
		t.Fatalf("source directory still exists after a successful copy: %v", err)
	}
}

func TestCanceledDownloadKeepsSource(t *testing.T) {
	mount, root := t.TempDir(), t.TempDir()
	src := filepath.Join(mount, "show.mkv")
	writePanFile(t, src, 1024)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := Downloader{FreeSpace: func(string) (int64, error) { cancel(); return 4096, nil }}
	result, err := d.Download(ctx, DownloadRequest{MountRoot: mount, MountPath: "show.mkv", MediaRoot: root, Title: panTitle(), DeleteAfterCopy: true})
	if !errors.Is(err, context.Canceled) || result.Deleted != 0 {
		t.Fatalf("canceled download = %+v, %v", result, err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadUnwritableTargetKeepsSource(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a 0555 directory is still writable")
	}
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E01.mp4"), 512)
	mediaRoot := t.TempDir()
	targetDir := filepath.Join(mediaRoot, "tv", "某剧 (2024)")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(targetDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(targetDir, 0o755)

	downloader := &Downloader{FreeSpace: largeFree}
	_, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot:       mountRoot,
		MountPath:       "某剧 (2024)",
		MediaRoot:       mediaRoot,
		Title:           panTitle(),
		DeleteAfterCopy: true,
	})
	if err == nil {
		t.Fatal("Download succeeded into a read-only target directory")
	}
	if _, statErr := os.Stat(filepath.Join(show, "某剧.S01E01.mp4")); statErr != nil {
		t.Fatalf("source was lost after an unwritable target: %v", statErr)
	}
}

func TestDownloadSizeMismatchKeepsSource(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E02.mp4"), 1024)
	mediaRoot := t.TempDir()

	downloader := &Downloader{
		FreeSpace: func(string) (int64, error) { return 4096, os.Truncate(filepath.Join(show, "某剧.S01E02.mp4"), 512) },
	}
	result, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot:       mountRoot,
		MountPath:       "某剧 (2024)",
		MediaRoot:       mediaRoot,
		Title:           panTitle(),
		DeleteAfterCopy: true,
	})
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("Download error = %v, want a size mismatch", err)
	}
	if result.Deleted != 0 {
		t.Fatalf("Deleted = %d, want 0 after a size mismatch", result.Deleted)
	}
	if _, err := os.Stat(filepath.Join(show, "某剧.S01E02.mp4")); err != nil {
		t.Fatalf("source was deleted despite a size mismatch: %v", err)
	}
	target := filepath.Join(mediaRoot, "tv", "某剧 (2024)", "某剧.S01E02.mp4")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("truncated file was published at %s", target)
	}
}

// TestDownloadDeleteFailureIsWarning: the files are safe,
// so a failed source removal must not fail the materialization.
func TestDownloadDeleteFailureIsWarning(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E01.mp4"), 256)
	mediaRoot := t.TempDir()

	downloader := &Downloader{
		FreeSpace: largeFree,
		RemoveAll: func(string) error { return errors.New("permission denied") },
	}
	result, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot:       mountRoot,
		MountPath:       "某剧 (2024)",
		MediaRoot:       mediaRoot,
		Title:           panTitle(),
		DeleteAfterCopy: true,
	})
	if err != nil {
		t.Fatalf("Download: %v (a failed delete must be a warning)", err)
	}
	if result.Deleted != 0 {
		t.Fatalf("Deleted = %d, want 0 when removal failed", result.Deleted)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "source directory retained") {
		t.Fatalf("Warnings = %v, want one explicit source-deletion warning", result.Warnings)
	}
	if _, err := os.Stat(filepath.Join(mediaRoot, "tv", "某剧 (2024)", "某剧.S01E01.mp4")); err != nil {
		t.Fatalf("library copy missing after a delete warning: %v", err)
	}
	if _, err := os.Stat(filepath.Join(show, "某剧.S01E01.mp4")); err != nil {
		t.Fatalf("source should still exist when removal failed: %v", err)
	}
}

// TestDownloadRejectsInsufficientSpace: the check runs
// before the first byte is written.
func TestDownloadRejectsInsufficientSpace(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E01.mp4"), 1000)
	mediaRoot := t.TempDir()

	downloader := &Downloader{
		// 1000 × 1.2 = 1200; one byte less must abort.
		FreeSpace: func(string) (int64, error) { return 1199, nil },
	}
	result, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot:       mountRoot,
		MountPath:       "某剧 (2024)",
		MediaRoot:       mediaRoot,
		Title:           panTitle(),
		DeleteAfterCopy: true,
	})
	if err == nil || !strings.Contains(err.Error(), "not enough free space") {
		t.Fatalf("Download error = %v, want a free-space error", err)
	}
	if result.Deleted != 0 {
		t.Fatalf("Deleted = %d, want 0", result.Deleted)
	}
	if _, err := os.Stat(filepath.Join(show, "某剧.S01E01.mp4")); err != nil {
		t.Fatalf("source was lost: %v", err)
	}
	entries, readErr := os.ReadDir(filepath.Join(mediaRoot, "tv", "某剧 (2024)"))
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("target dir has %d entries, want none", len(entries))
	}
}

// TestDownloadSpaceBoundaryAllowsExactRatio documents the boundary: free space
// equal to exactly 1.2× the source is enough (the rule is "<", not "<=").
func TestDownloadSpaceBoundaryAllowsExactRatio(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E01.mp4"), 1000)
	mediaRoot := t.TempDir()

	downloader := &Downloader{FreeSpace: func(string) (int64, error) { return 1200, nil }}
	if _, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot: mountRoot, MountPath: "某剧 (2024)", MediaRoot: mediaRoot,
		Title: panTitle(), DeleteAfterCopy: true,
	}); err != nil {
		t.Fatalf("Download with exactly 1.2× free space: %v", err)
	}
}

// TestDownloadKeepsSourceWhenDeletionIsDisabled covers DeleteAfterCopy=false.
func TestDownloadKeepsSourceWhenDeletionIsDisabled(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E01.mp4"), 64)
	mediaRoot := t.TempDir()

	result, err := (&Downloader{FreeSpace: largeFree}).Download(context.Background(), DownloadRequest{
		MountRoot: mountRoot, MountPath: "某剧 (2024)", MediaRoot: mediaRoot, Title: panTitle(),
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if result.Deleted != 0 {
		t.Fatalf("Deleted = %d, want 0 when DeleteAfterCopy=false", result.Deleted)
	}
	if _, err := os.Stat(filepath.Join(show, "某剧.S01E01.mp4")); err != nil {
		t.Fatalf("source should remain when deletion is disabled: %v", err)
	}
}

func TestParseEpisodeFromName(t *testing.T) {
	tests := []struct {
		name            string
		season, episode int
		ok              bool
	}{
		{"某剧 S01E02.mp4", 1, 2, true},
		{"某剧.s02e10.2160p.mkv", 2, 10, true},
		{"Show.S3.E7.1080p.mp4", 3, 7, true},
		{"某剧 第03集.mp4", 1, 3, true},
		{"某剧.S01E1080.mkv", 1, 1080, true},
		{"某剧 第1080集.mkv", 1, 1080, true},
		{"某剧.2024.1080p.mp4", 0, 0, false},
		{"某剧.mp4", 0, 0, false},
	}
	for _, tc := range tests {
		season, episode, ok := parseEpisodeFromName(tc.name)
		if ok != tc.ok || season != tc.season || episode != tc.episode {
			t.Errorf("parseEpisodeFromName(%q) = (%d, %d, %v), want (%d, %d, %v)",
				tc.name, season, episode, ok, tc.season, tc.episode, tc.ok)
		}
	}
}

func TestDownloadRejectsEmptyVideoBeforePublishing(t *testing.T) {
	d := NewDownloader(t.TempDir(), t.TempDir())
	d.FreeSpace = largeFree
	writePanFile(t, filepath.Join(d.MountRoot, "show", "S01E01.mkv"), 8)
	writePanFile(t, filepath.Join(d.MountRoot, "show", "S01E02.mkv"), 0)
	result, err := d.Download(context.Background(), DownloadRequest{Title: panTitle(), MountPath: "show"})
	if err == nil || !strings.Contains(err.Error(), "S01E02.mkv") || len(result.Files) != 0 {
		t.Fatalf("published %d artifacts, err = %v; want empty video rejected before publication", len(result.Files), err)
	}
	files, err := os.ReadDir(d.MediaRoot)
	if err != nil || len(files) != 0 {
		t.Fatalf("library entries = %v, err = %v", files, err)
	}
}

func TestDownloadRejectsTraversalAndBadRoots(t *testing.T) {
	title := panTitle()
	mountRoot := t.TempDir()
	outside := t.TempDir()
	writePanFile(t, filepath.Join(outside, "secret.mp4"), 10)
	writePanFile(t, filepath.Join(mountRoot, "inside.mp4"), 10)

	cases := []struct {
		name string
		req  DownloadRequest
		want string
	}{
		{
			name: "relative escape",
			req:  DownloadRequest{MountRoot: mountRoot, MountPath: "../../etc", MediaRoot: t.TempDir(), Title: title},
			want: "escapes the mount root",
		},
		{
			name: "absolute outside mount",
			req:  DownloadRequest{MountRoot: mountRoot, MountPath: filepath.Join(outside, "secret.mp4"), MediaRoot: t.TempDir(), Title: title},
			want: "outside mount root",
		},
		{
			name: "mount root itself",
			req:  DownloadRequest{MountRoot: mountRoot, MountPath: mountRoot, MediaRoot: t.TempDir(), Title: title},
			want: "mount root itself",
		},
		{
			name: "relative media root",
			req:  DownloadRequest{MountRoot: mountRoot, MountPath: "inside.mp4", MediaRoot: "relative/media", Title: title},
			want: "absolute",
		},
		{
			name: "missing mount root",
			req:  DownloadRequest{MountPath: "inside.mp4", MediaRoot: t.TempDir(), Title: title},
			want: "mount root is empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (&Downloader{FreeSpace: largeFree}).Download(context.Background(), tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one containing %q", err, tc.want)
			}
			if _, statErr := os.Stat(filepath.Join(mountRoot, "inside.mp4")); statErr != nil {
				t.Fatalf("source was touched by a rejected request: %v", statErr)
			}
		})
	}
}

// TestDownloadNoVideoKeepsSource: a directory with only subtitles must not be
// treated as a successful download (and must not be deleted).
func TestDownloadNoVideoKeepsSource(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E01.srt"), 20)
	mediaRoot := t.TempDir()

	_, err := (&Downloader{FreeSpace: largeFree}).Download(context.Background(), DownloadRequest{
		MountRoot: mountRoot, MountPath: "某剧 (2024)", MediaRoot: mediaRoot,
		Title: panTitle(), DeleteAfterCopy: true,
	})
	if err == nil || !strings.Contains(err.Error(), "no video files") {
		t.Fatalf("error = %v, want no-video-files", err)
	}
	if _, statErr := os.Stat(filepath.Join(show, "某剧.S01E01.srt")); statErr != nil {
		t.Fatalf("source was deleted even though nothing was materialized: %v", statErr)
	}
}

// TestDownloadRefusesToOverwriteDifferentContent is the safety contract that
// replaced the old "overwrite in place": a same-named library file with other
// content is a real media file first, not a file this round may replace.
func TestDownloadRefusesToOverwriteDifferentContent(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	sourceFile := filepath.Join(show, "某剧.S01E01.mp4")
	writePanFile(t, sourceFile, 128)
	mediaRoot := t.TempDir()
	targetDir := filepath.Join(mediaRoot, "tv", "某剧 (2024)")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(targetDir, "某剧.S01E01.mp4")
	original, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	original[0] ^= 1
	if err := os.WriteFile(existing, original, 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(targetDir, "keep-me.nfo")
	if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	downloader := &Downloader{FreeSpace: largeFree}
	_, err = downloader.Download(context.Background(), DownloadRequest{
		MountRoot: mountRoot, MountPath: "某剧 (2024)", MediaRoot: mediaRoot,
		Title: panTitle(), DeleteAfterCopy: true,
	})
	if _, statErr := os.Stat(sourceFile); statErr != nil {
		t.Fatal(statErr)
	}
	var conflict *libraryfile.PublishConflict
	if !errors.As(err, &conflict) || conflict.Reason != "content_mismatch" {
		t.Fatalf("Download = %v, want an explicit refusal to overwrite", err)
	}
	got, readErr := os.ReadFile(existing)
	if readErr != nil || string(got) != string(original) {
		t.Fatalf("existing library file was changed: %q (err=%v)", got, readErr)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("unrelated file in the target directory was removed: %v", statErr)
	}
	// No half-published temp file left behind.
	if leftovers, globErr := filepath.Glob(filepath.Join(targetDir, ".rk-publish-*")); globErr != nil || len(leftovers) != 0 {
		t.Fatalf("temp files left after a refused copy: %v (err=%v)", leftovers, globErr)
	}
}

// TestDownloadReusesIdenticalExistingFile is the normal retry: the copy already
// landed, registration failed, and the same bytes are still there. The file is
// recognised (not rewritten) and reported as reused.
func TestDownloadReusesIdenticalExistingFile(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	sourceFile := filepath.Join(show, "某剧.S01E01.mp4")
	writePanFile(t, sourceFile, 256)
	mediaRoot := t.TempDir()
	targetDir := filepath.Join(mediaRoot, "tv", "某剧 (2024)")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(targetDir, "某剧.S01E01.mp4")
	body, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, body, 0o644); err != nil {
		t.Fatal(err)
	}

	downloader := &Downloader{FreeSpace: largeFree}
	result, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot: mountRoot, MountPath: "某剧 (2024)", MediaRoot: mediaRoot,
		Title: panTitle(), DeleteAfterCopy: false,
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if result.Reused != 1 {
		t.Fatalf("Reused = %d, want 1", result.Reused)
	}
	if len(result.Files) != 1 {
		t.Fatalf("Files = %+v, want the recognised artifact", result.Files)
	}
	if len(result.SourceFiles) != 1 || result.SourceFiles[0] != sourceFile {
		t.Fatalf("SourceFiles = %v, want the staging file this copy proved", result.SourceFiles)
	}
}

// TestDownloadRefusesASymlinkedTitleDirectory: publishing must not go through a
// symlinked title folder (it can point at another title or outside the library).
func TestDownloadRefusesASymlinkedTitleDirectory(t *testing.T) {
	mountRoot := t.TempDir()
	writePanFile(t, filepath.Join(mountRoot, "某剧 (2024)", "某剧.S01E01.mp4"), 64)
	mediaRoot := t.TempDir()
	external := t.TempDir()
	tvDir := filepath.Join(mediaRoot, "tv")
	if err := os.MkdirAll(tvDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(tvDir, "某剧 (2024)")); err != nil {
		t.Fatal(err)
	}

	downloader := &Downloader{FreeSpace: largeFree}
	_, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot: mountRoot, MountPath: "某剧 (2024)", MediaRoot: mediaRoot,
		Title: panTitle(), DeleteAfterCopy: false,
	})
	if err == nil || (!strings.Contains(err.Error(), "symlink") && !strings.Contains(err.Error(), "符号链接")) {
		t.Fatalf("Download = %v, want a symlinked-title-directory refusal", err)
	}
	if entries, readErr := os.ReadDir(external); readErr != nil || len(entries) != 0 {
		t.Fatalf("files were published through the symlinked title directory: %v (err=%v)", entries, readErr)
	}
}

// TestDownloadRefusesSymlinkedDestination: a symlink at the target path (dangling
// or pointing elsewhere) is never replaced or followed.
func TestDownloadRefusesSymlinkedDestination(t *testing.T) {
	mountRoot := t.TempDir()
	show := filepath.Join(mountRoot, "某剧 (2024)")
	writePanFile(t, filepath.Join(show, "某剧.S01E01.mp4"), 64)
	mediaRoot := t.TempDir()
	targetDir := filepath.Join(mediaRoot, "tv", "某剧 (2024)")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.mp4")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(targetDir, "某剧.S01E01.mp4")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	downloader := &Downloader{FreeSpace: largeFree}
	_, err := downloader.Download(context.Background(), DownloadRequest{
		MountRoot: mountRoot, MountPath: "某剧 (2024)", MediaRoot: mediaRoot,
		Title: panTitle(), DeleteAfterCopy: false,
	})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Download = %v, want a symlink refusal", err)
	}
	info, statErr := os.Lstat(link)
	if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink was replaced: mode=%v err=%v", info.Mode(), statErr)
	}
	if got, readErr := os.ReadFile(outside); readErr != nil || string(got) != "outside" {
		t.Fatalf("the symlink target was modified: %q (err=%v)", got, readErr)
	}
}

func TestDownloadPreservesPanContainersAndEmptyAttachments(t *testing.T) {
	mount, root := t.TempDir(), t.TempDir()
	files := map[string]int{"show.m4v": 7, "extra.rmvb": 2, "extra.m2ts": 3, "empty.srt": 0}
	for name, size := range files {
		writePanFile(t, filepath.Join(mount, "show", name), size)
	}
	req := DownloadRequest{MountRoot: mount, MountPath: "show", MediaRoot: root, Title: panTitle()}
	d := Downloader{FreeSpace: largeFree}
	got, err := d.Download(context.Background(), req)
	if err != nil || len(got.Files) != 1 || filepath.Base(*got.Files[0].Path) != "show.m4v" {
		t.Fatalf("download = %+v, %v", got, err)
	}
	for name, size := range files {
		info, err := os.Stat(filepath.Join(root, "tv", "某剧 (2024)", name))
		if err != nil || info.Size() != int64(size) {
			t.Fatalf("%s = %v, %v", name, info, err)
		}
	}
}

func TestDownloadLowSpaceRetryCountsOnlyMissingBytes(t *testing.T) {
	mount, root := t.TempDir(), t.TempDir()
	writePanFile(t, filepath.Join(mount, "show", "video.mkv"), 1024)
	writePanFile(t, filepath.Join(mount, "show", "empty.srt"), 0)
	req := DownloadRequest{MountRoot: mount, MountPath: "show", MediaRoot: root, Title: panTitle()}
	free := int64(4096)
	d := Downloader{FreeSpace: func(string) (int64, error) { return free, nil }}
	first, err := d.Download(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	dest := *first.Files[0].Path
	before, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	free = 0
	reused, err := d.Download(context.Background(), req)
	if err != nil || reused.Reused != 2 || reused.Bytes != 1024 {
		t.Fatalf("retry = %+v, %v", reused, err)
	}
	after, err := os.Stat(dest)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("retry replaced video: %v", err)
	}
	writePanFile(t, filepath.Join(mount, "show", "new.srt"), 10)
	free = 11
	if _, err := d.Download(context.Background(), req); err == nil {
		t.Fatal("missing attachment did not require headroom")
	}
	free = 12
	if got, err := d.Download(context.Background(), req); err != nil || got.Reused != 2 || got.Bytes != 1034 {
		t.Fatalf("partial retry = %+v, %v", got, err)
	}
}
