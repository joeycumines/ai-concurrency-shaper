package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

// OpenAI-side enum size limits enforced by some chat providers: for a
// single string enum with more than 250 values, the combined string
// length must not exceed 15000 characters (OpenAI's documented rule;
// observed 2026-12-10 against an opencode-zen chat endpoint: "a single
// enum property with more than 250 values exceeds the maximum combined
// enum string length of 15000 characters"). Both arms must trip: an
// enum over only one limit is valid and is never rewritten. Lengths are
// counted in characters (runes), the documented unit — the same unit
// the structured-output strict checker uses (schemapolicy.go).
//
// Truncation keeps the longest prefix that does not breach either arm,
// with one exception: the first value is always kept whole, even when
// it alone exceeds the character limit (shortening it would change the
// value, not just the constraint's breadth). The result then holds a
// single value, so the count arm is false and the conjunction the
// upstream enforces cannot trip.
const (
	maxEnumValues        = 250
	maxEnumCombinedChars = 15000
)

// truncateOversizedEnums rewrites a JSON Schema, truncating every enum
// array that exceeds BOTH the value-count and combined-length limits to
// the longest prefix that does not breach either arm (see the first-value
// exception at the constants). Truncation narrows the schema (dropped
// values become unselectable), so the caller records it as a
// policy-gated loss, never a note. A schema without an oversized enum is
// returned byte-identical with changed=false; a rewritten schema keeps
// every other key in its original order and every number in its original
// spelling (string escape spelling may normalize in a rewritten schema).
func truncateOversizedEnums(raw json.RawMessage) (json.RawMessage, bool, error) {
	// Fast path: no literal "enum" bytes and no unicode escape anywhere
	// means no enum (however spelled) to rewrite. The \u arm catches
	// escaped key spellings such as "num"; the copy is skipped only
	// when neither shape is present.
	if len(raw) == 0 || (!bytes.Contains(raw, []byte(`"enum"`)) && !bytes.Contains(raw, []byte(`\u`))) {
		return raw, false, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out bytes.Buffer
	changed := false
	if err := copyTruncatingEnums(decoder, &out, &changed, schemaCtxSchema); err != nil {
		return nil, false, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false, fmt.Errorf("tool schema has trailing data")
	}
	if !changed {
		return raw, false, nil
	}
	return json.RawMessage(out.Bytes()), true, nil
}

// schemaContext says what a JSON value in a tool schema is: a schema, a
// literal data value (an enum's values, a default, a const), or a name
// map (properties/$defs/...) whose keys are names and whose values are
// schemas. Only an "enum" key in schema context is the JSON Schema
// keyword; the same spelling as data or as a property name is never
// treated as one.
type schemaContext int

const (
	schemaCtxSchema schemaContext = iota
	schemaCtxNames
	schemaCtxData
)

// schemaDataKeys are schema keywords whose values are literal data, never
// sub-schemas: nothing nested under them is a schema keyword. Shared by
// the enum truncator and the vacuous-bounds rewrite so both preserve
// data payloads identically.
var schemaDataKeys = map[string]struct{}{
	"const":             {},
	"default":           {},
	"examples":          {},
	"example":           {},
	"dependentRequired": {},
	"enum":              {},
}

// schemaNameMapKeys are schema keywords whose value maps names to
// sub-schemas.
var schemaNameMapKeys = map[string]struct{}{
	"properties":        {},
	"patternProperties": {},
	"$defs":             {},
	"definitions":       {},
	"dependentSchemas":  {},
	"dependencies":      {},
}

// schemaChildContext returns the context for a member value under key in a
// context-ctx object. Unknown keys in schema context keep schema context:
// JSON Schema dialects hang sub-schemas off extension keywords, so the
// cost of that coverage is that coincidentally enum/bound-shaped vendor
// data under a custom key is treated as schema.
func schemaChildContext(ctx schemaContext, key string) schemaContext {
	switch ctx {
	case schemaCtxNames:
		return schemaCtxSchema
	case schemaCtxData:
		return schemaCtxData
	default: // schemaCtxSchema
		if _, ok := schemaNameMapKeys[key]; ok {
			return schemaCtxNames
		}
		return schemaCtxSchema
	}
}

// enumOversized reports whether a raw enum member exceeds BOTH limits,
// and the combined character (rune) length of its string values. Counting
// streams raw elements with UseNumber, so a float-overflow element
// (1e400) counts as a value without failing the decode the way an
// []any unmarshal would.
func enumOversized(member json.RawMessage) (bool, int) {
	decoder := json.NewDecoder(bytes.NewReader(member))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return false, 0
	}
	if delim, ok := token.(json.Delim); !ok || delim != '[' {
		return false, 0
	}
	count, combined := 0, 0
	for decoder.More() {
		var elem json.RawMessage
		if err := decoder.Decode(&elem); err != nil {
			return false, 0
		}
		count++
		combined += enumValueStringChars(elem)
	}
	return count > maxEnumValues && combined > maxEnumCombinedChars, combined
}

// copyTruncatingEnums copies one JSON value from decoder to out,
// replacing oversized enum arrays in schema context with their longest
// in-limit prefix. Values in data context and enum arrays under the
// limit are copied from their raw spelling, never re-traversed.
func copyTruncatingEnums(decoder *json.Decoder, out *bytes.Buffer, changed *bool, ctx schemaContext) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch value := token.(type) {
	case json.Delim:
		switch value {
		case '{':
			out.WriteByte('{')
			first := true
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return err
				}
				key, ok := keyToken.(string)
				if !ok {
					return fmt.Errorf("tool schema object key is not a string")
				}
				// Schema keywords whose value is data or an enum array are
				// read raw: an enum under the limit (or a default/const/
				// examples payload) is copied verbatim, so literal objects
				// inside it that carry an "enum" field are never mistaken
				// for schemas.
				if ctx == schemaCtxSchema && (key == "enum" || isSchemaDataKey(key)) {
					var member json.RawMessage
					if err := decoder.Decode(&member); err != nil {
						return err
					}
					if !first {
						out.WriteByte(',')
					}
					first = false
					if key == "enum" {
						if oversized, _ := enumOversized(member); oversized {
							*changed = true
							writeEnumPrefix(out, member)
							continue
						}
					}
					writeJSONString(out, key)
					out.WriteByte(':')
					out.Write(bytes.TrimSpace(member))
					continue
				}
				if !first {
					out.WriteByte(',')
				}
				first = false
				writeJSONString(out, key)
				out.WriteByte(':')
				if err := copyTruncatingEnums(decoder, out, changed, schemaChildContext(ctx, key)); err != nil {
					return err
				}
			}
			if _, err := decoder.Token(); err != nil {
				return err
			}
			out.WriteByte('}')
		case '[':
			out.WriteByte('[')
			first := true
			elemCtx := ctx
			if elemCtx == schemaCtxNames {
				elemCtx = schemaCtxSchema
			}
			for decoder.More() {
				if !first {
					out.WriteByte(',')
				}
				first = false
				if err := copyTruncatingEnums(decoder, out, changed, elemCtx); err != nil {
					return err
				}
			}
			if _, err := decoder.Token(); err != nil {
				return err
			}
			out.WriteByte(']')
		default:
			return fmt.Errorf("tool schema has an unexpected delimiter %q", value)
		}
	case string:
		writeJSONString(out, value)
	case json.Number:
		out.WriteString(value.String())
	case bool:
		if value {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case nil:
		out.WriteString("null")
	default:
		return fmt.Errorf("tool schema has an unexpected token %T", token)
	}
	return nil
}

func isSchemaDataKey(key string) bool {
	_, ok := schemaDataKeys[key]
	return ok
}

// enumValueStringChars returns the character (rune) length of a raw
// enum element when it is a string, else 0.
func enumValueStringChars(elem json.RawMessage) int {
	var s string
	if err := json.Unmarshal(elem, &s); err != nil {
		return 0
	}
	return utf8.RuneCountInString(s)
}

// writeEnumPrefix writes `"enum":[<longest prefix within both limits,
// verbatim>]` for an oversized enum array, preserving each kept value's
// original spelling. The first value is always kept whole, even when it
// alone exceeds the combined limit.
func writeEnumPrefix(out *bytes.Buffer, member json.RawMessage) {
	decoder := json.NewDecoder(bytes.NewReader(member))
	decoder.UseNumber()
	if _, err := decoder.Token(); err != nil { // '['
		return
	}
	writeJSONString(out, "enum")
	out.WriteByte(':')
	out.WriteByte('[')
	first := true
	combined := 0
	kept := 0
	for decoder.More() {
		var elem json.RawMessage
		if err := decoder.Decode(&elem); err != nil {
			return
		}
		if kept >= maxEnumValues {
			break
		}
		n := enumValueStringChars(elem)
		if kept > 0 && combined+n > maxEnumCombinedChars {
			break
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		combined += n
		kept++
		out.Write(bytes.TrimSpace(elem))
	}
	out.WriteByte(']')
}
