package wire

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestFieldUnmarshal(t *testing.T) {
	var f Field[string]
	if err := json.Unmarshal([]byte(`"hello"`), &f); err != nil {
		t.Fatal(err)
	}
	if !f.Present || f.Null || f.Value != "hello" {
		t.Fatalf("value decode = %+v", f)
	}

	var n Field[string]
	if err := json.Unmarshal([]byte(`null`), &n); err != nil {
		t.Fatal(err)
	}
	if !n.Present || !n.Null || n.Value != "" {
		t.Fatalf("null decode = %+v", n)
	}

	// A zero value and an empty value are present but not null.
	var z Field[int]
	if err := json.Unmarshal([]byte(`0`), &z); err != nil {
		t.Fatal(err)
	}
	if !z.Present || z.Null || z.Value != 0 {
		t.Fatalf("zero decode = %+v", z)
	}

	var e Field[string]
	if err := json.Unmarshal([]byte(`""`), &e); err != nil {
		t.Fatal(err)
	}
	if !e.Present || e.Null || e.Value != "" {
		t.Fatalf("empty decode = %+v", e)
	}

	// Absent: never unmarshaled.
	var a Field[string]
	if a.Present || a.Null {
		t.Fatalf("absent field = %+v", a)
	}
}

func TestDecodeRejectsDuplicateKeys(t *testing.T) {
	type nested struct {
		B int `json:"b"`
	}
	type doc struct {
		A int    `json:"a"`
		N nested `json:"n"`
		L []int  `json:"l"`
	}
	cases := map[string]string{
		"top level": `{"a":1,"a":2}`,
		"nested":    `{"n":{"b":1,"b":2}}`,
		"in array":  `{"l":[{"x":1,"x":2}]}`,
		"deep":      `{"n":{"b":1},"n":{"b":2}}`,
	}
	for name, docJSON := range cases {
		t.Run(name, func(t *testing.T) {
			var out doc
			err := Decode([]byte(docJSON), &out)
			var de *DecodeError
			if !errors.As(err, &de) || de.Kind != DecodeDuplicateKey {
				t.Fatalf("err = %v, want DecodeDuplicateKey", err)
			}
		})
	}
}

// Raw schema numbers need not fit float64. Structural checks must still
// inspect every later key and leave the numeric representation unchanged.
func TestDecodeStructuralChecksPreserveLargeNumbers(t *testing.T) {
	for name, decode := range map[string]func([]byte, any) error{"strict": Decode, "tolerant": DecodeTolerant} {
		t.Run(name, func(t *testing.T) {
			type document struct {
				Raw json.RawMessage `json:"raw"`
				ID  string          `json:"id"`
			}
			for _, raw := range []string{`1e10000`, `-1e10000`, `{"const":1e10000}`, `[1e10000,9007199254740993]`} {
				var out document
				if err := decode([]byte(`{"raw":`+raw+`,"id":"ok"}`), &out); err != nil {
					t.Errorf("valid raw number %s rejected: %v", raw, err)
				} else if string(out.Raw) != raw || out.ID != "ok" {
					t.Errorf("raw number or following field changed: %+v", out)
				}
			}
			for _, raw := range []string{
				`{"raw":{"const":1e10000,"title":"a","title":"b"},"id":"ok"}`,
				`{"raw":[1e10000,{"title":"a","title":"b"}],"id":"ok"}`,
				`{"raw":1e10000,"id":"a","id":"b"}`,
			} {
				var out document
				err := decode([]byte(raw), &out)
				var malformed *DecodeError
				if !errors.As(err, &malformed) || malformed.Kind != DecodeDuplicateKey {
					t.Errorf("duplicate after a large number: error=%T: %v", err, err)
				}
			}
			var out document
			err := decode([]byte(`{"raw":{"const":1e10000},"id":null}`), &out)
			var malformed *DecodeError
			if !errors.As(err, &malformed) || malformed.Kind != DecodeIllegalNull || malformed.Path != ".id" {
				t.Errorf("null after a large number: error=%T: %v", err, err)
			}
		})
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	type doc struct {
		A int `json:"a"`
	}
	var out doc
	err := Decode([]byte(`{"a":1,"b":2}`), &out)
	var de *DecodeError
	if !errors.As(err, &de) || de.Kind != DecodeUnknownField {
		t.Fatalf("err = %v, want DecodeUnknownField", err)
	}
}

func TestDecodeRejectsTrailingValues(t *testing.T) {
	type doc struct {
		A int `json:"a"`
	}
	var out doc
	err := Decode([]byte(`{"a":1} {"b":2}`), &out)
	var de *DecodeError
	if !errors.As(err, &de) || de.Kind != DecodeTrailingValue {
		t.Fatalf("err = %v, want DecodeTrailingValue", err)
	}
}

func TestDecodeRejectsMalformed(t *testing.T) {
	type doc struct {
		A int `json:"a"`
	}
	for _, bad := range []string{``, `{`, `{"a":}`, `{"a":1`, `not json`} {
		var out doc
		err := Decode([]byte(bad), &out)
		var de *DecodeError
		if !errors.As(err, &de) || de.Kind != DecodeMalformed {
			t.Fatalf("decode %q: err = %v, want DecodeMalformed", bad, err)
		}
	}
}

type nullTestOuter struct {
	ID        string            `json:"id"`
	Ptr       *string           `json:"ptr"`
	Slice     []string          `json:"slice"`
	Map       map[string]string `json:"map"`
	Raw       json.RawMessage   `json:"raw"`
	Field     Field[string]     `json:"field"`
	Any       any               `json:"any"`
	Embedded  nullTestInner     `json:"embedded"`
	PtrStruct *nullTestInner    `json:"ptr_struct"`
	Arr       [2]string         `json:"arr"`
}

type nullTestInner struct {
	Text string `json:"text"`
}

func TestDecodeRejectsIllegalNulls(t *testing.T) {
	cases := map[string]struct {
		wire string
		path string
	}{
		"plain string":  {`{"id":null}`, ".id"},
		"nested struct": {`{"embedded":{"text":null}}`, ".embedded.text"},
		"array element": {`{"arr":[null,null]}`, ".arr[]"},
		"struct value":  {`{"embedded":null}`, ".embedded"},
		"slice element": {`{"slice":[null]}`, ".slice[]"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var out nullTestOuter
			err := Decode([]byte(c.wire), &out)
			var de *DecodeError
			if !errors.As(err, &de) || de.Kind != DecodeIllegalNull {
				t.Fatalf("err = %v, want DecodeIllegalNull", err)
			}
			if c.path != "" && de.Path != c.path {
				t.Fatalf("path = %q, want %q", de.Path, c.path)
			}
		})
	}
}

func TestDecodeAcceptsLegalNulls(t *testing.T) {
	wire := `{"id":"x","ptr":null,"slice":null,"map":null,"raw":null,"field":null,"any":null,"embedded":{"text":"t"},"ptr_struct":null,"arr":["a","b"]}`
	var out nullTestOuter
	if err := Decode([]byte(wire), &out); err != nil {
		t.Fatalf("legal nulls rejected: %v", err)
	}
	if out.ID != "x" || out.Ptr != nil || out.Slice != nil || out.Map != nil ||
		string(out.Raw) != "null" || !out.Field.Present || !out.Field.Null ||
		out.Any != nil || out.PtrStruct != nil || out.Arr != [2]string{"a", "b"} {
		t.Fatalf("decode = %+v", out)
	}
}

// TestDecodeNullPathIntoNestedPointer verifies a null inside a pointer
// target is still checked: the walk descends allocated pointer values.
func TestDecodeNullPathIntoNestedPointer(t *testing.T) {
	type doc struct {
		Inner *nullTestInner `json:"inner"`
	}
	var out doc
	err := Decode([]byte(`{"inner":{"text":null}}`), &out)
	var de *DecodeError
	if !errors.As(err, &de) || de.Kind != DecodeIllegalNull {
		t.Fatalf("err = %v, want DecodeIllegalNull", err)
	}
}

// customUnmarshalerUnion is a union type that owns its own decoding.
type customUnmarshalerUnion struct {
	Raw json.RawMessage `json:"-"`
}

func (u *customUnmarshalerUnion) UnmarshalJSON(data []byte) error {
	u.Raw = append(u.Raw[:0], data...)
	return nil
}

// TestDecodeNestedCustomUnmarshalerSkipsNulls verifies a custom unmarshaler
// (a union type) owns its own subtree: nulls inside it are the contract's
// decision, never the decoder's.
func TestDecodeNestedCustomUnmarshalerSkipsNulls(t *testing.T) {
	type doc struct {
		U customUnmarshalerUnion `json:"u"`
	}
	var out doc
	if err := Decode([]byte(`{"u":{"x":null}}`), &out); err != nil {
		t.Fatalf("custom unmarshaler subtree rejected: %v", err)
	}
	if !strings.Contains(string(out.U.Raw), "null") {
		t.Fatalf("raw = %s", out.U.Raw)
	}
}

func TestDecodeSuccess(t *testing.T) {
	type doc struct {
		ID    string   `json:"id"`
		Count int      `json:"count"`
		Score float64  `json:"score"`
		Tags  []string `json:"tags"`
	}
	wire := `{"id":"x","count":0,"score":1.5,"tags":[]}`
	var out doc
	if err := Decode([]byte(wire), &out); err != nil {
		t.Fatal(err)
	}
	if out.ID != "x" || out.Count != 0 || out.Score != 1.5 || out.Tags == nil {
		t.Fatalf("decode = %+v", out)
	}
}

func TestJSONObject(t *testing.T) {
	obj, err := JSONObject(`{"a":1,"b":{"c":[1,2]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(obj) != 2 || string(obj["b"]) != `{"c":[1,2]}` {
		t.Fatalf("obj = %v", obj)
	}
	for _, bad := range []string{``, `null`, `[]`, `"x"`, `1`, `true`, `false`, `{`, `{"a":1} x`, `{"a":1} {"b":2}`} {
		if _, err := JSONObject(bad); err == nil {
			t.Fatalf("JSONObject(%q) accepted", bad)
		}
	}

	// Duplicate keys must be accepted and resolved via last-key-wins per RFC 8259
	// (tool arguments and payload-level JSON schemas emitted by LLMs or client harnesses).
	dupObj, err := JSONObject(`{"max_output_tokens":100,"max_output_tokens":200,"extra":"val"}`)
	if err != nil {
		t.Fatalf("JSONObject with duplicate keys rejected: %v", err)
	}
	if len(dupObj) != 2 {
		t.Fatalf("expected 2 keys, got %d: %v", len(dupObj), dupObj)
	}
	if string(dupObj["max_output_tokens"]) != "200" {
		t.Fatalf("expected last-key-wins 200, got %s", string(dupObj["max_output_tokens"]))
	}
	if string(dupObj["extra"]) != `"val"` {
		t.Fatalf("expected extra val, got %s", string(dupObj["extra"]))
	}
}

// TestDecodeTolerant proves the tolerant decode used for the UPSTREAM
// provider response envelope skips unknown fields (a subject-to-change
// contract) while still rejecting duplicate keys, illegal nulls, trailing
// values, and malformed syntax.
func TestDecodeTolerant(t *testing.T) {
	type target struct {
		Model string `json:"model"`
	}

	// An unknown field is tolerated.
	var v target
	if err := DecodeTolerant([]byte(`{"model":"m","provider_meta":1}`), &v); err != nil {
		t.Fatalf("DecodeTolerant rejected an unknown field: %v", err)
	}
	if v.Model != "m" {
		t.Fatalf("model = %q, want m", v.Model)
	}

	// Unknown-field values of object/array/null shape are skipped wholesale
	// (the null walk recurses only into modeled fields); the decode must not
	// desync or reject a nested illegal null inside an unknown value.
	for _, body := range []string{
		`{"model":"m","provider_meta":{"a":1}}`,
		`{"model":"m","provider_meta":{"a":null}}`,
		`{"model":"m","provider_meta":[1,2,3]}`,
		`{"model":"m","provider_meta":[null]}`,
		`{"model":"m","provider_meta":null}`,
	} {
		var v target
		if err := DecodeTolerant([]byte(body), &v); err != nil {
			t.Fatalf("DecodeTolerant rejected an unknown field with nested shape %s: %v", body, err)
		}
		if v.Model != "m" {
			t.Fatalf("model = %q, want m", v.Model)
		}
	}

	// The strict decoder still rejects an unknown object field.
	var s target
	if err := Decode([]byte(`{"model":"m","provider_meta":{"a":1}}`), &s); err == nil {
		t.Fatal("Decode accepted an unknown object field; want rejection")
	}

	// The malformed-wire rejections are preserved.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"duplicate_key", `{"model":"m","model":"n"}`},
		{"illegal_null", `{"model":null}`},
		{"trailing_value", `{"model":"m"} {"x":1}`},
		{"malformed", `{"model":"m",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v target
			if err := DecodeTolerant([]byte(tc.body), &v); err == nil {
				t.Fatalf("DecodeTolerant(%s) accepted malformed wire", tc.name)
			}
		})
	}
}

func TestDecodeErrorString(t *testing.T) {
	e := &DecodeError{Kind: DecodeIllegalNull, Path: ".a", Message: "null is not allowed for string"}
	if !strings.Contains(e.Error(), "illegal_null") || !strings.Contains(e.Error(), ".a") {
		t.Fatalf("Error() = %q", e.Error())
	}
	if DecodeMalformed.String() != "malformed" || DecodeUnknownField.String() != "unknown_field" {
		t.Fatal("kind strings drifted")
	}
}

func TestUnsupportedTypeError(t *testing.T) {
	e := &UnsupportedTypeError{Protocol: "responses", Path: "stream[].type", Type: "bogus"}
	if !strings.Contains(e.Error(), "bogus") || !strings.Contains(e.Error(), "responses") {
		t.Fatalf("Error() = %q", e.Error())
	}
}

func TestHelperDetectorWireObject(t *testing.T) {
	var absent Field[string]
	if !absent.IsZero() {
		t.Fatal("absent field must be zero for omitempty")
	}
	absent.Present = true
	if absent.IsZero() {
		t.Fatal("present field must not be zero")
	}
	if got := string(TrimSpace([]byte(" \n\t{}\r "))); got != "{}" {
		t.Fatalf("TrimSpace = %q", got)
	}
}

func TestHelperDetectorWireObjectFull(t *testing.T) {
	// Field.MarshalJSON renders the value, not the presence flag.
	f := Field[string]{Value: "hello", Present: true}
	out, err := f.MarshalJSON()
	if err != nil || string(out) != `"hello"` {
		t.Fatalf("Field.MarshalJSON = %s %v", out, err)
	}
	// walkToken returns decoder tokens in order.
	dec := json.NewDecoder(strings.NewReader(`{"a":1}`))
	tok, err := walkToken(dec)
	if err != nil || tok != json.Delim('{') {
		t.Fatalf("walkToken = %v %v", tok, err)
	}
	tok, err = walkToken(dec)
	if err != nil || tok != "a" {
		t.Fatalf("walkToken key = %v %v", tok, err)
	}
}
