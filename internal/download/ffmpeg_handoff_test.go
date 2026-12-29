//go:build ffmpeg

package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func writeFFmpegHandoff(t *testing.T, d Drive, size string) (completion, []byte) {
	t.Helper()
	row := completion{DriveID: d.ID, TMDBID: 101, Season: 1, Episode: 1, File: "Test Show S01E01 2160p.mkv", Quality: "2160p"}
	data := writeFFmpegVideo(t, filepath.Join(d.Root, row.File), size)
	row.Bytes, row.SHA256 = int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data))
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.Root, ".rk-ready", "101-s1-e1.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return row, data
}

func writeFFmpegVideo(t *testing.T, path, size string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Two frames and a silent track match the one-minute episode runtime.
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", "color=s="+size+":r=1/30",
		"-f", "lavfi", "-i", "anullsrc=r=8000:cl=mono",
		"-t", "60", "-c:v", "mpeg4", "-c:a", "flac", "-threads", "1", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate clip: %v\n%s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The Linux image check mounts the same staging directory twice and gives
// the downloader a read-only alias. Both bind boundaries have the same st_dev.
func TestFFmpegBindPublication(t *testing.T) {
	if os.Getenv("RK_TEST_PUBLISH_BINDS") != "1" {
		t.Skip("requires disposable mounts from check-pansearch-linux.sh")
	}
	const media, incoming, oldStage = "/data/media", "/data/download", "/config/downloads/staging"
	legacy, err := os.Stat(oldStage)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := os.Stat(StagingDir(media))
	if err != nil || !os.SameFile(legacy, stage) {
		t.Fatal("expected aliases of the same staging directory")
	}
	if err := checkPublication(oldStage, media, "", true); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("separate bind should fail a real link: %v", err)
	}
	if err := ProbePublication(media, ""); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.mediaRoot, f.cfg.MediaRoot, f.cfg.StagingDir = media, media, StagingDir(media)
	f.cfg.SavePath, f.adapter.savePath = incoming, incoming
	f.cfg.Verifier = nil
	if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 1, RuntimeMinutes: intPtr(1)}); err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(f.sourcePath)
	clip := writeFFmpegVideo(t, filepath.Join("/data/seed", name), "1920x1080")
	src := filepath.Join(incoming, name)
	original, err := os.Stat(src)
	if err != nil || original.Mode().Perm()&0444 != 0444 {
		t.Fatal("expected a readable download on the separate mount")
	}
	c := &f.adapter.candidates[0]
	c.Size = int64(len(clip))
	c.ExternalID, c.Payload = singleTorrent(t, name, c.Size)
	c.PayloadSHA256 = fmt.Sprintf("%x", sha256.Sum256(c.Payload))
	f.adapter.fileMap[c.ExternalID] = []ExternalFile{{Name: name, Size: c.Size, Completed: c.Size, Progress: 1, Priority: 1}}
	f.adapter.states[c.ExternalID] = ExternalState{State: "uploading", SavePath: incoming, Category: f.cfg.Category, Size: c.Size, Downloaded: c.Size, Progress: 1, Complete: true}
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobIngesting, 10)
	f.runUntil(t, f.reopen(t), registry.JobCompleted, 10)
	ingests, err := f.st.ListIngests(f.ctx, store.IngestFilter{})
	if err != nil || len(ingests) != 1 || ingests[0].State != registry.IngestCommitted || ingests[0].CleanedAt == nil {
		t.Fatalf("expected one committed, cleaned ingest: %v", err)
	}
	row := ingests[0]
	final, dev, ino, err := regularIdentity(row.FinalPath)
	if err != nil || os.SameFile(original, final) || int64(dev) != row.StagedDev || int64(ino) != row.StagedIno {
		t.Fatal("expected an independent copy linked from staging into the library")
	}
	for _, path := range []string{src, row.FinalPath} {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, clip) {
			t.Fatal("source or published video changed")
		}
	}
	if _, adds, _, _, _, _, _ := f.adapter.counts(); adds != 1 || f.scan.count() != 1 {
		t.Fatalf("adds=%d scans=%d", adds, f.scan.count())
	}
}

func TestFFmpegDriveHandoff(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		size string
		want registry.JobState
	}{
		{"1920x1080", registry.JobCompleted},
		{"1280x720", registry.JobWaiting},
	} {
		t.Run(tc.size, func(t *testing.T) {
			f := driveFixture(t, "aliyun", "pan")
			f.cfg.Verifier = nil
			qualityIntent(t, f, "2160p", "1080p")
			if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 1, RuntimeMinutes: intPtr(1)}); err != nil {
				t.Fatal(err)
			}
			strm := f.addStrm(t)
			drive := f.cfg.Drives[0]
			input, clip := writeFFmpegHandoff(t, drive, tc.size)
			files := map[string][]byte{filepath.Join(drive.Root, input.File): clip, f.strmPath: strm}
			if plan := f.plan(t); len(plan.Errors) != 0 || len(plan.Created) != 1 {
				t.Fatalf("initial plan: %+v", plan)
			}
			job := driveRun(t, f, tc.want)
			if job.TargetQuality != "2160p" || job.MinQuality != "1080p" {
				t.Fatalf("preference=%s, minimum=%s", job.TargetQuality, job.MinQuality)
			}

			wantVideos := 0
			if tc.want == registry.JobCompleted {
				wantVideos = 1
				files[f.finalPath] = clip
				if plan := f.plan(t); len(plan.Created) != 0 || len(plan.Errors) != 0 {
					t.Fatalf("repeat plan: %+v", plan)
				}
				runner := f.runner(t)
				if report, err := runner.Recover(f.ctx); err != nil || len(report.Errors) != 0 {
					t.Fatal(report, err)
				}
				report, err := runner.RunDue(f.ctx, 1)
				if err != nil || len(report.Errors) != 0 || report.Advanced != 0 || len(f.jobs(t)) != 1 {
					t.Fatalf("repeat run: %+v, err=%v", report, err)
				}
			} else {
				if strValue(job.WaitReason) != "verification" || strValue(job.ResumeState) != "searching" {
					t.Fatalf("unexpected retry: %s %s", strValue(job.WaitReason), strValue(job.ResumeState))
				}
				resumeDrive(t, f, job)
				if plan := f.plan(t); len(plan.Created) != 0 || len(plan.Errors) != 0 {
					t.Fatalf("repeat plan: %+v", plan)
				}
				waiting := driveRun(t, f, registry.JobWaiting)
				if waiting.ID != job.ID || waiting.AttemptNo != 1 || strValue(waiting.WaitReason) != "delivery_policy" {
					t.Fatal("below-minimum clip was selected again")
				}
			}

			for path, want := range files {
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("missing or changed %s: %v", filepath.Base(path), err)
				}
			}
			attempts, err := f.st.ListAttempts(f.ctx, job.ID)
			if err != nil || len(attempts) != 1 || attempts[0].SubmitCount != 1 {
				t.Fatalf("attempts=%d, err=%v", len(attempts), err)
			}
			fetch, err := f.st.DeliveryStep(f.ctx, attempts[0].ID, registry.DeliveryFetch)
			if err != nil || fetch.State != registry.SubmissionConfirmed || fetch.ReceiptRef == "" {
				t.Fatalf("missing fetch receipt: state=%s, err=%v", fetch.State, err)
			}
			ledger := upgradeLedger(t, f, attempts[0].ID)
			ingests, err := f.st.ListIngests(f.ctx, store.IngestFilter{})
			if err != nil || len(ingests) != wantVideos {
				t.Fatalf("ingests=%d, want %d, err=%v", len(ingests), wantVideos, err)
			}
			commits, err := f.st.CountEventsByTopic(f.ctx, "download.ingest.committed")
			if err != nil || commits != wantVideos || f.scan.count() != wantVideos {
				t.Fatalf("commits=%d, scans=%d, want %d, err=%v", commits, f.scan.count(), wantVideos, err)
			}
			artifacts, err := f.st.ListArtifacts(f.ctx, 0)
			if err != nil || len(artifacts) != 1+wantVideos || strValue(artifacts[0].Path) != f.strmPath {
				t.Fatalf("expected original stream and %d videos, registrations=%d, err=%v", wantVideos, len(artifacts), err)
			}
			entries, err := os.ReadDir(filepath.Dir(f.strmPath))
			if err != nil || len(entries) != len(artifacts) {
				t.Fatalf("library files=%d, registrations=%d, err=%v", len(entries), len(artifacts), err)
			}
			if tc.want == registry.JobWaiting {
				if ledger.State != registry.AttemptEpisodeRejected || strValue(ledger.ErrorClass) != "verification" ||
					ledger.MeasuredWidth != 1280 || ledger.MeasuredHeight != 720 || job.MinWidth != 1920 || job.MinHeight != 1080 {
					t.Fatalf("unexpected rejection: %s %dx%d, minimum %dx%d", strValue(ledger.ErrorClass),
						ledger.MeasuredWidth, ledger.MeasuredHeight, job.MinWidth, job.MinHeight)
				}
				if ledger.ArtifactID != nil || ledger.LibraryPath != nil {
					t.Fatal("below-minimum clip has a library entry")
				}
				return
			}

			ingest := ingests[0]
			if ingest.State != registry.IngestCommitted || ingest.AttemptID != ledger.AttemptID || ingest.FinalPath != f.finalPath ||
				ingest.StagedBytes != input.Bytes || ingest.StagedSHA256 != input.SHA256 {
				t.Fatalf("wrong publication: %s %s, bytes=%d, sha256=%s",
					ingest.State, filepath.Base(ingest.FinalPath), ingest.StagedBytes, ingest.StagedSHA256)
			}
			if ledger.MeasuredQuality != "1080p" || ledger.MeasuredWidth != 1920 || ledger.MeasuredHeight != 1080 {
				t.Fatalf("measured %s at %dx%d", ledger.MeasuredQuality, ledger.MeasuredWidth, ledger.MeasuredHeight)
			}
			if ledger.State != registry.AttemptEpisodeRegistered || strValue(ledger.LibraryPath) != f.finalPath ||
				strValue(ledger.SHA256) != input.SHA256 || ledger.Bytes == nil || *ledger.Bytes != input.Bytes ||
				ledger.ArtifactID == nil || *ledger.ArtifactID != artifacts[1].ID || strValue(artifacts[1].Path) != f.finalPath {
				t.Fatalf("registration mismatch: %s %s, sha256=%s", ledger.State, filepath.Base(strValue(ledger.LibraryPath)), strValue(ledger.SHA256))
			}
		})
	}
}
