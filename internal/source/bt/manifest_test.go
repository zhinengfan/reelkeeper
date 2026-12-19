package bt

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const testPieces = "12:piece lengthi16e6:pieces20:01234567890123456789"

func encodedString(s string) string { return fmt.Sprintf("%d:%s", len(s), s) }

func manifestTorrent(fields string) []byte {
	return []byte("d4:infod" + fields + testPieces + "ee")
}

func manifestEntry(size int, path ...string) string {
	s := fmt.Sprintf("d6:lengthi%de4:pathl", size)
	for _, part := range path {
		s += encodedString(part)
	}
	return s + "ee"
}

func TestTorrentManifest(t *testing.T) {
	entries := manifestEntry(7, "Season 01", "第1集.mkv") + manifestEntry(9, "02.mp4")
	for _, tc := range []struct {
		data []byte
		want []ManifestFile
	}{
		{manifestTorrent("6:lengthi9e4:name5:a.mkv"), []ManifestFile{{"a.mkv", 9}}},
		{manifestTorrent("5:filesl" + entries + "e4:name4:Show"), []ManifestFile{
			{"Show/Season 01/第1集.mkv", 7}, {"Show/02.mp4", 9},
		}},
	} {
		got, err := TorrentManifest(tc.data)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("manifest = %v, %v, want %v", got, err, tc.want)
		}
	}
}

func TestTorrentManifestRejectsAmbiguousInput(t *testing.T) {
	const single = "6:lengthi9e4:name5:a.mkv"
	one := manifestEntry(2, "a.mkv")
	if _, err := TorrentManifest([]byte("d4:infod" + single + testPieces + "e12:piece layersdee")); err == nil {
		t.Error("accepted v2 piece layers")
	}
	for reason, fields := range map[string]string{
		"missing name":        "6:lengthi1e",
		"missing length":      "4:name1:a",
		"zero length":         "6:lengthi0e4:name1:a",
		"negative length":     "6:lengthi-1e4:name1:a",
		"length string":       "6:length1:14:name1:a",
		"total overflow":      "5:filesl" + manifestEntry(1, "a") + "d6:lengthi9223372036854775807e4:pathl1:beee4:name1:a",
		"empty list":          "5:filesle4:name1:a",
		"files and length":    "5:filesl" + one + "e" + single,
		"files dictionary":    "5:filesde4:name1:a",
		"empty path":          "5:filesl" + manifestEntry(1) + "e4:name1:a",
		"repeated path":       "5:filesl" + one + one + "e4:name1:a",
		"path also directory": "5:filesl" + one + manifestEntry(1, "a.mkv", "x") + "e4:name1:a",
		"symlink":             "5:filesld4:attr1:l6:lengthi2e4:pathl1:aeee4:name1:a",
		"padding":             "5:filesld4:attr1:p6:lengthi2e4:pathl1:aeee4:name1:a",
		"conflicting root":    single + "10:name.utf-81:b",
		"conflicting path":    "5:filesld6:lengthi2e4:pathl1:ae10:path.utf-8l1:beee4:name1:a",
		"hybrid":              "9:file treede6:lengthi9e12:meta versioni2e4:name1:a",
		"meta version":        "6:lengthi9e12:meta versioni2e4:name1:a",
		"incomplete pieces":   "6:lengthi17e4:name1:a",
	} {
		t.Run(reason, func(t *testing.T) {
			if files, err := TorrentManifest(manifestTorrent(fields)); err == nil || files != nil {
				t.Fatalf("unsafe manifest = %v, %v", files, err)
			}
		})
	}
	for _, part := range []string{"", ".", "..", "/root", "a/../b", "a/b", "a\\b", "C:", "C:x", "a\x00b", "x\u202ey", "\xff", "x\n", strings.Repeat("x", 256)} {
		for _, fields := range []string{"6:lengthi1e4:name" + encodedString(part), "5:filesl" + manifestEntry(1, part) + "e4:name1:a"} {
			if _, err := TorrentManifest(manifestTorrent(fields)); err == nil {
				t.Errorf("accepted path component %q", part)
			}
		}
	}
	for _, pieces := range []string{"", "6:pieces0:", "12:piece lengthi0e6:pieces0:", "12:piece lengthi1e6:pieces1:x"} {
		if _, err := TorrentManifest([]byte("d4:infod" + single + pieces + "ee")); err == nil {
			t.Errorf("accepted pieces %q", pieces)
		}
	}
}

func TestTorrentBencodeBounds(t *testing.T) {
	data := string(manifestTorrent("6:lengthi1e4:name1:a"))
	for end := 0; end < len(data); end++ {
		if _, err := TorrentManifest([]byte(data[:end])); err == nil {
			t.Fatalf("accepted a truncated torrent of %d bytes", end)
		}
	}
	for reason, malformed := range map[string]string{
		"duplicate info":                data[:len(data)-1] + data[1:],
		"duplicate field":               strings.Replace(data, "4:name", "4:name1:b4:name", 1),
		"trailing data":                 data + "d4:infoi1ee",
		"deep":                          "d1:a" + strings.Repeat("l", 5000) + strings.Repeat("e", 5000) + data[1:],
		"oversized":                     "d1:a" + encodedString(strings.Repeat("x", 16<<20)) + data[1:],
		"string length overflow":        strings.Replace(data, "1:a", "18446744073709551617:a", 1),
		"integer overflow":              strings.Replace(data, "i1e", "i9223372036854775808e", 1),
		"integer syntax":                strings.Replace(data, "i1e", "i-1-1e", 1),
		"empty integer":                 strings.Replace(data, "i1e", "ie", 1),
		"negative zero":                 strings.Replace(data, "i1e", "i-0e", 1),
		"leading zero":                  strings.Replace(data, "i1e", "i01e", 1),
		"leading zero in string length": strings.Replace(data, "1:a", "01:a", 1),
	} {
		t.Run(reason, func(t *testing.T) {
			if _, err := TorrentManifest([]byte(malformed)); err == nil {
				t.Error("manifest accepted malformed bencode")
			}
			if _, err := InfoHashV1([]byte(malformed)); err == nil {
				t.Error("hash accepted malformed bencode")
			}
		})
	}
}

func TestManifestFileBounds(t *testing.T) {
	var entries strings.Builder
	for i := 0; i <= 10000; i++ {
		entries.WriteString(manifestEntry(1, fmt.Sprintf("%d.mkv", i)))
	}
	data := "d4:infod5:filesl" + entries.String() + "e4:name1:a12:piece lengthi16384e6:pieces20:01234567890123456789ee"
	if _, err := TorrentManifest([]byte(data)); err == nil {
		t.Fatal("accepted too many files")
	}
}
