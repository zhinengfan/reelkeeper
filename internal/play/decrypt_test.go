package play

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"testing"
)

var (
	testKey = []byte("0123456789abcdef")
	testIV  = []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
)

// encryptAES128 encrypts plaintext with AES-128-CBC and PKCS#7 padding.
func encryptAES128(t *testing.T, key, iv, plaintext []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	padding := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := make([]byte, 0, len(plaintext)+padding)
	padded = append(padded, plaintext...)
	padded = append(padded, bytes.Repeat([]byte{byte(padding)}, padding)...)

	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

// makeTS returns n MPEG-TS-like packets, each starting with the 0x47 sync byte.
func makeTS(packets int) []byte {
	out := make([]byte, 0, packets*188)
	for i := 0; i < packets; i++ {
		packet := make([]byte, 188)
		packet[0] = 0x47
		for j := 1; j < len(packet); j++ {
			packet[j] = byte((i*188 + j) % 251)
		}
		out = append(out, packet...)
	}
	return out
}

// TestDecryptAES128RoundTrip.
func TestDecryptAES128RoundTrip(t *testing.T) {
	plaintext := makeTS(3) // 564 bytes -> padded to 576
	ciphertext := encryptAES128(t, testKey, testIV, plaintext)

	got, err := DecryptAES128(testKey, testIV, ciphertext)
	if err != nil {
		t.Fatalf("DecryptAES128: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("decrypted %d bytes, want the original %d bytes", len(got), len(plaintext))
	}
	if len(got)%188 != 0 {
		t.Errorf("decrypted length %d is not a multiple of 188", len(got))
	}
}

// TestDecryptAES128SequenceIV: when EXT-X-KEY has no IV,
// the media sequence number as a 128-bit big-endian integer is the IV.
func TestDecryptAES128SequenceIV(t *testing.T) {
	const seq = 42
	wantIV := []byte{15: seq}
	if got := DefaultIV(seq); !bytes.Equal(got, wantIV) {
		t.Fatalf("DefaultIV(%d) = %x, want %x", seq, got, wantIV)
	}

	plaintext := makeTS(1)
	ciphertext := encryptAES128(t, testKey, wantIV, plaintext)

	got, err := DecryptAES128(testKey, DefaultIV(seq), ciphertext)
	if err != nil {
		t.Fatalf("DecryptAES128: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatal("decryption with the media-sequence IV did not round-trip")
	}

	// A wrong sequence must not accidentally decrypt to the same plaintext.
	wrong, err := DecryptAES128(testKey, DefaultIV(seq+1), ciphertext)
	if err != nil {
		t.Fatalf("DecryptAES128 with wrong IV: %v", err)
	}
	if bytes.Equal(wrong, plaintext) {
		t.Fatal("decryption with the wrong media-sequence IV still matched")
	}
}

func TestDefaultIVLayout(t *testing.T) {
	cases := []struct {
		seq  int64
		want string
	}{
		{0, "00000000000000000000000000000000"},
		{1, "00000000000000000000000000000001"},
		{0x0102030405, "00000000000000000000000102030405"},
	}
	for _, c := range cases {
		if got := hexLower(DefaultIV(c.seq)); got != c.want {
			t.Errorf("DefaultIV(%d) = %s, want %s", c.seq, got, c.want)
		}
	}
}

// TestDecryptAES128InvalidPaddingIsNotAnError: TS
// segments often end with non-PKCS#7 bytes; return the decrypted bytes
// instead of failing.
func TestDecryptAES128InvalidPaddingIsNotAnError(t *testing.T) {
	block, err := aes.NewCipher(testKey)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}

	cases := map[string][]byte{
		"zero padding byte":  append(bytes.Repeat([]byte{0x11}, 15), 0x00),
		"padding over block": append(bytes.Repeat([]byte{0x11}, 15), 0x11),
		"mismatched bytes":   append(bytes.Repeat([]byte{0x11}, 15), 0x02),
	}
	for name, plaintext := range cases {
		t.Run(name, func(t *testing.T) {
			out := make([]byte, aes.BlockSize)
			cipher.NewCBCEncrypter(block, testIV).CryptBlocks(out, plaintext)

			got, err := DecryptAES128(testKey, testIV, out)
			if err != nil {
				t.Fatalf("DecryptAES128 returned an error for invalid padding: %v", err)
			}
			if !bytes.Equal(got, plaintext) {
				t.Fatalf("decrypted = %x, want the unpadded-byte-preserving %x", got, plaintext)
			}
		})
	}
}

// TestUnpadPKCS7 covers the helper directly, including a full-block of
// padding and an all-zero tail.
func TestUnpadPKCS7(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want []byte
	}{
		{"valid", []byte{1, 2, 3, 0x01}, []byte{1, 2, 3}},
		{"valid full block", bytes.Repeat([]byte{0x10}, 16), []byte{}},
		{"zero last byte", []byte{1, 2, 3, 0}, []byte{1, 2, 3, 0}},
		{"too large", []byte{1, 2, 3, 0x11}, []byte{1, 2, 3, 0x11}},
		{"empty", []byte{}, []byte{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := unpadPKCS7(c.in)
			if !bytes.Equal(got, c.want) {
				t.Errorf("unpadPKCS7(%x) = %x, want %x", c.in, got, c.want)
			}
		})
	}
}

// TestDecryptAES128TruncatedCiphertext must truncate to a whole block rather
// than panicking inside cipher.CBCDecrypter.
func TestDecryptAES128TruncatedCiphertext(t *testing.T) {
	plaintext := makeTS(1)
	ciphertext := encryptAES128(t, testKey, testIV, plaintext)
	truncated := append(append([]byte(nil), ciphertext...), 0xde, 0xad, 0xbe, 0xef, 0x00)

	got, err := DecryptAES128(testKey, testIV, truncated)
	if err != nil {
		t.Fatalf("DecryptAES128: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("decrypted %d bytes, want %d original bytes", len(got), len(plaintext))
	}

	// Less than one full block means there is nothing to decrypt, not a panic.
	if got, err := DecryptAES128(testKey, testIV, []byte{1, 2, 3}); err != nil || len(got) != 0 {
		t.Fatalf("DecryptAES128(short) = (%x, %v), want empty, nil", got, err)
	}
}

// TestDecryptAES128RejectsBadKeyAndIV guards the error contract.
func TestDecryptAES128RejectsBadKeyAndIV(t *testing.T) {
	if _, err := DecryptAES128([]byte("short"), testIV, []byte{}); !errors.Is(err, ErrBadKey) {
		t.Errorf("short key error = %v, want ErrBadKey", err)
	}
	if _, err := DecryptAES128(testKey, []byte("short"), []byte{}); !errors.Is(err, ErrBadIV) {
		t.Errorf("short IV error = %v, want ErrBadIV", err)
	}
}

// TestParseIVHex covers the 0x prefix, left padding, and malformed input.
func TestParseIVHex(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		bad  bool
	}{
		{name: "full", in: "0x000102030405060708090a0b0c0d0e0f", want: "000102030405060708090a0b0c0d0e0f"},
		{name: "short padded", in: "0xAA", want: "000000000000000000000000000000aa"},
		{name: "no prefix", in: "00112233445566778899aabbccddeeff", want: "00112233445566778899aabbccddeeff"},
		{name: "odd digits", in: "0xABC", bad: true},
		{name: "not hex", in: "0xZZ", bad: true},
		{name: "too long", in: "0x000102030405060708090a0b0c0d0e0f10", bad: true},
		{name: "empty", in: "", bad: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseIVHex(c.in)
			if c.bad {
				if !errors.Is(err, ErrBadIV) {
					t.Fatalf("err = %v, want ErrBadIV", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseIVHex: %v", err)
			}
			if hexLower(got) != c.want {
				t.Errorf("got %s, want %s", hexLower(got), c.want)
			}
		})
	}
}
