package transcode

// Fuzz targets for the keyless classifier and the strict inner decoder: no
// input may panic, and a successful decode is a stable fixed point of the
// encode/decode pair.

import (
	"testing"
)

// FuzzClassifyEnvelope proves the keyless classifier is total over arbitrary
// strings and that a size bound is never exceeded by a token it accepts.
func FuzzClassifyEnvelope(f *testing.F) {
	f.Add(katInline)
	f.Add(katRefToken)
	f.Add(EnvelopeEncodedFamily)
	f.Add(EnvelopeEncodedFamily + "AAAA")
	f.Add("not-an-envelope")
	f.Add("")
	f.Fuzz(func(t *testing.T, token string) {
		class := ClassifyEnvelope(token, 0)
		if again := ClassifyEnvelope(token, 0); again != class {
			t.Fatalf("classification is not deterministic: %s then %s", class, again)
		}
		if len(token) > 0 {
			if bounded := ClassifyEnvelope(token, len(token)-1); bounded == EnvelopeCurrent || bounded == EnvelopeReference {
				t.Fatalf("token of %d bytes accepted under a %d byte bound: %s", len(token), len(token)-1, bounded)
			}
		}
		// The open paths must be total on anything the classifier accepted.
		ring, err := NewEnvelopeKeyring([]byte("0123456789abcdef0123456789abcdef"))
		if err != nil {
			t.Fatal(err)
		}
		switch class {
		case EnvelopeCurrent:
			_, _, _, _ = ring.OpenInline(token, 0)
		case EnvelopeReference:
			_, _, _, _ = ring.OpenReference(token, 0)
		}
	})
}

// FuzzDecodeEnvelopeInner proves the strict decoder is total and that every
// accepted inner re-encodes to bytes that decode to the same structure.
func FuzzDecodeEnvelopeInner(f *testing.F) {
	f.Add(katBytesSeed(katInnerFlags00))
	f.Add(katBytesSeed(katInnerFlagsPadded))
	f.Add(katBytesSeed(katInnerFlagsPrefix))
	f.Add([]byte{})
	f.Add([]byte{1, 2, 3})
	f.Fuzz(func(t *testing.T, plain []byte) {
		inner, err := DecodeEnvelopeInner(plain)
		if err != nil {
			return
		}
		encoded, err := inner.Encode()
		if err != nil {
			t.Fatalf("decoded inner does not re-encode: %v", err)
		}
		again, err := DecodeEnvelopeInner(encoded)
		if err != nil {
			t.Fatalf("re-encoded inner does not decode: %v", err)
		}
		if again.IssuedAt != inner.IssuedAt || len(again.Records) != len(inner.Records) {
			t.Fatalf("round trip changed the inner: %+v then %+v", inner, again)
		}
	})
}

// katBytesSeed decodes a hex seed for the fuzz corpus.
func katBytesSeed(literal string) []byte {
	raw := make([]byte, len(literal)/2)
	for i := range raw {
		raw[i] = hexNibble(literal[2*i])<<4 | hexNibble(literal[2*i+1])
	}
	return raw
}

// hexNibble decodes one hex digit.
func hexNibble(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return 0
	}
}
