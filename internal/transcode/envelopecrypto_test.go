package transcode

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

// testRing is one deterministic keyring for the codec tests.
func testRing(t *testing.T) *EnvelopeKeyring {
	t.Helper()
	ring, err := NewEnvelopeKeyring([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func TestEnvelopeInlineRoundTrip(t *testing.T) {
	ring := testRing(t)
	plaintext := bytes.Repeat([]byte{0x42}, 80) // >= the minimum inner plaintext
	token, err := ring.SealInline(plaintext, 0)
	if err != nil {
		t.Fatal(err)
	}
	if class := ClassifyEnvelope(token, MaxEncodedBytes(1<<20, EnvelopeMaxRecordsPerEnvelope)); class != EnvelopeCurrent {
		t.Fatalf("class = %v, want current", class)
	}
	opened, flags, kid, err := ring.OpenInline(token, MaxEncodedBytes(1<<20, EnvelopeMaxRecordsPerEnvelope))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(opened, plaintext) || flags != 0 || kid != ring.SealingKeyID() {
		t.Fatalf("opened = %q flags %#x kid %x", opened, flags, kid)
	}

	t.Run("tampered ciphertext fails authentication", func(t *testing.T) {
		raw, _ := decodeTestToken(t, token)
		raw[len(raw)-1] ^= 0xff
		if _, _, _, err := ring.OpenInline(encodeTestToken(raw), 0); err == nil || !strings.Contains(err.Error(), "authentication") {
			t.Fatalf("err = %v, want mac_mismatch", err)
		}
	})

	t.Run("tampered mac fails authentication", func(t *testing.T) {
		raw, _ := decodeTestToken(t, token)
		raw[EnvelopeInlineHeaderSize-1] ^= 0xff
		if _, _, _, err := ring.OpenInline(encodeTestToken(raw), 0); err == nil || !strings.Contains(err.Error(), "authentication") {
			t.Fatalf("err = %v, want mac_mismatch", err)
		}
	})

	t.Run("a foreign key never decrypts", func(t *testing.T) {
		other, err := NewEnvelopeKeyring([]byte("fedcba9876543210fedcba9876543210"))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := other.OpenInline(token, 0); err == nil || !strings.Contains(err.Error(), "does not hold") {
			t.Fatalf("err = %v, want unknown_explicit_key", err)
		}
	})
}

func decodeTestToken(t *testing.T, token string) ([]byte, error) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	return raw, nil
}

func encodeTestToken(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

func TestEnvelopeReferenceRoundTrip(t *testing.T) {
	ring := testRing(t)
	handle := bytes.Repeat([]byte{0xab}, EnvelopeHandleSize)
	token, err := ring.SealReference(handle, 0)
	if err != nil {
		t.Fatal(err)
	}
	if class := ClassifyEnvelope(token, 0); class != EnvelopeReference {
		t.Fatalf("class = %v, want reference", class)
	}
	if len(token) != 96 {
		t.Fatalf("handle token length = %d, want 96 padded chars", len(token))
	}
	opened, _, _, err := ring.OpenReference(token, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(opened, handle) {
		t.Fatalf("handle = %x", opened)
	}

	t.Run("the stored record round-trips and rejects tampering", func(t *testing.T) {
		inner := []byte("principal|account|target|issuedAt|flags|record")
		stored, err := ring.SealReferenceRecord(ring.SealingKeyID(), handle, inner)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(stored, inner) {
			// The ciphertext must not equal the plaintext.
			if bytes.Equal(stored[EnvelopeMACSize:], inner) {
				t.Fatal("the stored record is not encrypted")
			}
		}
		opened, err := ring.OpenReferenceRecord(ring.SealingKeyID(), handle, stored)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(opened, inner) {
			t.Fatalf("opened = %q", opened)
		}
		stored[len(stored)-1] ^= 0xff
		if _, err := ring.OpenReferenceRecord(ring.SealingKeyID(), handle, stored); err == nil {
			t.Fatal("tampered stored record accepted")
		}
	})
}

func TestClassifyEnvelope(t *testing.T) {
	ring := testRing(t)
	current, err := ring.SealInline(bytes.Repeat([]byte{0x42}, 80), 0)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := ring.SealReference(bytes.Repeat([]byte{1}, EnvelopeHandleSize), 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := decodeTestToken(t, current)

	future := append([]byte(nil), raw...)
	future[len(EnvelopeFamily)] = 0x03
	reserved := append([]byte(nil), raw...)
	reserved[len(EnvelopeFamily)+1] = 0x02

	cases := []struct {
		name  string
		token string
		want  EnvelopeClass
	}{
		{"ordinary prose", "the acs envelope is not a real thing", EnvelopeOutside},
		{"empty", "", EnvelopeOutside},
		{"valid inline", current, EnvelopeCurrent},
		{"valid reference", handle, EnvelopeReference},
		{"future version", encodeTestToken(future), EnvelopeUnsupportedVersion},
		{"reserved outer flag", encodeTestToken(reserved), EnvelopeMalformed},
		{"truncated", current[:20], EnvelopeMalformed},
		{"embedded newline", current[:20] + "\n" + current[20:], EnvelopeMalformed},
		{"embedded space", current[:20] + " " + current[20:], EnvelopeMalformed},
		{"mixed alphabets", strings.Replace(current, "+", "-", 1) + "_", EnvelopeMalformed},
		{"over the encoded bound", current, EnvelopeMalformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bound := MaxEncodedBytes(1<<20, EnvelopeMaxRecordsPerEnvelope)
			if tc.name == "over the encoded bound" {
				bound = 16
			}
			if got := ClassifyEnvelope(tc.token, bound); got != tc.want {
				t.Fatalf("ClassifyEnvelope = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("every RFC 4648 variant is accepted", func(t *testing.T) {
		for _, token := range []string{
			base64.StdEncoding.EncodeToString(raw),
			base64.RawStdEncoding.EncodeToString(raw),
			base64.URLEncoding.EncodeToString(raw),
			base64.RawURLEncoding.EncodeToString(raw),
		} {
			if got := ClassifyEnvelope(token, 0); got != EnvelopeCurrent {
				t.Fatalf("variant %q classified %v", token[:24], got)
			}
		}
	})
}

func TestPadmeTargetLen(t *testing.T) {
	// Values follow the blueprint formula: for n > 1, round n up with the mask
	// derived from the bit length of its bit length.
	cases := map[int]int{
		0: 0, 1: 1, 2: 2, 3: 3, 7: 7,
		8: 8, 15: 16, 16: 16,
		31: 32, 32: 32, 33: 36,
		100: 104, 128: 128,
	}
	for n, want := range cases {
		if got := padmeTargetLen(n); got != want {
			t.Errorf("padmeTargetLen(%d) = %d, want %d", n, got, want)
		}
	}

	t.Run("padding round-trips and refuses a non-zero pad byte", func(t *testing.T) {
		// These lengths land inside a Padmé bucket, so padding is actually appended.
		for _, payload := range [][]byte{bytes.Repeat([]byte{7}, 42), bytes.Repeat([]byte{9}, 200)} {
			buf := append([]byte(nil), payload...)
			padded := appendPadme(buf)
			unpadded, err := stripPadme(padded, len(payload))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(unpadded, payload) {
				t.Fatalf("strip = %x, want %x", unpadded, payload)
			}
			padded[len(padded)-5] = 1
			if _, err := stripPadme(padded, len(payload)); err == nil {
				t.Fatalf("non-zero pad byte accepted (payload %d, padded %d)", len(payload), len(padded))
			}
		}
	})
}

func TestMaxEncodedBytes(t *testing.T) {
	// The defaults: 1 MiB per artifact, 32 records per envelope.
	got := MaxEncodedBytes(1<<20, EnvelopeMaxRecordsPerEnvelope)
	perRecordMax := 1 + 2 + EnvelopeMaxAnchorBytes + 1 + EnvelopeMaxFieldsPerRecord*(1+1+4)
	maxRecordsBytes := 1<<20 + EnvelopeMaxRecordsPerEnvelope*perRecordMax
	maxUnpadded := EnvelopeInnerHeaderSize + 32 + maxRecordsBytes
	maxPlain := padmeTargetLen(maxUnpadded + 4)
	want := 4 * ((EnvelopeInlineHeaderSize + maxPlain + 2) / 3)
	if got != want {
		t.Fatalf("MaxEncodedBytes = %d, want %d", got, want)
	}
}
