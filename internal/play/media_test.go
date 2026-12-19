package play

// The content judgement (media.go), pinned on fixtures.
//
// Field counterexample (deployment baseline 9ef09dc): one HLS playlist answered 200
// with 931 segments, every segment announced Content-Type: video/mp2t, and the four
// sampled segments were JPEG images. The old check accepted the declared type and
// the byte count, so the line was reported as "measured and fast" and played as a
// black screen. These tests fix the rules: bytes decide, Content-Type never decides
// alone, fake media is never a success, and a recognized alternative wins — while
// real TS, fMP4, encrypted segments and the "unsampled" semantics keep working.

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// TestSniffSegmentJudgesBytesNotContentType is the rule table. The function takes
// bytes only — there is no Content-Type argument to trust.
func TestSniffSegmentJudgesBytesNotContentType(t *testing.T) {
	isoBox := func(boxType string) []byte {
		body := make([]byte, 64)
		binary.BigEndian.PutUint32(body[:4], uint32(len(body)))
		copy(body[4:8], boxType)
		return body
	}
	adts := append([]byte{0xFF, 0xF1}, make([]byte, 62)...)
	annexB := append([]byte{0x00, 0x00, 0x00, 0x01, 0x67}, make([]byte, 58)...)
	random := make([]byte, 64) // AES-128 ciphertext looks like this
	for i := range random {
		random[i] = byte(0xA5 ^ (i * 7))
	}

	var bdav []byte
	for i := 0; i < 6; i++ {
		bdav = append(bdav, 0, 0, 0, byte(i))
		bdav = append(bdav, makeTS(1)...)
	}

	cases := []struct {
		name string
		body []byte
		want mediaKind
	}{
		{"mpeg-ts", fakeTSBody(1024), mediaTransportStream},
		{"mpeg-ts-192-byte-stride", bdav, mediaTransportStream},
		{"fmp4-init", isoBox("ftyp"), mediaISOBox},
		{"fmp4-media", isoBox("moof"), mediaISOBox},
		{"adts-aac", adts, mediaElementary},
		{"h264-annex-b", annexB, mediaElementary},
		{"id3", append([]byte("ID3"), make([]byte, 60)...), mediaElementary},
		{"jpeg", fakeJPEGBody(2048), mediaNotMedia},
		{"png", append([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, make([]byte, 56)...), mediaNotMedia},
		{"gif", append([]byte("GIF89a"), make([]byte, 58)...), mediaNotMedia},
		{"pdf", append([]byte("%PDF-1.7"), make([]byte, 55)...), mediaNotMedia},
		{"zip", append([]byte{'P', 'K', 0x03, 0x04}, make([]byte, 60)...), mediaNotMedia},
		{"html-error-page", []byte("\n  <!DOCTYPE html><html><body>403</body></html>"), mediaNotMedia},
		{"json-error", []byte(`{"code":0,"msg":"upstream exploded"}`), mediaNotMedia},
		{"playlist-as-segment", []byte("#EXTM3U\n#EXTINF:2,\nseg.ts\n"), mediaNotMedia},
		{"ciphertext-or-unknown", random, mediaUnknown},
		{"empty", nil, mediaNotMedia},
	}
	for _, testCase := range cases {
		if got := sniffSegment(testCase.body); got != testCase.want {
			t.Errorf("%s: sniffSegment = %s, want %s", testCase.name, got, testCase.want)
		}
	}
}

// TestJPEGSegmentIsNotMeasuredAndTheAlternativeWins is the field case end to end:
// the JPEG line must not be reported as measured, and the recognized line wins —
// even though the JPEG line is the faster one to fetch.
func TestJPEGSegmentIsNotMeasuredAndTheAlternativeWins(t *testing.T) {
	fake := playbackSite("fake", 60)
	fake.segmentJPEG = true
	real := playbackSite("real", 61)
	real.segmentDelay = 120 * time.Millisecond // the slower, but genuinely playable line
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, fake)
	fixture.sites.addSite(t, real)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "real|") {
		t.Errorf("X-RK-Selected = %q, want the line that really serves media", got)
	}
	if got := rec.Header().Get("X-RK-Sample"); got != "measured" {
		t.Errorf("X-RK-Sample = %q, want measured for the TS line", got)
	}
	log := fixture.logs.String()
	if !strings.Contains(log, failClassNotMedia) {
		t.Errorf("log does not classify the image body as %s:\n%s", failClassNotMedia, log)
	}
	if !strings.Contains(log, "jpeg") {
		t.Errorf("log does not say the body looked like a JPEG:\n%s", log)
	}
}

// TestSoleJPEGLineFailsExplicitly is the cold-path half of the rework: a valid
// playlist whose only first segment is proven non-media must fail, not answer 200.
// The failure carries the content class so an operator can see it was an image.
func TestSoleJPEGLineFailsExplicitly(t *testing.T) {
	fake := playbackSite("fake", 62)
	fake.segmentJPEG = true
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, fake)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (a playlist cannot make a JPEG playable): %s",
			rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, failClassNotMedia) {
		t.Errorf("body = %q, want the %s class", body, failClassNotMedia)
	}
	payloads := fixture.sink.payloads(t)
	if len(payloads) != 1 || payloads[0].Class != failClassNotMedia {
		t.Fatalf("play.failed = %+v, want one event with class %s", payloads, failClassNotMedia)
	}
	if !strings.Contains(fixture.logs.String(), "jpeg") {
		t.Errorf("log does not name the JPEG body:\n%s", fixture.logs.String())
	}
}

// TestVerifiedLineBeatsUncertainLines pins the ranking half: with a JPEG line, an
// unknown-container line and a verified TS line, the verified line wins; the unknown
// one stays a legitimate "untried" candidate, and the JPEG is never selected.
func TestVerifiedLineBeatsUncertainLines(t *testing.T) {
	fake := playbackSite("fake", 64)
	fake.segmentJPEG = true
	// The "unknown" site answers with neither media nor an obvious document.
	unknown := playbackSite("unknown", 65)
	unknown.unknownSegment = make([]byte, 8192)
	for i := range unknown.unknownSegment {
		unknown.unknownSegment[i] = byte(0xA5 ^ (i * 7))
	}
	real := playbackSite("real", 66)
	real.segmentDelay = 120 * time.Millisecond
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, fake)
	fixture.sites.addSite(t, unknown)
	fixture.sites.addSite(t, real)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "real|") {
		t.Errorf("X-RK-Selected = %q, want the container-verified line", got)
	}
	if got := rec.Header().Get("X-RK-Sample"); got != "measured" {
		t.Errorf("X-RK-Sample = %q, want measured", got)
	}
	log := fixture.logs.String()
	if !strings.Contains(log, "\"verified\":true") {
		t.Errorf("selection log does not record verified=true:\n%s", log)
	}
	if !strings.Contains(log, failClassNotMedia) {
		t.Errorf("selection log does not report the JPEG line as %s:\n%s", failClassNotMedia, log)
	}
}

// probeServer serves one playlist whose first segment is whatever the test wants.
func probeServer(t *testing.T, playlist, segmentContentType string, segmentBody []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".m3u8"):
			w.Header().Set("Content-Type", mimePlaylist)
			_, _ = w.Write([]byte(playlist))
		default:
			if segmentContentType != "" {
				w.Header().Set("Content-Type", segmentContentType)
			}
			_, _ = w.Write(segmentBody)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestMeasureLineKeepsEncryptedSegmentsMeasured is the compatibility boundary: an
// AES-128 first segment is ciphertext, so no container can be recognized. It keeps
// the network measurement (unchanged behaviour for encrypted sites); the container
// is judged on the decrypted bytes by the segment proxy instead.
func TestMeasureLineKeepsEncryptedSegmentsMeasured(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\",IV=0x08\n" +
		"#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"
	key := []byte("0123456789abcdef")
	// With this IV the encrypted TS starts with the JSON delimiter '['.
	ciphertext := encryptAES128(t, key, []byte{15: 8}, fakeTSBody(4096))
	srv := probeServer(t, playlist, "video/mp2t", ciphertext)

	rules := defaultPlaybackRules()
	server := &Server{Playback: rules, Client: srv.Client()}
	cfg := cms.Config{Key: "s", API: srv.URL + "/", Referer: srv.URL + "/"}
	line := candidateLine{Site: "s", VodID: 1, LineName: "主线", EpisodeName: "第01集",
		URL: srv.URL + "/p.m3u8"}

	metrics := server.probeLine(context.Background(), cfg, line)
	if !metrics.PlaylistOK {
		t.Fatalf("PlaylistOK = false (%s: %s), want the playlist to parse",
			metrics.FailureClass, metrics.FailureDetail)
	}
	if !metrics.Sampled || !metrics.EncryptedSample {
		t.Errorf("Sampled/EncryptedSample = %t/%t, want true/true: an encrypted sample keeps its network measurement",
			metrics.Sampled, metrics.EncryptedSample)
	}
	if metrics.Verified {
		t.Error("encrypted sample was verified before decryption")
	}
}

// TestMeasureLineDoesNotMeasureUnknownBodies is the "media_unverified" rule: bytes
// arrived, but nothing proves they are media, so the line is not reported as
// measured — and it is not a failure either (the line stays playable).
func TestMeasureLineDoesNotMeasureUnknownBodies(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"
	unknown := make([]byte, 8192)
	for i := range unknown {
		unknown[i] = byte(0xA5 ^ (i * 7)) // neither media nor an obvious document
	}
	srv := probeServer(t, playlist, "video/mp2t", unknown)

	rules := defaultPlaybackRules()
	server := &Server{Playback: rules, Client: srv.Client()}
	cfg := cms.Config{Key: "s", API: srv.URL + "/", Referer: srv.URL + "/"}
	line := candidateLine{Site: "s", VodID: 1, LineName: "主线", EpisodeName: "第01集",
		URL: srv.URL + "/p.m3u8"}

	metrics := server.probeLine(context.Background(), cfg, line)
	if !metrics.PlaylistOK {
		t.Fatalf("PlaylistOK = false, want a valid playlist")
	}
	if metrics.Sampled {
		t.Error("Sampled = true for an unrecognized body, want false (never 'measured' without evidence)")
	}
	if metrics.FailureClass != failClassMediaUnverified {
		t.Errorf("FailureClass = %q, want %q", metrics.FailureClass, failClassMediaUnverified)
	}
	if metrics.ThroughputKBps != 0 {
		t.Errorf("ThroughputKBps = %.0f, want 0 for an unverified body", metrics.ThroughputKBps)
	}

	// It is not a failure, so the line still competes as "unproven".
	server.cache = newPlayCache(time.Minute, time.Minute)
	accepted, rejected := server.rankLines([]lineMetrics{metrics})
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v, want none: an unverified sample is not a failure", rejected)
	}
	if len(accepted) != 1 || accepted[0].Availability != availabilityUnproven {
		t.Fatalf("accepted = %+v, want one unproven line", accepted)
	}
}

// TestStableFailureAttributesTheLineInSites is the shape contract the playback
// to-do depends on: a stable /hls?tmdb= failure carries the top-level
// site/vod empty and puts the *line* facts in sites[] — site, class, the
// credential-free endpoint token, the vod id and the line name. Without them a
// consumer can only parse prose, and a queue item it created could never be
// re-checked.
func TestStableFailureAttributesTheLineInSites(t *testing.T) {
	fake := playbackSite("fake", 63)
	fake.segmentJPEG = true // a playlist whose segments are JPEG images
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, fake)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	payloads := fixture.sink.payloads(t)
	if len(payloads) != 1 {
		t.Fatalf("play.failed events = %d, want 1", len(payloads))
	}
	payload := payloads[0]
	if len(payload.Sites) == 0 {
		t.Fatalf("sites[] is empty; a stable failure must name the lines it tried")
	}
	var found bool
	for _, site := range payload.Sites {
		if site.Class != failClassNotMedia {
			continue
		}
		found = true
		if site.VodID <= 0 {
			t.Errorf("sites[] entry %+v has no vod_id", site)
		}
		if strings.TrimSpace(site.Line) == "" {
			t.Errorf("sites[] entry %+v has no line name", site)
		}
		if strings.TrimSpace(site.Endpoint) == "" {
			t.Errorf("sites[] entry %+v has no endpoint token", site)
		}
	}
	if !found {
		t.Fatalf("no %s entry in sites[]: %+v", failClassNotMedia, payload.Sites)
	}
}

// TestStableFailureMarksAmbiguousLineNames is the event-shape half: when a
// vod carries two lines with the same name, the failure payload must say so
// (`line_ambiguous`), because "线路 主线" then names neither the healthy nor the
// broken one and no operator item may be built from it.
func TestStableFailureMarksAmbiguousLineNames(t *testing.T) {
	const vodID = 64
	healthy := []fakeEpisode{{name: "第01集", path: fmt.Sprintf("/cdn/fake/%d/healthy/e.m3u8", vodID)}}
	broken := []fakeEpisode{{name: "第01集", path: fmt.Sprintf("/cdn/fake/%d/broken/e.m3u8", vodID)}}
	site := &fakeSite{
		key: "fake",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder:    []string{"主线", "主线"},
			lines:        map[string][]fakeEpisode{"主线": healthy},
			lineVariants: map[int][]fakeEpisode{1: broken},
		}},
	}
	// Both duplicates serve JPEG: the request fails with two not_media entries, and
	// each must say the name it came from is not an identity.
	site.jpegSegmentPaths = map[string]struct{}{
		fmt.Sprintf("/cdn/fake/%d/healthy/seg.ts", vodID): {},
		fmt.Sprintf("/cdn/fake/%d/broken/seg.ts", vodID):  {},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (both duplicates serve JPEG): %s", rec.Code, rec.Body.String())
	}
	payloads := fixture.sink.payloads(t)
	if len(payloads) == 0 {
		t.Fatalf("no play.failed payload")
	}
	var sawAmbiguous, sawPlain bool
	for _, payload := range payloads[len(payloads)-1].Sites {
		if payload.Class != failClassNotMedia {
			continue
		}
		if payload.LineAmbiguous {
			sawAmbiguous = true
		} else {
			sawPlain = true
		}
	}
	if !sawAmbiguous {
		t.Fatalf("no line_ambiguous entry in sites[]: %+v", payloads[len(payloads)-1].Sites)
	}
	if sawPlain {
		t.Fatalf("a duplicate-name line was reported as uniquely identifiable")
	}
}
