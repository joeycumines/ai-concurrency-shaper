package transcode

// Known-answer vectors for the v2 envelope format. Every literal below was
// generated once from this implementation and is pinned: a change to a
// derivation label, the header grammar, the scope tags, the padding table, or
// the opaque-string tags must fail here loudly. Master keys and tokens are
// test-only non-secrets.

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// katMaster is the fixed 32-byte master key 0x01..0x20.
const katMaster = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"

const (
	katPRK         = "431d0a95436a0080e5bc38f18ab50cac9a1715ac24ef99d4312fbde21b331571"
	katKid         = "1ceb9776aae3a610"
	katScopeKey    = "d5c64fcf6f193014c45729007f60216c137d8252dd0708a132eb37482f1d78ec"
	katRefMacKey   = "74dc2e528203eef2bf4481bad78a6748b84ea75c4ecde61186f0f9fe193db2bd"
	katRefStoreKey = "bea965bbbf6403fcb9b89af050f912af63940849c0adcbcfac9e87b4ebe6e2d7"

	katNonce    = "a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7"
	katMsgEnc   = "7572d4766d0252906b0b496ecabc419e18e7bec93ed2d86db24ada2479ec2a5d"
	katMsgMac   = "2476a09b220fc4d3c501e55073c2645d963aa9ac3be3e2308b3d1a573fdfbbe7"
	katTagP     = "ac6eb5315011d29ea80f1261cc2e532f"
	katTagA     = "30bdd3f0eb000b084f4fd6ef602829b9"
	katTagT     = "1b85a33442ea6d401b10c4e9b95a390c"
	katRefRec   = "0e3af4917d163af2cba3b7507af095f9cccb6711dfeb38c4ded922362e96b927d873a90a404d7fcd54a2c5fe6a2fe81206fcb0242aae69d0aafe968b7375a9988788077080a9808783cc6e0d88f2bef3c361ee7793703b451660ea3f732f88527c7490f431ab27e84b4488d3c2efb184d5d3eaa0791e"
	katInline   = "YWNzLWVudmVsb3BlAgAc65d2quOmEJkZq82fDiRI3SvYcgNDpGDaiCaoCHvpCch/1T7IPhyXb3w48iin+a6EuOZQKs1BoVe+KoIegF9dkVFgJYKXlKycswSQfUoPrZPIAf84qqyTw7w8HYIPNIZ7dIDga+A6UgO8Mbt8LsEWTrptIco5gsWVqsjJLaQZpO3OhXg7lnl3d3tgGEa0YGE1eHfSWks="
	katHandle   = "000102030405060708090a0b0c0d0e0f"
	katRefToken = "YWNzLWVudmVsb3BlAgQc65d2quOmEAABAgMEBQYHCAkKCwwNDg+DRO90Jg3TzZ1YY+yMB4MwNHknBoDYJ6kUpmWAj8gyrg=="

	katInnerFlags00     = "ac6eb5315011d29ea80f1261cc2e532f30bdd3f0eb000b084f4fd6ef602829b91b85a33442ea6d401b10c4e9b95a390c0000000065ec8780000101000e7b227475726e5f706f73223a317d010100000000046b657074"
	katInnerFlagsPadded = "ac6eb5315011d29ea80f1261cc2e532f30bdd3f0eb000b084f4fd6ef602829b91b85a33442ea6d401b10c4e9b95a390c0000000065ec8780020101000e7b227475726e5f706f73223a317d010100000000046b65707400000000000000000006"
	katInnerFlagsPrefix = "ac6eb5315011d29ea80f1261cc2e532f30bdd3f0eb000b084f4fd6ef602829b91b85a33442ea6d401b10c4e9b95a390c0000000065ec878001404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f0101000e7b227475726e5f706f73223a317d010100000000046b657074"
	katInnerFlagsBoth   = "ac6eb5315011d29ea80f1261cc2e532f30bdd3f0eb000b084f4fd6ef602829b91b85a33442ea6d401b10c4e9b95a390c0000000065ec878003404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f0101000e7b227475726e5f706f73223a317d010100000000046b65707400000000000000000006"

	katMaxEncodedBytes = 2140948
)

// katBytes decodes a hex literal.
func katBytes(t *testing.T, literal string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(literal)
	if err != nil {
		t.Fatalf("bad KAT literal %q: %v", literal, err)
	}
	return raw
}

// katKey builds the pinned key.
func katKey(t *testing.T) envelopeKey {
	t.Helper()
	key, err := newEnvelopeKey(katBytes(t, katMaster))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// TestEnvelopeKeyDerivationKAT pins every subkey derivation.
func TestEnvelopeKeyDerivationKAT(t *testing.T) {
	key := katKey(t)
	for name, tc := range map[string]struct {
		got  []byte
		want string
	}{
		"prk":         {key.prk, katPRK},
		"kid":         {key.kid[:], katKid},
		"scopeKey":    {key.scopeKey, katScopeKey},
		"refMacKey":   {key.refMacKey, katRefMacKey},
		"refStoreKey": {key.refStoreKey, katRefStoreKey},
	} {
		if got := hex.EncodeToString(tc.got); got != tc.want {
			t.Errorf("%s = %s, want %s", name, got, tc.want)
		}
	}
}

// TestEnvelopeMessageKeysKAT pins the per-message key derivation for a fixed
// nonce, so a label or order change fails here.
func TestEnvelopeMessageKeysKAT(t *testing.T) {
	key := katKey(t)
	enc, mac, err := key.messageKeys(EnvelopeVersion, 0, katBytes(t, katNonce))
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(enc); got != katMsgEnc {
		t.Errorf("enc key = %s, want %s", got, katMsgEnc)
	}
	if got := hex.EncodeToString(mac); got != katMsgMac {
		t.Errorf("mac key = %s, want %s", got, katMsgMac)
	}
}

// TestEnvelopeInnerTagsKAT pins the three split scope tags.
func TestEnvelopeInnerTagsKAT(t *testing.T) {
	key := katKey(t)
	scope := ExchangeScope{Principal: "user-a", AccountDomain: "acct", UpstreamProtocol: UpstreamMessages, TargetCompat: "model-a"}
	principal, account, target := scope.InnerTags(key.scopeKey)
	for name, tc := range map[string]struct {
		got  []byte
		want string
	}{
		"principal": {principal[:], katTagP},
		"account":   {account[:], katTagA},
		"target":    {target[:], katTagT},
	} {
		if got := hex.EncodeToString(tc.got); got != tc.want {
			t.Errorf("%s tag = %s, want %s", name, got, tc.want)
		}
	}
}

// katInner is the pinned inner plaintext used by the header vectors.
func katInner(t *testing.T) EnvelopeInner {
	t.Helper()
	scope := ExchangeScope{Principal: "user-a", AccountDomain: "acct", UpstreamProtocol: UpstreamMessages, TargetCompat: "model-a"}
	principal, account, target := scope.InnerTags(katKey(t).scopeKey)
	return EnvelopeInner{
		PrincipalTag: principal,
		AccountTag:   account,
		TargetTag:    target,
		IssuedAt:     1710000000,
		Records: []EnvelopeRecord{{
			Kind:        ReplayAnthropicThinking,
			AnchorBytes: []byte(`{"turn_pos":1}`),
			Fields:      []EnvelopeField{{ID: 1, EncTag: EnvelopeEncodingUTF8, Data: []byte("kept")}},
		}},
	}
}

// TestEnvelopeInnerHeaderKAT pins the 58-byte inner header and the innerFlags
// bit for every combination, including the Padmé trailer and prefix digest.
func TestEnvelopeInnerHeaderKAT(t *testing.T) {
	digest := make([]byte, 32)
	for i := range digest {
		digest[i] = byte(0x40 + i)
	}
	for _, tc := range []struct {
		name   string
		padded bool
		prefix bool
		want   string
		flags  byte
	}{
		{"none", false, false, katInnerFlags00, 0x00},
		{"padded", true, false, katInnerFlagsPadded, 0x02},
		{"prefix", false, true, katInnerFlagsPrefix, 0x01},
		{"both", true, true, katInnerFlagsBoth, 0x03},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := katInner(t)
			inner.Padded = tc.padded
			inner.PrefixBound = tc.prefix
			if tc.prefix {
				inner.PrefixDigest = digest
			}
			if flags := inner.innerFlags(); flags != tc.flags {
				t.Errorf("innerFlags = %#02x, want %#02x", flags, tc.flags)
			}
			encoded, err := inner.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(encoded); got != tc.want {
				t.Errorf("encoded inner = %s, want %s", got, tc.want)
			}
			// The pinned bytes decode back to the same flags and re-encode
			// bit-exactly.
			decoded, err := DecodeEnvelopeInner(katBytes(t, tc.want))
			if err != nil {
				t.Fatal(err)
			}
			if flags := decoded.innerFlags(); flags != tc.flags {
				t.Errorf("decoded innerFlags = %#02x, want %#02x", flags, tc.flags)
			}
			again, err := decoded.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(again); got != tc.want {
				t.Errorf("round trip = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestEnvelopePaddedKAT pins the exact target-length table.
func TestEnvelopePaddedKAT(t *testing.T) {
	for input, want := range map[int]int{
		0: 0, 1: 1, 63: 64, 64: 64, 65: 72, 100: 104, 1000: 1024, 65535: 65536, 100000: 100352,
	} {
		if got := padmeTargetLen(input); got != want {
			t.Errorf("padmeTargetLen(%d) = %d, want %d", input, got, want)
		}
	}
	// A non-zero pad byte is refused.
	padded := appendPadme(append(make([]byte, 128), 1, 2, 3))
	if _, err := stripPadme(padded, 128); err != nil {
		t.Fatalf("valid padding refused: %v", err)
	}
	corrupt := append([]byte(nil), padded...)
	corrupt[len(corrupt)-2] ^= 0xff
	if _, err := stripPadme(corrupt, 128); err == nil {
		t.Fatal("non-zero pad byte accepted")
	}
}

// TestEnvelopeOpaqueTagsKAT proves all five tags round-trip bit-exactly and a
// non-canonical string is carried as UTF-8 text.
func TestEnvelopeOpaqueTagsKAT(t *testing.T) {
	data := []byte{0x00, 0xff, 0x10, 0x20, 0x30, 0x40, 0xfe}
	for _, tag := range []byte{
		EnvelopeEncodingUTF8, EnvelopeEncodingStd, EnvelopeEncodingRawStd,
		EnvelopeEncodingURL, EnvelopeEncodingRawURL,
	} {
		packed, err := PackOpaqueString(tag, data)
		if err != nil {
			t.Fatalf("tag %#x: %v", tag, err)
		}
		gotTag, gotData := UnpackOpaqueString(packed)
		if gotTag != tag || string(gotData) != string(data) {
			t.Errorf("tag %#x round trip = %#x %x, want %#x %x", tag, gotTag, gotData, tag, data)
		}
	}
	for _, nonCanonical := range []string{"", "a", "a=", "ab+c_", "a b"} {
		if tag, got := UnpackOpaqueString(nonCanonical); tag != EnvelopeEncodingUTF8 || string(got) != nonCanonical {
			t.Errorf("non-canonical %q = %#x %q, want the UTF-8 fallback", nonCanonical, tag, got)
		}
	}
}

// TestEnvelopeInlineTokenKAT opens a pinned inline token: the outer grammar,
// HKDF keys, MAC, and AES-CTR path are all pinned by one vector.
func TestEnvelopeInlineTokenKAT(t *testing.T) {
	ring, err := NewEnvelopeKeys(katBytes(t, katMaster))
	if err != nil {
		t.Fatal(err)
	}
	if class := ClassifyEnvelope(katInline, 0); class != EnvelopeCurrent {
		t.Fatalf("class = %s, want current", class)
	}
	opened, flags, kid, err := ring.OpenInner(katInline, 0)
	if err != nil {
		t.Fatal(err)
	}
	if opened.IssuedAt != 1710000000 || len(opened.Records) != 1 || opened.Records[0].Kind != ReplayAnthropicThinking {
		t.Errorf("opened inner = %+v, want the pinned record", opened)
	}
	if flags != 0 {
		t.Errorf("flags = %#x, want 0", flags)
	}
	if got := hex.EncodeToString(kid[:]); got != katKid {
		t.Errorf("kid = %s, want %s", got, katKid)
	}
}

// TestEnvelopeReferenceKAT opens a pinned reference handle and record.
func TestEnvelopeReferenceKAT(t *testing.T) {
	ring, err := NewEnvelopeKeys(katBytes(t, katMaster))
	if err != nil {
		t.Fatal(err)
	}
	if class := ClassifyEnvelope(katRefToken, 0); class != EnvelopeReference {
		t.Fatalf("class = %s, want reference", class)
	}
	handle, _, kid, err := ring.OpenReference(katRefToken, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(handle); got != katHandle {
		t.Errorf("handle = %s, want %s", got, katHandle)
	}
	// The pinned record opens bit-exactly, and tampering fails closed.
	pinnedInner := katBytes(t, katInnerFlags00)
	stored := katBytes(t, katRefRec)
	if sealed, err := ring.SealReferenceRecord(kid, handle, pinnedInner); err != nil || !bytes.Equal(sealed, stored) {
		t.Fatalf("sealed record = %x, %v; want the pinned vector", sealed, err)
	}
	opened, err := ring.OpenReferenceRecord(kid, handle, stored)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(opened, pinnedInner) {
		t.Fatal("the record did not open bit-exactly")
	}
	tampered := append([]byte(nil), stored...)
	tampered[len(tampered)-1] ^= 1
	if _, err := ring.OpenReferenceRecord(kid, handle, tampered); err == nil {
		t.Fatal("a tampered record opened")
	}
}

// TestEnvelopeMaxEncodedBytesDefault pins the encoded ceiling for the default
// artifact and record bounds.
func TestEnvelopeMaxEncodedBytesDefault(t *testing.T) {
	if got := MaxEncodedBytes(1<<20, EnvelopeMaxRecordsPerEnvelope); got != katMaxEncodedBytes {
		t.Errorf("MaxEncodedBytes = %d, want %d", got, katMaxEncodedBytes)
	}
}
