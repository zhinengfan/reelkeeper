package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestArtifactVerifyMappedApply(t *testing.T) {
	const stored = "/data/media/show.strm"
	const content = "http://rk.test/hls?tmdb=21&type=tv&season=1&ep=1"
	for _, change := range []string{"unchanged", "replace root", "replace file with link", "remove"} {
		t.Run(change, func(t *testing.T) {
			f := newArtifactVerifyFixture(t)
			root := t.TempDir()
			local := filepath.Join(root, "show.strm")
			if err := os.WriteFile(local, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			f.writeArtifactRow(t, 21, "show", "strm", stored, nil, nil)
			f.startProbeServer(t, func(w http.ResponseWriter, r *http.Request) {
				var err error
				switch change {
				case "replace root":
					backup := filepath.Join(f.dir, "old")
					if err = os.Rename(root, backup); err == nil {
						err = os.Mkdir(root, 0700)
					}
					if err == nil {
						err = os.WriteFile(local, []byte(content), 0600)
					}
				case "replace file with link":
					if err = os.Rename(local, local+".old"); err == nil {
						err = os.Symlink(local+".old", local)
					}
				case "remove":
					err = os.Remove(local)
				}
				if err != nil {
					t.Error(err)
				}
				(&playlistServer{}).handler()(w, r)
			})
			out, err := runCLI(t, "--config", f.dir, "--json", "artifact", "verify", "--media-root", root, "--stored-root", "/data/media", "--apply")
			if err != nil {
				t.Fatal(err)
			}
			item := decodeArtifactVerifyReport(t, out).Items[0]
			row := f.artifacts(t)[0]
			want := change == "unchanged"
			if item.Path != stored || *row.Path != stored || item.Verified != want || item.Applied != want || (row.VerifiedAt != nil) != want || item.ContentChanged == want {
				t.Fatal(out)
			}
		})
	}
}

func TestArtifactVerifyRejectsUnsafePaths(t *testing.T) {
	f := newArtifactVerifyFixture(t)
	if err := os.Symlink(f.dir, filepath.Join(f.mediaRoot, "link")); err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{"/data/media2/show.strm", "../sources.yaml", "/data/media/link/sources.yaml", "/data/media/missing.strm"} {
		f.writeArtifactRow(t, int64(i+1), "show", "strm", path, nil, nil)
	}
	out, err := runCLI(t, "--config", f.dir, "--json", "artifact", "verify", "--stored-root", "/data/media", "--apply")
	if err != nil {
		t.Fatal(err)
	}
	report := decodeArtifactVerifyReport(t, out)
	if report.Failed != 4 || report.Failures.Unreadable != 4 {
		t.Fatal(out)
	}
	for _, row := range f.artifacts(t) {
		if row.VerifiedAt != nil {
			t.Fatal(out)
		}
	}
	for _, args := range [][]string{{"--stored-root", "relative"}, {"--media-root", filepath.Join(f.dir, "missing")}, {"--stored-root", "/"}} {
		if _, err := runCLI(t, append([]string{"--config", f.dir, "artifact", "verify"}, args...)...); err == nil {
			t.Fatal(args)
		}
	}
}
