package play

// Judge a segment by its bytes, not by what the CDN claims about it. Field evidence (9ef09dc): a playlist
// answered 200 with 931 segments, every segment announced Content-Type: video/mp2t, and four sampled
// segments were JPEG images — a Content-Type is a claim, not evidence. The judgement is deliberately
// small (a handful of container signatures, no codec probing) and two-level: mediaNotMedia is rejected
// everywhere — it can never be a playable segment, whatever the header says; recognized containers
// (MPEG-TS, fMP4/ISO BMFF, ADTS AAC) are a judgement only — #EXT-X-MAP passes through unchanged, so no
// complete fMP4 playback chain is claimed and the release smoke test signs the MPEG-TS path only;
// mediaUnknown is not counted as measured by sampling (an unknown body must not be reported as proven
// media), while the segment proxy still passes it through: AES-128 ciphertext and containers this build
// does not know must not be broken by a probe.

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"strings"
)

// mediaSniffBytes is how much of a body the judgement may look at. It is enough
// for the TS stride checks (204-byte packets need 409 bytes) and keeps the cost of
// a check at one small read.
const mediaSniffBytes = 1024

// mediaKind is the body-level verdict on one segment.
type mediaKind int

const (
	// mediaUnknown: the body arrived but matches no known container. It may be
	// encrypted, or a container this build does not know.
	mediaUnknown mediaKind = iota
	mediaTransportStream
	mediaISOBox
	mediaElementary
	// mediaNotMedia: the body is an image/document/archive/markup, i.e. never a
	// media segment.
	mediaNotMedia
)

// String renders the verdict for logs and error details.
func (k mediaKind) String() string {
	switch k {
	case mediaTransportStream:
		return "mpeg-ts"
	case mediaISOBox:
		return "iso-bmff"
	case mediaElementary:
		return "elementary-stream"
	case mediaNotMedia:
		return "not-media"
	default:
		return "unknown-container"
	}
}

// sniffSegment classifies the first bytes of one segment body.
func sniffSegment(body []byte) mediaKind {
	if len(body) == 0 {
		return mediaNotMedia
	}
	if len(body) > mediaSniffBytes {
		body = body[:mediaSniffBytes]
	}
	if label := obviousNonMedia(body); label != "" {
		return mediaNotMedia
	}
	switch {
	case isISOBox(body):
		return mediaISOBox
	case isTransportStream(body):
		return mediaTransportStream
	case isElementaryStream(body):
		return mediaElementary
	default:
		return mediaUnknown
	}
}

// obviousNonMedia returns a short label when the body is unmistakably not a media
// segment, and "" otherwise. Only signatures that cannot collide with a real
// container are listed: images, documents, archives, and markup (an error page
// served as video/mp2t is the field case).
func obviousNonMedia(body []byte) string {
	switch {
	case hasPrefix(body, 0xFF, 0xD8, 0xFF):
		return "jpeg"
	case hasPrefix(body, 0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A):
		return "png"
	case hasPrefix(body, 'G', 'I', 'F', '8'):
		return "gif"
	case hasPrefix(body, '%', 'P', 'D', 'F'):
		return "pdf"
	case hasPrefix(body, 'P', 'K', 0x03, 0x04), hasPrefix(body, 'P', 'K', 0x05, 0x06):
		return "zip"
	case len(body) >= 12 && hasPrefix(body, 'R', 'I', 'F', 'F') && string(body[8:12]) == "WEBP":
		return "webp"
	case hasPrefix(body, '#', 'E', 'X', 'T', 'M', '3', 'U'):
		return "playlist"
	}
	// A binary segment can start with the same punctuation as HTML or JSON.
	trimmed := trimSniffPrefix(body)
	if len(trimmed) == 0 {
		return ""
	}
	switch trimmed[0] {
	case '<', '{', '[':
		if !strings.HasPrefix(http.DetectContentType(trimmed), "text/") {
			return ""
		}
		if trimmed[0] == '<' {
			return "markup"
		}
		return "json"
	}
	return ""
}

// trimSniffPrefix drops a UTF-8 BOM and leading whitespace from a sniff window.
func trimSniffPrefix(body []byte) []byte {
	if hasPrefix(body, 0xEF, 0xBB, 0xBF) {
		body = body[3:]
	}
	for len(body) > 0 {
		switch body[0] {
		case ' ', '\t', '\r', '\n':
			body = body[1:]
		default:
			return body
		}
	}
	return body
}

// isTransportStream recognizes MPEG-TS: 188-byte packets (the HLS default), 192
// (BDAV, 4-byte timestamp in front) or 204 (with FEC). A body shorter than one
// packet can only be trusted on its sync byte.
func isTransportStream(body []byte) bool {
	const bdavNextSync = 4 + 192
	if len(body) > bdavNextSync && body[4] == 0x47 && body[bdavNextSync] == 0x47 {
		return true
	}
	if body[0] != 0x47 {
		return false
	}
	for _, stride := range []int{188, 192, 204} {
		if len(body) > stride && body[stride] == 0x47 {
			return true
		}
	}
	return len(body) <= 188
}

// isoBoxTypes are the ISO BMFF box types an HLS segment can start with: an init
// segment (ftyp/moov) or a media segment (styp/moof/sidx/prft/emsg/mdat/free).
var isoBoxTypes = []string{"ftyp", "styp", "moof", "moov", "sidx", "mdat", "free", "emsg", "prft", "mfra"}

// isISOBox recognizes fMP4: a 4-byte big-endian size followed by a box type.
func isISOBox(body []byte) bool {
	if len(body) < 8 {
		return false
	}
	// A size of 0 means "to end of file", 1 means a 64-bit size follows.
	size := binary.BigEndian.Uint32(body[:4])
	if size != 0 && size != 1 && size < 8 {
		return false
	}
	boxType := string(body[4:8])
	for _, known := range isoBoxTypes {
		if boxType == known {
			return true
		}
	}
	return false
}

// isElementaryStream recognizes the elementary/audio payloads HLS sites also
// serve: ADTS AAC / MPEG audio frames, AC-3, ID3-tagged frames, Ogg and FLAC, plus
// raw H.264/H.265 Annex B.
func isElementaryStream(body []byte) bool {
	if len(body) < 4 {
		return false
	}
	switch {
	case hasPrefix(body, 'I', 'D', '3'), // ID3v2 tag in front of AAC/MP3
		hasPrefix(body, 0x0B, 0x77), // AC-3 sync
		hasPrefix(body, 'O', 'g', 'g', 'S'),
		hasPrefix(body, 'f', 'L', 'a', 'C'),
		hasPrefix(body, 0x00, 0x00, 0x00, 0x01), // Annex B start code
		hasPrefix(body, 0x00, 0x00, 0x01):
		return true
	case body[0] == 0xFF && body[1]&0xF6 == 0xF0: // ADTS AAC / MPEG audio sync
		return true
	}
	return false
}

// hasPrefix reports whether body starts with the given bytes.
func hasPrefix(body []byte, want ...byte) bool {
	if len(body) < len(want) {
		return false
	}
	for i, b := range want {
		if body[i] != b {
			return false
		}
	}
	return true
}

// describeNonMedia renders the failure detail for a rejected body: the verdict plus
// a short hex prefix, which is enough to recognize an image/document without
// keeping or logging the body itself. contentType may be empty when the caller does
// not have one (the segment proxy only keeps the body).
func describeNonMedia(body []byte, contentType string) string {
	total := len(body)
	window := body
	if len(window) > 16 {
		window = window[:16]
	}
	label := "not-media"
	if sniffed := obviousNonMedia(window); sniffed != "" {
		label = sniffed
	}
	parts := []string{fmt.Sprintf("body looks like %s", label)}
	if contentType != "" {
		parts = append(parts, fmt.Sprintf("Content-Type %q", contentType))
	}
	parts = append(parts, fmt.Sprintf("%d bytes, prefix % x", total, window))
	return strings.Join(parts, ", ")
}
