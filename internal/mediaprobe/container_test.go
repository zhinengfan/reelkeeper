package mediaprobe

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTempFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return path
}

func TestCheckContainerExtentMatroska(t *testing.T) {
	// EBML header (id + 1-byte size + 1-byte body) followed by a Segment
	// element with a 1-byte size vint and a small payload.
	// 1-byte size vints: 0x80|value. craft(0x88, 8) declares an 8-byte
	// Segment body and supplies exactly 8 bytes.
	craft := func(segmentSize byte, payload int) []byte {
		body := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x81, 0x01, 0x18, 0x53, 0x80, 0x67, segmentSize}
		for i := 0; i < payload; i++ {
			body = append(body, 0x00)
		}
		return body
	}

	cases := []struct {
		name        string
		segmentSize byte
		payload     int
		wantClass   ErrorClass // "" means no error
	}{
		{"declared size exceeds file", 0xFE, 8, ClassTruncated}, // 126 declared, 8 remain
		{"declared size fits", 0x88, 8, ""},                     // 8 declared, 8 remain
		{"unknown size is not judged", 0xFF, 8, ""},             // all-ones = streaming, no verdict
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempFile(t, "crafted.mkv", craft(tc.segmentSize, tc.payload))
			err := checkContainerExtent(path, int64(len(craft(tc.segmentSize, tc.payload))))
			if tc.wantClass == "" {
				if err != nil {
					t.Fatalf("checkContainerExtent returned error: %v", err)
				}
				return
			}
			assertClass(t, err, tc.wantClass)
			if got := ClassOf(err); got == ClassTruncated {
				if e, ok := err.(*Error); ok && e.Stage != stageContainer {
					t.Fatalf("Stage = %q, want %q", e.Stage, stageContainer)
				}
			}
		})
	}
}

func TestCheckContainerExtentMatroskaSegmentHeaderBeyondEOF(t *testing.T) {
	// The Segment size vint (0x7F is a 2-byte vint) consumes the last byte,
	// and declares 0x3F00 bytes with nothing left.
	body := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x81, 0x01, 0x18, 0x53, 0x80, 0x67, 0x7F, 0x00}
	path := writeTempFile(t, "crafted.mkv", body)
	err := checkContainerExtent(path, int64(len(body)))
	assertClass(t, err, ClassTruncated)
}

func TestCheckContainerExtentUnknownFormatIsSilent(t *testing.T) {
	cases := []struct {
		name    string
		content []byte
	}{
		{"random bytes", []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C}},
		{"ebml magic only", []byte{0x1A, 0x45, 0xDF, 0xA3}},
		{"ftyp magic only", []byte{0x00, 0x00, 0x00, 0x00, 'f', 't', 'y', 'p'}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempFile(t, "candidate.bin", tc.content)
			if err := checkContainerExtent(path, int64(len(tc.content))); err != nil {
				t.Fatalf("checkContainerExtent returned error: %v", err)
			}
		})
	}
}

func TestCheckContainerExtentISOBMFF(t *testing.T) {
	cases := []struct {
		name      string
		content   []byte
		wantClass ErrorClass
	}{
		{
			name: "box extends past EOF",
			// ftyp box (16 bytes) then a moov box declaring 4096 bytes with
			// nothing left.
			content: append(
				[]byte{0x00, 0x00, 0x00, 0x10, 'f', 't', 'y', 'p', 0x00, 0x00, 0x00, 0x00, 'i', 's', 'o', 'm'},
				[]byte{0x00, 0x00, 0x10, 0x00, 'm', 'o', 'o', 'v'}...),
			wantClass: ClassTruncated,
		},
		{
			name: "zero size means extends to EOF",
			content: append(
				[]byte{0x00, 0x00, 0x00, 0x10, 'f', 't', 'y', 'p', 0x00, 0x00, 0x00, 0x00, 'i', 's', 'o', 'm'},
				[]byte{0x00, 0x00, 0x00, 0x00, 'm', 'o', 'o', 'v', 0x00, 0x00, 0x00, 0x00}...),
			wantClass: "",
		},
		{
			name: "64-bit size past EOF",
			content: []byte{
				0x00, 0x00, 0x00, 0x01, 'f', 't', 'y', 'p',
				0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00,
			},
			wantClass: ClassTruncated,
		},
		{
			name: "exact fit",
			content: []byte{
				0x00, 0x00, 0x00, 0x10, 'f', 't', 'y', 'p',
				0x00, 0x00, 0x00, 0x00, 'i', 's', 'o', 'm',
			},
			wantClass: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempFile(t, "crafted.mp4", tc.content)
			err := checkContainerExtent(path, int64(len(tc.content)))
			if tc.wantClass == "" {
				if err != nil {
					t.Fatalf("checkContainerExtent returned error: %v", err)
				}
				return
			}
			assertClass(t, err, tc.wantClass)
		})
	}
}

func TestReadEBMLVint(t *testing.T) {
	cases := []struct {
		name       string
		data       []byte
		keepMarker bool
		value      uint64
		length     int
		unknown    bool
		wantErr    bool
	}{
		{"one byte size", []byte{0x81}, false, 1, 1, false, false},
		{"one byte max known", []byte{0xFE}, false, 0x7E, 1, false, false},
		{"one byte unknown", []byte{0xFF}, false, 0x7F, 1, true, false},
		{"two byte size", []byte{0x40, 0xFF}, false, 0xFF, 2, false, false},
		{"two byte unknown", []byte{0x7F, 0xFF}, false, 0x3FFF, 2, true, false},
		{"id keeps marker", []byte{0x1A, 0x45, 0xDF, 0xA3}, true, 0x1A45DFA3, 4, false, false},
		{"id strips marker", []byte{0x1A, 0x45, 0xDF, 0xA3}, false, 0x0A45DFA3, 4, false, false},
		{"empty input", nil, false, 0, 0, false, true},
		{"zero first byte", []byte{0x00}, false, 0, 0, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			value, length, unknown, err := readEBMLVint(tc.data, tc.keepMarker)
			if tc.wantErr {
				if err == nil {
					t.Fatal("readEBMLVint returned nil error")
				}
				return
			}
			if err != nil {
				t.Fatalf("readEBMLVint returned error: %v", err)
			}
			if value != tc.value || length != tc.length || unknown != tc.unknown {
				t.Fatalf("got value=%d length=%d unknown=%v, want value=%d length=%d unknown=%v",
					value, length, unknown, tc.value, tc.length, tc.unknown)
			}
		})
	}
}
