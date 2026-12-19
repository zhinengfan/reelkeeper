package play_test

// Verification depth. The same URL check now answers two questions — "is the
// entry still handing out a playlist?" (manifest) and "does the first segment
// really carry media bytes?" (first_segment) — and the result says which one was
// reached. Both depths reuse the play-time judgement (Parse + the sampling
// probe's byte sniffer), so a verify pass cannot disagree with playback about the
// same segment.
//
// httptest only; no real CMS, CDN or NAS.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/play"
)

// depthServer serves a media playlist whose single segment is served by the same
// server; segment behaviour is chosen by the test.
type depthServer struct {
	server   *httptest.Server
	segments int64
	// segmentBody is what /seg.ts answers (default: TS-looking bytes).
	segmentBody []byte
	segmentCode int
	// playlistBody overrides the playlist entirely (master playlist, no
	// segments, HTML…).
	playlistBody string
	// segmentDelay slows the segment response (cancellation tests).
	segmentDelay time.Duration
}

func newDepthServer(t *testing.T) *depthServer {
	t.Helper()
	ds := &depthServer{segmentBody: depthTSBytes()}
	ds.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/seg.ts":
			ds.segments++
			if ds.segmentDelay > 0 {
				select {
				case <-time.After(ds.segmentDelay):
				case <-r.Context().Done():
					return
				}
			}
			if ds.segmentCode != 0 {
				http.Error(w, "nope", ds.segmentCode)
				return
			}
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(ds.segmentBody)
		case r.URL.Path == "/hls":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if ds.playlistBody != "" {
				_, _ = io.WriteString(w, ds.playlistBody)
				return
			}
			_, _ = io.WriteString(w,
				"#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\n/seg.ts\n#EXT-X-ENDLIST\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ds.server.Close)
	return ds
}

// depthTSBytes is longer than the playback sample floor so the byte sniff (not
// the length) decides the verdict.
func depthTSBytes() []byte {
	body := make([]byte, 188*8)
	for i := 0; i < len(body); i += 188 {
		body[i] = 0x47
	}
	return body
}

// depthJPEGBytes is an unmistakable non-media body, padded past the floor.
func depthJPEGBytes() []byte {
	body := make([]byte, 2048)
	copy(body, []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'})
	return body
}

// TestParseVerifyDepth rejects typos instead of defaulting: a silently downgraded
// spot check would report "verified" at the cheaper depth.
func TestParseVerifyDepth(t *testing.T) {
	for _, raw := range []string{"manifest", " MANIFEST ", "first_segment", "first-segment", "segment"} {
		if _, err := play.ParseVerifyDepth(raw); err != nil {
			t.Errorf("ParseVerifyDepth(%q) = %v, want a depth", raw, err)
		}
	}
	for _, raw := range []string{"", "deep", "firstseg"} {
		if _, err := play.ParseVerifyDepth(raw); err == nil {
			t.Errorf("ParseVerifyDepth(%q) = nil error, want a rejection", raw)
		}
	}
	if depth, _ := play.ParseVerifyDepth("FIRST_SEGMENT"); depth != play.VerifyFirstSegment {
		t.Errorf("depth = %q, want first_segment", depth)
	}
}

// TestVerifyURLManifestDepthDoesNotFetchASegment keeps the cheap pass cheap: it
// proves the playlist parses and records how many segments it declared, without
// touching the media CDN.
func TestVerifyURLManifestDepthDoesNotFetchASegment(t *testing.T) {
	ds := newDepthServer(t)
	check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyManifest, 0)
	if err != nil {
		t.Fatalf("VerifyURL(manifest): %v", err)
	}
	if check.Depth != play.VerifyManifest {
		t.Errorf("depth = %q, want manifest", check.Depth)
	}
	if check.Segments != 1 {
		t.Errorf("segments = %d, want 1", check.Segments)
	}
	if check.SampledBytes != 0 || check.Media != "" {
		t.Errorf("manifest depth sampled %d bytes (media=%q), want no sample", check.SampledBytes, check.Media)
	}
	if ds.segments != 0 {
		t.Errorf("segment requests = %d, want 0 at manifest depth", ds.segments)
	}
}

// TestVerifyURLFirstSegmentSamplesAndJudgesMedia is the depth that proves bytes:
// the first segment is fetched through the play-time sampler and classified by the
// same byte-level sniff.
func TestVerifyURLFirstSegmentSamplesAndJudgesMedia(t *testing.T) {
	ds := newDepthServer(t)
	check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyFirstSegment, 64<<10)
	if err != nil {
		t.Fatalf("VerifyURL(first_segment): %v", err)
	}
	if check.Depth != play.VerifyFirstSegment || check.Segments != 1 {
		t.Errorf("check = %+v, want first_segment with 1 segment", check)
	}
	if check.Media != "mpeg-ts" {
		t.Errorf("media = %q, want mpeg-ts", check.Media)
	}
	if check.SampledBytes != int64(len(depthTSBytes())) {
		t.Errorf("sampled_bytes = %d, want %d", check.SampledBytes, len(depthTSBytes()))
	}
	if ds.segments != 1 {
		t.Errorf("segment requests = %d, want 1", ds.segments)
	}
}

// TestVerifyURLFirstSegmentRejectsNonMedia is the field counterexample at verify
// time: a playlist that parses, a segment that answers 200 with a JPEG. The error
// wraps ErrNotMedia (so the caller can name the media problem) and the manifest
// part of the evidence is still reported.
func TestVerifyURLFirstSegmentRejectsNonMedia(t *testing.T) {
	ds := newDepthServer(t)
	ds.segmentBody = depthJPEGBytes()
	check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyFirstSegment, 64<<10)
	if !errors.Is(err, play.ErrNotMedia) {
		t.Fatalf("err = %v, want ErrNotMedia", err)
	}
	if check.Status != http.StatusOK || check.Segments != 1 || check.SampledBytes == 0 {
		t.Errorf("check = %+v, want the manifest evidence kept (status/segments/bytes)", check)
	}
	if check.Media != "not-media" {
		t.Errorf("media = %q, want not-media", check.Media)
	}
}

// TestVerifyURLFirstSegmentReportsSegmentStatus separates "the playlist is fine,
// the segment is gone" from a bad playlist: the error is not ErrBadPlaylist and
// the status stays the playlist's 200.
func TestVerifyURLFirstSegmentReportsSegmentStatus(t *testing.T) {
	ds := newDepthServer(t)
	ds.segmentCode = http.StatusNotFound
	check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyFirstSegment, 64<<10)
	if err == nil {
		t.Fatal("err = nil, want the segment failure")
	}
	if errors.Is(err, play.ErrBadPlaylist) {
		t.Fatalf("err = %v, want a segment failure, not a bad playlist", err)
	}
	if !errors.Is(err, play.ErrUpstream) || !strings.Contains(err.Error(), "404") {
		t.Errorf("err = %v, want ErrUpstream naming the 404", err)
	}
	if check.Segments != 1 || check.SampledBytes != 0 {
		t.Errorf("check = %+v, want the parsed manifest and no bytes", check)
	}
}

// TestVerifyURLFirstSegmentRefusesMasterAndEmptyPlaylists keeps "nothing to
// sample" explicit instead of counting it as a pass.
func TestVerifyURLFirstSegmentRefusesMasterAndEmptyPlaylists(t *testing.T) {
	master := newDepthServer(t)
	master.playlistBody = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nv1/index.m3u8\n"
	if _, err := newVerifier().VerifyURL(context.Background(), master.server.URL+"/hls", play.VerifyFirstSegment, 4096); err == nil {
		t.Error("master playlist at first_segment depth: nil error, want a refusal")
	}

	empty := newDepthServer(t)
	empty.playlistBody = "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-ENDLIST\n"
	if _, err := newVerifier().VerifyURL(context.Background(), empty.server.URL+"/hls", play.VerifyFirstSegment, 4096); err == nil {
		t.Error("playlist without segments at first_segment depth: nil error, want a refusal")
	}
}

// TestVerifyURLCancellationIsNotAVerdict: a canceled pass must not produce a
// media verdict about the segment.
func TestVerifyURLCancellationIsNotAVerdict(t *testing.T) {
	ds := newDepthServer(t)
	ds.segmentDelay = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	check, err := newVerifier().VerifyURL(ctx, ds.server.URL+"/hls", play.VerifyFirstSegment, 64<<10)
	if err == nil {
		t.Fatal("err = nil, want the cancellation")
	}
	if ctx.Err() == nil {
		t.Fatalf("ctx.Err() = nil after a canceled sample; the caller must be able to see the cancel")
	}
	if errors.Is(err, play.ErrNotMedia) || errors.Is(err, play.ErrBadPlaylist) {
		t.Fatalf("err = %v: a canceled sample must not be judged as bad media or a bad playlist", err)
	}
	if check.Segments != 1 {
		t.Errorf("segments = %d, want the manifest evidence before the cancel", check.Segments)
	}
	if check.Media != "" || check.SampledBytes != 0 {
		t.Errorf("check = %+v, want no media verdict for a canceled sample", check)
	}
}

// TestVerifyURLReportsTheStageActuallyReached is the depth-honesty contract: the
// requested depth is not the stage the check reached. A failed /hls answer stops
// at the manifest even when first_segment was requested, and a valid master
// playlist is a *valid* manifest that simply cannot be sampled (not a bad one).
func TestVerifyURLReportsTheStageActuallyReached(t *testing.T) {
	t.Run("hls 503 at first_segment depth", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusServiceUnavailable)
		}))
		t.Cleanup(server.Close)
		check, err := newVerifier().VerifyURL(context.Background(), server.URL+"/hls", play.VerifyFirstSegment, 64<<10)
		if err == nil {
			t.Fatal("err = nil, want the 503")
		}
		if check.Depth != play.VerifyFirstSegment {
			t.Errorf("depth = %q, want the requested first_segment", check.Depth)
		}
		if check.Stage != play.VerifyStageManifest {
			t.Errorf("stage = %q, want manifest: the entry never answered", check.Stage)
		}
		if check.Status != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", check.Status)
		}
	})

	t.Run("master playlist", func(t *testing.T) {
		ds := newDepthServer(t)
		ds.playlistBody = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nv1/index.m3u8\n"
		check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyFirstSegment, 4096)
		if !errors.Is(err, play.ErrPlaylistNotMedia) {
			t.Fatalf("err = %v, want ErrPlaylistNotMedia (a valid playlist, not a broken one)", err)
		}
		if errors.Is(err, play.ErrBadPlaylist) {
			t.Fatalf("err = %v: a master playlist is not a bad playlist", err)
		}
		if check.Stage != play.VerifyStageManifest {
			t.Errorf("stage = %q, want manifest", check.Stage)
		}
		if ds.segments != 0 {
			t.Errorf("segment requests = %d, want 0 (no variant selection)", ds.segments)
		}
	})

	t.Run("ciphertext is unproven", func(t *testing.T) {
		ds := newDepthServer(t)
		body := make([]byte, 2048)
		for i := range body {
			body[i] = byte((i*37 + 11) & 0xFF)
		}
		ds.segmentBody = body
		check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyFirstSegment, 64<<10)
		if !errors.Is(err, play.ErrSegmentUnproven) {
			t.Fatalf("err = %v, want ErrSegmentUnproven", err)
		}
		if errors.Is(err, play.ErrNotMedia) {
			t.Fatalf("err = %v: an unrecognized container must not be reported as proven non-media", err)
		}
		if check.Stage != play.VerifyStageSegment || check.Media != "unknown-container" || check.SampledBytes == 0 {
			t.Errorf("check = %+v, want the segment stage with the bytes read", check)
		}
	})

	t.Run("manifest success keeps the manifest stage", func(t *testing.T) {
		ds := newDepthServer(t)
		check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyManifest, 0)
		if err != nil {
			t.Fatalf("VerifyURL(manifest): %v", err)
		}
		if check.Stage != play.VerifyStageManifest {
			t.Errorf("stage = %q, want manifest at manifest depth", check.Stage)
		}
	})
}

func TestVerifyURLEncryptedSegmentIsUnproven(t *testing.T) {
	ds := newDepthServer(t)
	ds.playlistBody = "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n#EXTINF:2,\n/seg.ts\n"
	check, err := newVerifier().VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyFirstSegment, 4096)
	if !errors.Is(err, play.ErrSegmentUnproven) || check.Media != "unknown-container" || check.SampledBytes == 0 {
		t.Fatalf("encrypted sample media=%q bytes=%d err=%v", check.Media, check.SampledBytes, err)
	}
}

func TestVerifyURLUsesDefaultClientForSegment(t *testing.T) {
	ds := newDepthServer(t)
	var server *play.Server
	check, err := server.VerifyURL(context.Background(), ds.server.URL+"/hls", play.VerifyFirstSegment, 4096)
	if err != nil || check.Media != "mpeg-ts" {
		t.Fatalf("media=%q err=%v", check.Media, err)
	}
}
