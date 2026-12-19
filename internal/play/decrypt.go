package play

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
)

// AES128KeySize is the key length HLS AES-128 requires.
const AES128KeySize = 16

// DecryptAES128 decrypts one HLS media segment with AES-128-CBC and strips
// PKCS#7 padding.
//
// A malformed tail is deliberately not an error: real TS segments are padded
// to the AES block size but occasionally carry non-PKCS#7 bytes at the end,
// and ffmpeg tolerates that. When the padding is invalid the decrypted bytes
// are returned unchanged. Similarly, a ciphertext that is not a multiple of the
// block size is truncated to the last complete block instead of panicking.
func DecryptAES128(key, iv, ciphertext []byte) ([]byte, error) {
	if len(key) != AES128KeySize {
		return nil, fmt.Errorf("%w: key is %d bytes, want %d", ErrBadKey, len(key), AES128KeySize)
	}
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("%w: IV is %d bytes, want %d", ErrBadIV, len(iv), aes.BlockSize)
	}
	if len(ciphertext) == 0 {
		return []byte{}, nil
	}

	// cipher.NewCBCDecrypter panics on a partial block; drop the tail instead.
	if rem := len(ciphertext) % aes.BlockSize; rem != 0 {
		ciphertext = ciphertext[:len(ciphertext)-rem]
	}
	if len(ciphertext) == 0 {
		return []byte{}, nil
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create AES-128 cipher: %w", err)
	}

	out := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, ciphertext)
	return unpadPKCS7(out), nil
}

// DefaultIV builds the IV HLS prescribes when EXT-X-KEY has no IV attribute:
// the segment's media sequence number as a left-zero-padded 128-bit big-endian integer.
func DefaultIV(mediaSequence int64) []byte {
	iv := make([]byte, aes.BlockSize)
	binary.BigEndian.PutUint64(iv[8:], uint64(mediaSequence))
	return iv
}

// ParseIVHex decodes an EXT-X-KEY IV. A "0x" prefix is accepted; shorter
// values are left-padded with zero bytes to the 16-byte block size because a
// few CMS packs emit a truncated IV.
func ParseIVHex(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && (s[:2] == "0x" || s[:2] == "0X") {
		s = s[2:]
	}
	if s == "" {
		return nil, fmt.Errorf("%w: empty IV", ErrBadIV)
	}
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("%w: %q has an odd number of hex digits", ErrBadIV, raw)
	}
	iv, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %q: %v", ErrBadIV, raw, err)
	}
	if len(iv) > aes.BlockSize {
		return nil, fmt.Errorf("%w: %q is longer than %d bytes", ErrBadIV, raw, aes.BlockSize)
	}
	if len(iv) < aes.BlockSize {
		padded := make([]byte, aes.BlockSize)
		copy(padded[aes.BlockSize-len(iv):], iv)
		iv = padded
	}
	return iv, nil
}

// hexLower renders IV bytes as canonical lowercase hex without a prefix.
func hexLower(b []byte) string {
	return hex.EncodeToString(b)
}

// unpadPKCS7 strips valid PKCS#7 padding and leaves invalid tails untouched.
func unpadPKCS7(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	n := int(data[len(data)-1])
	if n == 0 || n > aes.BlockSize || n > len(data) {
		return data
	}
	for _, b := range data[len(data)-n:] {
		if int(b) != n {
			return data
		}
	}
	return data[:len(data)-n]
}
