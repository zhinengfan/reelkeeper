package play

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

// mustParse parses raw against base, failing the test on error.
func mustParse(t *testing.T, raw, base string) *Playlist {
	t.Helper()
	var u *url.URL
	if base != "" {
		parsed, err := url.Parse(base)
		if err != nil {
			t.Fatalf("parse base %q: %v", base, err)
		}
		u = parsed
	}
	p, err := Parse(raw, u)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return p
}

// segmentLines returns the rewritten non-tag lines.
func segmentLines(rewritten string) []string {
	var out []string
	for _, line := range strings.Split(rewritten, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// queryOf returns the query parameters of one rewritten URI line.
func queryOf(t *testing.T, line string) url.Values {
	t.Helper()
	u, err := url.Parse(line)
	if err != nil {
		t.Fatalf("parse rewritten line %q: %v", line, err)
	}
	return u.Query()
}

// TestParseAbsolutizesRelativeSegments: a relative
// segment URI must be resolved against the playlist URL.
func TestParseAbsolutizesRelativeSegments(t *testing.T) {
	const raw = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:5
#EXTINF:9.0,
seg0.ts
#EXTINF:9.0,
../other/seg1.ts
#EXT-X-ENDLIST
`
	p := mustParse(t, raw, "https://cdn.example.test/play/hash/index.m3u8")
	if p.IsMaster {
		t.Fatal("IsMaster = true, want media playlist")
	}
	if len(p.Segments) != 2 {
		t.Fatalf("segments = %d, want 2", len(p.Segments))
	}
	if got, want := p.Segments[0].URI, "https://cdn.example.test/play/hash/seg0.ts"; got != want {
		t.Errorf("segment[0].URI = %q, want %q", got, want)
	}
	if got, want := p.Segments[1].URI, "https://cdn.example.test/play/other/seg1.ts"; got != want {
		t.Errorf("segment[1].URI = %q, want %q", got, want)
	}
	if got, want := p.Segments[0].Seq, 5; got != want {
		t.Errorf("segment[0].Seq = %d, want %d", got, want)
	}
	if got, want := p.Segments[1].Seq, 6; got != want {
		t.Errorf("segment[1].Seq = %d, want %d", got, want)
	}
	if p.Segments[0].Key != nil {
		t.Errorf("segment[0].Key = %+v, want nil for a plaintext playlist", p.Segments[0].Key)
	}
}

// TestParseAbsolutizesRelativeKeyURI: the common
// URI="enc.key" form must become an absolute key URL.
func TestParseAbsolutizesRelativeKeyURI(t *testing.T) {
	const raw = `#EXTM3U
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-KEY:METHOD=AES-128,URI="enc.key",IV=0x000102030405060708090a0b0c0d0e0f
#EXTINF:2.0,
seg.ts
#EXT-X-ENDLIST
`
	p := mustParse(t, raw, "https://vv.example.test/play/abc/index.m3u8")
	if p.Key == nil {
		t.Fatal("Key = nil, want parsed EXT-X-KEY")
	}
	if got, want := p.Key.URI, "https://vv.example.test/play/abc/enc.key"; got != want {
		t.Errorf("Key.URI = %q, want %q", got, want)
	}
	if got, want := p.Key.IV, "000102030405060708090a0b0c0d0e0f"; got != want {
		t.Errorf("Key.IV = %q, want canonical hex %q", got, want)
	}
	if !p.Key.Encrypted() {
		t.Error("Key.Encrypted() = false, want true")
	}
	if p.Segments[0].Key != p.Key {
		t.Error("segment key is not the key declared before it")
	}

	rewritten := p.RewriteSegments("http://proxy.test", "demoalpha", "", "")
	lines := segmentLines(rewritten)
	if len(lines) != 1 {
		t.Fatalf("rewritten segment lines = %d, want 1", len(lines))
	}
	q := queryOf(t, lines[0])
	if got, want := q.Get("k"), "https://vv.example.test/play/abc/enc.key"; got != want {
		t.Errorf("k = %q, want absolute key URL %q", got, want)
	}
	if got, want := q.Get("iv"), "000102030405060708090a0b0c0d0e0f"; got != want {
		t.Errorf("iv = %q, want %q", got, want)
	}
}

// TestParseMasterVariants (parse side): a master
// playlist exposes absolute variant URLs.
func TestParseMasterVariants(t *testing.T) {
	const raw = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720
v0/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1920x1080
https://other.example.test/v1/index.m3u8
`
	p := mustParse(t, raw, "https://cdn.example.test/master.m3u8")
	if !p.IsMaster {
		t.Fatal("IsMaster = false, want true")
	}
	want := []string{
		"https://cdn.example.test/v0/index.m3u8",
		"https://other.example.test/v1/index.m3u8",
	}
	if len(p.Variants) != len(want) {
		t.Fatalf("variants = %v, want %v", p.Variants, want)
	}
	for i := range want {
		if p.Variants[i] != want[i] {
			t.Errorf("variant[%d] = %q, want %q", i, p.Variants[i], want[i])
		}
	}
	if len(p.Segments) != 0 {
		t.Errorf("segments = %d, want 0 for a master playlist", len(p.Segments))
	}

}

// TestRewriteDropsKeyLines: the player must not see
// EXT-X-KEY after rewriting.
func TestRewriteDropsKeyLines(t *testing.T) {
	const raw = `#EXTM3U
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-SESSION-KEY:METHOD=AES-128,URI="https://cdn.example.test/session.key"
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/k.key",IV=0x00
#EXTINF:10.0,
https://cdn.example.test/0.ts
#EXT-X-ENDLIST
`
	p := mustParse(t, raw, "https://cdn.example.test/index.m3u8")
	rewritten := p.RewriteSegments("http://proxy.test", "site1", "", "")
	if strings.Contains(rewritten, "#EXT-X-KEY") {
		t.Fatalf("rewritten playlist still contains EXT-X-KEY:\n%s", rewritten)
	}
	if strings.Contains(rewritten, "#EXT-X-SESSION-KEY") {
		t.Fatalf("rewritten playlist still contains EXT-X-SESSION-KEY:\n%s", rewritten)
	}
	for _, tag := range []string{"#EXTM3U", "#EXT-X-TARGETDURATION:10", "#EXTINF:10.0,", "#EXT-X-ENDLIST"} {
		if !strings.Contains(rewritten, tag) {
			t.Errorf("rewritten playlist lost %q:\n%s", tag, rewritten)
		}
	}
}

// TestRewriteSegmentPointsToSegTs: every segment line
// must use "/seg.ts?" (with the .ts extension ffmpeg whitelists).
func TestRewriteSegmentPointsToSegTs(t *testing.T) {
	const raw = `#EXTM3U
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:3
#EXTINF:10.0,
a.ts
#EXTINF:10.0,
b.ts?token=abc
#EXT-X-ENDLIST
`
	p := mustParse(t, raw, "https://cdn.example.test/dir/index.m3u8")
	rewritten := p.RewriteSegments("http://proxy.test:7570", "demoalpha", "", "")
	lines := segmentLines(rewritten)
	if len(lines) != 2 {
		t.Fatalf("segment lines = %v, want 2", lines)
	}
	for i, line := range lines {
		if !strings.Contains(line, "/seg.ts?") {
			t.Errorf("segment[%d] = %q, want it to contain /seg.ts?", i, line)
		}
		if !strings.HasPrefix(line, "http://proxy.test:7570/seg.ts?") {
			t.Errorf("segment[%d] = %q, want the proxy's absolute URL", i, line)
		}
		if !strings.Contains(line, ".ts") {
			t.Errorf("segment[%d] = %q, want a .ts segment URL", i, line)
		}
	}
	q0 := queryOf(t, lines[0])
	if got, want := q0.Get("u"), "https://cdn.example.test/dir/a.ts"; got != want {
		t.Errorf("segment[0] u = %q, want %q", got, want)
	}
	if got, want := q0.Get("ms"), "3"; got != want {
		t.Errorf("segment[0] ms = %q, want %q", got, want)
	}
	if got, want := q0.Get("site"), "demoalpha"; got != want {
		t.Errorf("segment[0] site = %q, want %q", got, want)
	}
	q1 := queryOf(t, lines[1])
	if got, want := q1.Get("u"), "https://cdn.example.test/dir/b.ts?token=abc"; got != want {
		t.Errorf("segment[1] u = %q, want %q", got, want)
	}
	if got, want := q1.Get("ms"), "4"; got != want {
		t.Errorf("segment[1] ms = %q, want %q", got, want)
	}
}

// TestParsePerSegmentKeys covers the "key may change mid-playlist" rule:
// each segment keeps the key that was in effect for it, and METHOD=NONE
// produces plaintext segments.
func TestParsePerSegmentKeys(t *testing.T) {
	const raw = `#EXTM3U
#EXT-X-MEDIA-SEQUENCE:9
#EXT-X-KEY:METHOD=AES-128,URI="k1.key"
#EXTINF:2.0,
s0.ts
#EXT-X-KEY:METHOD=AES-128,URI="https://other.example.test/k2.key",IV=0xAA
#EXTINF:2.0,
s1.ts
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.0,
s2.ts
#EXT-X-ENDLIST
`
	p := mustParse(t, raw, "https://cdn.example.test/dir/index.m3u8")
	if len(p.Segments) != 3 {
		t.Fatalf("segments = %d, want 3", len(p.Segments))
	}
	if got, want := p.Segments[0].Key.URI, "https://cdn.example.test/dir/k1.key"; got != want {
		t.Errorf("segment[0].Key.URI = %q, want %q", got, want)
	}
	if got, want := p.Segments[1].Key.URI, "https://other.example.test/k2.key"; got != want {
		t.Errorf("segment[1].Key.URI = %q, want %q", got, want)
	}
	if got, want := p.Segments[1].Key.IV, "000000000000000000000000000000aa"; got != want {
		t.Errorf("segment[1].Key.IV = %q, want %q (0xAA left-padded)", got, want)
	}
	if p.Segments[2].Key.Encrypted() {
		t.Error("segment under METHOD=NONE reports Encrypted() = true")
	}

	rewritten := p.RewriteSegments("http://proxy.test", "s", "", "")
	lines := segmentLines(rewritten)
	if len(lines) != 3 {
		t.Fatalf("rewritten segments = %d, want 3", len(lines))
	}
	q0, q1, q2 := queryOf(t, lines[0]), queryOf(t, lines[1]), queryOf(t, lines[2])
	if q0.Get("k") == q1.Get("k") {
		t.Errorf("k did not change between segments: %q", q0.Get("k"))
	}
	if q2.Get("k") != "" {
		t.Errorf("METHOD=NONE segment k = %q, want empty", q2.Get("k"))
	}
	if got, want := q0.Get("ms"), "9"; got != want {
		t.Errorf("segment[0] ms = %q, want %q", got, want)
	}
	if got, want := q2.Get("ms"), "11"; got != want {
		t.Errorf("segment[2] ms = %q, want %q", got, want)
	}
}

// TestParseAttributeQuotedComma makes sure a comma inside a quoted URI does
// not split the attribute list.
func TestParseAttributeQuotedComma(t *testing.T) {
	const raw = `#EXTM3U
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key?a=1,b=2",IV=0x01
#EXTINF:1.0,
s.ts
#EXT-X-ENDLIST
`
	p := mustParse(t, raw, "https://cdn.example.test/x.m3u8")
	if got, want := p.Key.URI, "https://cdn.example.test/key?a=1,b=2"; got != want {
		t.Errorf("Key.URI = %q, want %q", got, want)
	}
}

// TestParseCRLFAndBOM accepts Windows line endings and a UTF-8 BOM.
func TestParseCRLFAndBOM(t *testing.T) {
	raw := "\ufeff#EXTM3U\r\n#EXT-X-TARGETDURATION:10\r\n#EXTINF:9,\r\nseg.ts\r\n#EXT-X-ENDLIST\r\n"
	p := mustParse(t, raw, "https://cdn.example.test/a/index.m3u8")
	if len(p.Segments) != 1 {
		t.Fatalf("segments = %d, want 1", len(p.Segments))
	}
	if got, want := p.Segments[0].URI, "https://cdn.example.test/a/seg.ts"; got != want {
		t.Errorf("segment URI = %q, want %q", got, want)
	}
	if _, err := Parse(p.RewriteSegments("http://proxy.test", "site", "", ""), nil); err != nil {
		t.Errorf("rewritten playlist cannot be parsed: %v", err)
	}
	if strings.Contains(p.Raw, "\r") {
		t.Error("Raw still contains carriage returns")
	}
}

// TestParseRejectsBadPlaylists keeps malformed bodies from being served as an
// empty-but-200 playlist.
func TestParseRejectsBadPlaylists(t *testing.T) {
	cases := map[string]string{
		"empty":             "",
		"not a playlist":    "hello\nworld\n",
		"missing header":    "#EXT-X-TARGETDURATION:10\nseg.ts\n",
		"unsupported crypt": "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"k\"\n#EXTINF:1,\ns.ts\n",
		"missing key URI":   "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128\n#EXTINF:1,\ns.ts\n",
		"bad IV":            "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\",IV=0xZZ\n#EXTINF:1,\ns.ts\n",
		"bad media seq":     "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:-1\n#EXTINF:1,\ns.ts\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(raw, nil); !errors.Is(err, ErrBadPlaylist) {
				t.Fatalf("Parse error = %v, want ErrBadPlaylist", err)
			}
		})
	}
}

// TestRewriteTrimsTrailingSlash prevents "//seg.ts" when selfBase ends in "/".
func TestRewriteTrimsTrailingSlash(t *testing.T) {
	p := mustParse(t, "#EXTM3U\n#EXTINF:1,\ns.ts\n", "https://cdn.example.test/x.m3u8")
	line := segmentLines(p.RewriteSegments("http://proxy.test/", "s", "", ""))[0]
	if !strings.HasPrefix(line, "http://proxy.test/seg.ts?") {
		t.Fatalf("line = %q, want a single slash before /seg.ts", line)
	}
}

// TestRewriteLineCarriesTheEndpointID pins that every rewritten URL of a line
// fetched from a mirror names that endpoint by its credential-free id (e=), so
// the follow-up /seg.ts and /hls?u= requests resolve the mirror's Referer. The
// API base (which can carry an API key) must never appear in a client-visible
// URL (v9.7 CMS 端点镜像).
func TestRewriteLineCarriesTheEndpointID(t *testing.T) {
	const endpointID = "1a2b3c4d"

	media := mustParse(t, "#EXTM3U\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n",
		"https://cdn.example.test/x.m3u8")
	segment := segmentLines(media.RewriteSegments("http://proxy.test", "site", "", endpointID))[0]
	if got := queryOf(t, segment).Get("e"); got != endpointID {
		t.Errorf("segment e = %q, want %q", got, endpointID)
	}

}
