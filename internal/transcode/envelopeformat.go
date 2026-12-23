package transcode

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
)

// Canonical base64 encoding tags carried by every opaque string field. The tag
// records how the client presented the artifact so restoration re-encodes it
// with the exact same RFC 4648 variant.
const (
	EnvelopeEncodingUTF8   byte = 0x00
	EnvelopeEncodingStd    byte = 0x01
	EnvelopeEncodingRawStd byte = 0x02
	EnvelopeEncodingURL    byte = 0x03
	EnvelopeEncodingRawURL byte = 0x04
)

// UnpackOpaqueString decides how an opaque artifact string was encoded and
// returns its bytes with the exact encoding tag. A string that is not one
// canonical base64 variant (empty, carrying whitespace, mixing alphabets, or
// non-canonical) is ordinary text and is carried as-is.
func UnpackOpaqueString(s string) (byte, []byte) {
	fallback := func() (byte, []byte) { return EnvelopeEncodingUTF8, []byte(s) }
	if len(s) == 0 || containsASCIISpace(s) {
		return fallback()
	}
	hasStd := false
	hasURL := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '+', '/':
			hasStd = true
		case '-', '_':
			hasURL = true
		}
	}
	if hasStd && hasURL {
		return fallback()
	}
	padded := s[len(s)-1] == '='
	var variant *base64.Encoding
	var tag byte
	switch {
	case hasURL && padded:
		variant, tag = base64.URLEncoding, EnvelopeEncodingURL
	case hasURL:
		variant, tag = base64.RawURLEncoding, EnvelopeEncodingRawURL
	case padded:
		variant, tag = base64.StdEncoding, EnvelopeEncodingStd
	default:
		variant, tag = base64.RawStdEncoding, EnvelopeEncodingRawStd
	}
	decoded, err := variant.Strict().DecodeString(s)
	if err != nil || len(decoded) == 0 || variant.EncodeToString(decoded) != s {
		return fallback()
	}
	return tag, decoded
}

func containsASCIISpace(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\v', '\f', '\r', '\n':
			return true
		}
	}
	return false
}

// PackOpaqueString re-encodes artifact bytes with the exact tagged variant.
func PackOpaqueString(tag byte, data []byte) (string, error) {
	switch tag {
	case EnvelopeEncodingUTF8:
		return string(data), nil
	case EnvelopeEncodingStd:
		return base64.StdEncoding.EncodeToString(data), nil
	case EnvelopeEncodingRawStd:
		return base64.RawStdEncoding.EncodeToString(data), nil
	case EnvelopeEncodingURL:
		return base64.URLEncoding.EncodeToString(data), nil
	case EnvelopeEncodingRawURL:
		return base64.RawURLEncoding.EncodeToString(data), nil
	default:
		return "", fmt.Errorf("unknown opaque-string encoding tag %#x", tag)
	}
}

// EnvelopeField is one field of a replay record: its fieldID, the encoding tag
// of its opaque payload, and the unpacked bytes.
type EnvelopeField struct {
	ID     uint8
	EncTag byte
	Data   []byte
}

// EnvelopeRecord is one replay record: a kind, its canonical anchor bytes, and
// its fields in original order.
type EnvelopeRecord struct {
	Kind        ReplayRecordKind
	AnchorBytes []byte
	Fields      []EnvelopeField
}

// FieldsByID returns the record's field payloads keyed by fieldID.
func (r EnvelopeRecord) FieldsByID() ReplayFields {
	out := make(ReplayFields, len(r.Fields))
	for _, field := range r.Fields {
		out[field.ID] = field.Data
	}
	return out
}

// EnvelopeInner is the plaintext shared by inline envelopes and encrypted
// reference-store records.
type EnvelopeInner struct {
	PrincipalTag [EnvelopeScopeTagSize]byte
	AccountTag   [EnvelopeScopeTagSize]byte
	TargetTag    [EnvelopeScopeTagSize]byte
	IssuedAt     uint64
	PrefixBound  bool
	Padded       bool
	PrefixDigest []byte
	Records      []EnvelopeRecord
}

// innerFlags encodes the two inner flag bits.
func (in EnvelopeInner) innerFlags() byte {
	var flags byte
	if in.PrefixBound {
		flags |= InnerFlagPrefixBound
	}
	if in.Padded {
		flags |= InnerFlagPadded
	}
	return flags
}

// Encode renders the inner plaintext, applying Padmé padding when requested.
func (in EnvelopeInner) Encode() ([]byte, error) {
	if len(in.Records) == 0 || len(in.Records) > EnvelopeMaxRecordsPerEnvelope {
		return nil, fmt.Errorf("an envelope carries 1..%d records, got %d", EnvelopeMaxRecordsPerEnvelope, len(in.Records))
	}
	if in.PrefixBound != (len(in.PrefixDigest) > 0) {
		return nil, fmt.Errorf("prefix binding and its digest disagree")
	}
	if in.PrefixBound && len(in.PrefixDigest) != 32 {
		return nil, fmt.Errorf("a prefix digest is 32 bytes, got %d", len(in.PrefixDigest))
	}
	buf := make([]byte, 0, EnvelopeInnerHeaderSize+len(in.Records)*16)
	buf = append(buf, in.PrincipalTag[:]...)
	buf = append(buf, in.AccountTag[:]...)
	buf = append(buf, in.TargetTag[:]...)
	var issued [8]byte
	binary.BigEndian.PutUint64(issued[:], in.IssuedAt)
	buf = append(buf, issued[:]...)
	buf = append(buf, in.innerFlags())
	if in.PrefixBound {
		buf = append(buf, in.PrefixDigest...)
	}
	buf = append(buf, byte(len(in.Records)))
	for _, record := range in.Records {
		encoded, err := record.encode()
		if err != nil {
			return nil, err
		}
		buf = append(buf, encoded...)
	}
	if in.Padded {
		buf = appendPadme(buf)
	}
	return buf, nil
}

// encode renders one record: kind | anchorLen | anchor | fieldCount | fields.
func (r EnvelopeRecord) encode() ([]byte, error) {
	if !r.Kind.registered() {
		return nil, fmt.Errorf("record kind %d is not registered in this build", r.Kind)
	}
	if err := r.Kind.validate(r.FieldsByID()); err != nil {
		return nil, err
	}
	if len(r.AnchorBytes) > EnvelopeMaxAnchorBytes {
		return nil, fmt.Errorf("anchor is %d bytes, bound %d", len(r.AnchorBytes), EnvelopeMaxAnchorBytes)
	}
	if _, err := DecodeReplayAnchor(r.AnchorBytes); err != nil {
		return nil, err
	}
	if len(r.Fields) == 0 || len(r.Fields) > EnvelopeMaxFieldsPerRecord {
		return nil, fmt.Errorf("a record carries 1..%d fields, got %d", EnvelopeMaxFieldsPerRecord, len(r.Fields))
	}
	buf := make([]byte, 0, 4+len(r.AnchorBytes)+len(r.Fields)*8)
	buf = append(buf, byte(r.Kind), byte(len(r.AnchorBytes)>>8), byte(len(r.AnchorBytes)))
	buf = append(buf, r.AnchorBytes...)
	buf = append(buf, byte(len(r.Fields)))
	seen := map[uint8]struct{}{}
	for _, field := range r.Fields {
		if _, duplicate := seen[field.ID]; duplicate {
			return nil, fmt.Errorf("record field %d is duplicated", field.ID)
		}
		seen[field.ID] = struct{}{}
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(field.Data)))
		buf = append(buf, field.ID, field.EncTag)
		buf = append(buf, length[:]...)
		buf = append(buf, field.Data...)
	}
	return buf, nil
}

// DecodeEnvelopeInner parses and strictly validates an inner plaintext.
func DecodeEnvelopeInner(plain []byte) (EnvelopeInner, error) {
	var in EnvelopeInner
	if len(plain) < EnvelopeInnerHeaderSize {
		return in, errEnvelopeMalformed
	}
	offset := 0
	copy(in.PrincipalTag[:], plain[offset:])
	offset += EnvelopeScopeTagSize
	copy(in.AccountTag[:], plain[offset:])
	offset += EnvelopeScopeTagSize
	copy(in.TargetTag[:], plain[offset:])
	offset += EnvelopeScopeTagSize
	in.IssuedAt = binary.BigEndian.Uint64(plain[offset:])
	offset += 8
	innerFlags := plain[offset]
	offset++
	if innerFlags&InnerFlagReserved != 0 {
		return in, errEnvelopeMalformed
	}
	in.PrefixBound = innerFlags&InnerFlagPrefixBound != 0
	in.Padded = innerFlags&InnerFlagPadded != 0
	if in.PrefixBound {
		if len(plain)-offset < 32 {
			return in, errEnvelopeMalformed
		}
		in.PrefixDigest = append([]byte(nil), plain[offset:offset+32]...)
		offset += 32
	}
	headerLen := offset
	if len(plain)-offset < 1 {
		return in, errEnvelopeMalformed
	}
	recordCount := int(plain[offset])
	offset++
	if recordCount == 0 || recordCount > EnvelopeMaxRecordsPerEnvelope {
		return in, errEnvelopeMalformed
	}
	for range recordCount {
		record, next, err := decodeEnvelopeRecord(plain, offset)
		if err != nil {
			return in, err
		}
		in.Records = append(in.Records, record)
		offset = next
	}
	if in.Padded {
		trimmed, err := stripPadme(plain, headerLen)
		if err != nil {
			return in, err
		}
		if len(trimmed) != offset {
			return in, errEnvelopeMalformed
		}
	} else if offset != len(plain) {
		return in, errEnvelopeMalformed
	}
	return in, nil
}

// decodeEnvelopeRecord parses one record starting at offset.
func decodeEnvelopeRecord(plain []byte, offset int) (EnvelopeRecord, int, error) {
	var record EnvelopeRecord
	if len(plain)-offset < 1+2+1 {
		return record, 0, errEnvelopeMalformed
	}
	record.Kind = ReplayRecordKind(plain[offset])
	offset++
	anchorLen := int(plain[offset])<<8 | int(plain[offset+1])
	offset += 2
	if anchorLen > EnvelopeMaxAnchorBytes || len(plain)-offset < anchorLen+1 {
		return record, 0, errEnvelopeMalformed
	}
	record.AnchorBytes = append([]byte(nil), plain[offset:offset+anchorLen]...)
	offset += anchorLen
	fieldCount := int(plain[offset])
	offset++
	if fieldCount == 0 || fieldCount > EnvelopeMaxFieldsPerRecord {
		return record, 0, errEnvelopeMalformed
	}
	seen := map[uint8]struct{}{}
	for range fieldCount {
		if len(plain)-offset < 1+1+4 {
			return record, 0, errEnvelopeMalformed
		}
		field := EnvelopeField{ID: plain[offset], EncTag: plain[offset+1]}
		offset += 2
		// Compare as unsigned before narrowing: a length over MaxInt would
		// turn negative as an int on 32-bit platforms.
		dataLen64 := uint64(binary.BigEndian.Uint32(plain[offset:]))
		offset += 4
		if dataLen64 > uint64(len(plain)-offset) {
			return record, 0, errEnvelopeMalformed
		}
		dataLen := int(dataLen64)
		if _, duplicate := seen[field.ID]; duplicate {
			return record, 0, errEnvelopeMalformed
		}
		seen[field.ID] = struct{}{}
		switch field.EncTag {
		case EnvelopeEncodingUTF8, EnvelopeEncodingStd, EnvelopeEncodingRawStd, EnvelopeEncodingURL, EnvelopeEncodingRawURL:
		default:
			return record, 0, errEnvelopeMalformed
		}
		field.Data = append([]byte(nil), plain[offset:offset+dataLen]...)
		offset += dataLen
		record.Fields = append(record.Fields, field)
	}
	if !record.Kind.registered() {
		return record, 0, errEnvelopeInvalidKind
	}
	if _, err := DecodeReplayAnchor(record.AnchorBytes); err != nil {
		return record, 0, errEnvelopeMalformed
	}
	if err := record.Kind.validate(record.FieldsByID()); err != nil {
		return record, 0, errEnvelopeMalformed
	}
	return record, offset, nil
}
