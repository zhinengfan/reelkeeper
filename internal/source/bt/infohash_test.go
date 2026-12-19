package bt

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"net/url"
	"testing"
)

func expectedHash(infoDict string) string {
	sum := sha1.Sum([]byte(infoDict))
	return hex.EncodeToString(sum[:])
}

func TestInfoHashV1SingleFile(t *testing.T) {
	infoDict := "d6:lengthi1024e4:name8:test.mkv12:piece lengthi16384e6:pieces0:e"
	torrent := []byte("d8:announce8:http://x4:info" + infoDict + "e")

	hash, err := InfoHashV1(torrent)
	if err != nil {
		t.Fatalf("InfoHashV1: %v", err)
	}
	if want := expectedHash(infoDict); hash != want {
		t.Fatalf("hash = %s, want %s", hash, want)
	}
}

func TestInfoHashV1MultiFileNestedDict(t *testing.T) {
	infoDict := "d5:filesd5:a.mkvd6:lengthi2048eee4:name4:Show12:piece lengthi16384e6:pieces0:e"
	torrent := []byte("d8:announce8:http://x4:info" + infoDict + "e")

	hash, err := InfoHashV1(torrent)
	if err != nil {
		t.Fatalf("InfoHashV1: %v", err)
	}
	if want := expectedHash(infoDict); hash != want {
		t.Fatalf("hash = %s, want %s", hash, want)
	}

	// A trailing newline (some indexers append one) must not change the hash.
	hashWithNewline, err := InfoHashV1(append(torrent, '\n'))
	if err != nil {
		t.Fatalf("InfoHashV1 with trailing newline: %v", err)
	}
	if hashWithNewline != hash {
		t.Fatalf("trailing newline changed the hash: %s vs %s", hashWithNewline, hash)
	}
}

func TestInfoHashV1Invalid(t *testing.T) {
	cases := map[string]string{
		"empty":            "",
		"not a dictionary": "i1e",
		"no info key":      "d4:name1:ae",
		"unterminated":     "d4:infod4:name1:a",
		"truncated string": "d4:info3:abe",
	}
	for name, torrent := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := InfoHashV1([]byte(torrent)); err == nil {
				t.Fatal("InfoHashV1 accepted invalid input")
			}
		})
	}
}

func TestMagnetInfoHash(t *testing.T) {
	const hexHash = "0123456789abcdef0123456789abcdef01234567"
	magnet := "magnet:?xt=urn:btih:" + hexHash + "&dn=Show"
	hash, err := MagnetInfoHash(magnet)
	if err != nil {
		t.Fatalf("MagnetInfoHash: %v", err)
	}
	if hash != hexHash {
		t.Fatalf("hash = %s, want %s", hash, hexHash)
	}

	// Uppercase hex is normalized.
	if hash, err := MagnetInfoHash("magnet:?xt=urn:btih:" + "0123456789ABCDEF0123456789ABCDEF01234567"); err != nil || hash != hexHash {
		t.Fatalf("uppercase hash = %s, err = %v", hash, err)
	}

	// Base32 magnets still appear in older links; decode them to hex.
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = byte(i)
	}
	base32Hash := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	params := url.Values{}
	params.Set("xt", "urn:btih:"+base32Hash)
	hash, err = MagnetInfoHash("magnet:?" + params.Encode())
	if err != nil {
		t.Fatalf("MagnetInfoHash base32: %v", err)
	}
	if want := hex.EncodeToString(raw); hash != want {
		t.Fatalf("base32 hash = %s, want %s", hash, want)
	}
}

func TestMagnetInfoHashRejectsBadInput(t *testing.T) {
	cases := []string{
		"",
		"http://example.com",
		"magnet:?dn=no-hash",
		"magnet:?xt=urn:sha1:0123456789abcdef0123456789abcdef01234567",
		"magnet:?xt=urn:btih:short",
		"magnet:?xt=urn:btih:zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
	}
	for _, magnet := range cases {
		if _, err := MagnetInfoHash(magnet); err == nil {
			t.Errorf("MagnetInfoHash(%q) succeeded, want error", magnet)
		}
	}
}

func TestInfoHashV1RequiresV1Dictionary(t *testing.T) {
	for _, tc := range []struct {
		name, info string
		v1         bool
	}{
		{"non-dictionary", "1:x", false},
		{"v2 only", "d9:file treed1:ad0:d6:lengthi0eeee12:meta versioni2e4:name1:a12:piece lengthi16384ee", false},
		{"hybrid", "d9:file treed1:ad0:d6:lengthi0eeee6:lengthi0e12:meta versioni2e4:name1:a12:piece lengthi16384e6:pieces0:e", true},
	} {
		hash, err := InfoHashV1([]byte("d4:info" + tc.info + "e"))
		if tc.v1 {
			if err != nil || hash != expectedHash(tc.info) {
				t.Errorf("%s: hash=%q err=%v, want v1 hash of original info bytes", tc.name, hash, err)
			}
		} else if err == nil || hash != "" {
			t.Errorf("%s: hash=%q err=%v, want no v1 hash", tc.name, hash, err)
		}
	}
}
