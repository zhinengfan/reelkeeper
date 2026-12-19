package main

// Fake CDN payloads for the cmd/rk tests.
//
// internal/play judges a segment by its bytes (internal/play/media.go): a playlist
// that answers 200 while its segments are JSON, HTML or an arbitrary blob is a
// proven non-media line, and the write-time aggregate check refuses it.
// A fake CMS therefore has to answer segment requests with something a player could
// plausibly receive — a minimal MPEG-TS packet stream — instead of letting them fall
// through to the search/document branch.

import (
	"net/http"
	"strings"
)

// fakeTSSegment is a minimal MPEG-TS payload: 8 packets of 188 bytes, each starting
// with the 0x47 sync byte, which is what internal/play's container judgement looks
// for.
func fakeTSSegment() []byte {
	out := make([]byte, 0, 188*8)
	for i := 0; i < 8; i++ {
		packet := make([]byte, 188)
		packet[0] = 0x47           // sync
		packet[1] = 0x1F           // payload unit start
		packet[2] = byte(i)        // payload byte
		packet[3] = byte(0xFF - i) // payload byte
		out = append(out, packet...)
	}
	return out
}

// isSegmentRequest reports whether the fake CMS is being asked for a media segment
// (`.../seg.ts`) rather than a playlist, a search, or a detail lookup.
func isSegmentRequest(path string) bool {
	return strings.HasSuffix(path, ".ts")
}

// writeFakeTSSegment answers one segment request with a plausible TS body.
func writeFakeTSSegment(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "video/mp2t")
	_, _ = w.Write(fakeTSSegment())
}
