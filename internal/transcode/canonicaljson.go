package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
)

// CanonicalJSON re-encodes one JSON document deterministically: object keys
// sorted, array order preserved, numbers kept as their exact source tokens
// (json.Decoder.UseNumber), and an explicit null member preserved rather than
// omitted. It is the single canonicalizer shared by the prefix digest, the
// replay anchors, and the Gemini signature store, so every consumer agrees on
// exactly one encoding of a value.
//
// A document whose strings encoding/json would decode lossily (lone
// surrogates, invalid UTF-8) is refused: two distinct sources must never
// collapse onto the same canonical bytes.
func CanonicalJSON(raw []byte) ([]byte, error) {
	if !jsonStringsDecodeLosslessly(raw) {
		return nil, errors.New("canonical JSON: the document contains a string encoding/json cannot decode losslessly")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("canonical JSON: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("canonical JSON: %w", err)
		}
		return nil, errors.New("canonical JSON: trailing value after the document")
	}
	return CanonicalJSONValue(value)
}

// CanonicalJSONMember decodes one JSON document into the generic value
// CanonicalJSONValue encodes (numbers as json.Number), so a caller can compose
// it into a larger canonical structure.
func CanonicalJSONMember(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("canonical JSON member: %w", err)
	}
	return value, nil
}

// CanonicalJSONValue encodes an already-decoded JSON value (maps, slices,
// json.Number, string, bool, nil, as produced by a UseNumber decoder).
func CanonicalJSONValue(value any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, value); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if v {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		encoded, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("canonical JSON: %w", err)
		}
		buf.Write(encoded)
	case json.Number:
		// Keep the exact source token: canonicalization must never round a
		// number through float64.
		buf.WriteString(string(v))
	case []any:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			encoded, err := json.Marshal(key)
			if err != nil {
				return fmt.Errorf("canonical JSON: %w", err)
			}
			buf.Write(encoded)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, v[key]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("canonical JSON: unsupported value type %T", value)
	}
	return nil
}
