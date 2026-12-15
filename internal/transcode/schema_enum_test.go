package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestEnumTruncationUsesWholeSchemaPolarity(t *testing.T) {
	values := longEnumVals(300, 100)
	large := `{"enum":[` + strings.Join(values, ",") + `]}`
	for _, tc := range []struct {
		name, schema string
		unsafe       bool
	}{
		{"not", `{"not":` + large + `}`, true},
		{"oneOf", `{"oneOf":[` + large + `,{"const":` + values[299] + `}]}`, true},
		{"if predicate", `{"if":` + large + `,"then":false,"else":true}`, true},
		{"contains upper count", `{"type":"array","contains":` + large + `,"minContains":0,"maxContains":0}`, true},
		{"negative definition", `{"not":{"$ref":"#/$defs/E"},"$defs":{"E":` + large + `}}`, true},
		{"shared definition", `{"anyOf":[{"$ref":"#/$defs/E"},{"not":{"$ref":"#/$defs/E"}}],"$defs":{"E":` + large + `}}`, true},
		{"indirect negative reference", `{"not":{"$ref":"#/$defs/A"},"$defs":{"A":{"$ref":"#/$defs/E"},"E":` + large + `}}`, true},
		{"double negation", `{"not":{"not":` + large + `}}`, false},
		{"positive reference", `{"$ref":"#/$defs/E","$defs":{"E":` + large + `}}`, false},
		{"percent-escaped reference", `{"not":{"$ref":"#%2F%24defs%2FE"},"$defs":{"E":` + large + `}}`, true},
		{"pointer-escaped reference", `{"not":{"$ref":"#/$defs/a~1b~0c"},"$defs":{"a/b~c":` + large + `}}`, true},
		{"anchor reference", `{"not":{"$ref":"#E"},"$defs":{"E":{"$anchor":"E","allOf":[` + large + `]}}}`, true},
		{"static reference to dynamic anchor", `{"not":{"$ref":"#E"},"$defs":{"E":{"$dynamicAnchor":"E","allOf":[` + large + `]}}}`, true},
		{"unrelated not", `{"properties":{"choice":` + large + `,"other":{"not":{"const":"forbidden"}}}}`, false},
		{"unrelated oneOf", `{"properties":{"choice":` + large + `,"other":{"oneOf":[{"type":"string"},{"type":"number"}]}}}`, false},
		{"then branch", `{"if":{"type":"string"},"then":` + large + `}`, false},
		{"else branch", `{"if":{"type":"number"},"else":` + large + `}`, false},
		{"contains minimum only", `{"type":"array","contains":` + large + `}`, false},
		{"anyOf", `{"anyOf":[` + large + `,{"type":"number"}]}`, false},
		{"unrelated resource id", `{"$ref":"#/$defs/E","$defs":{"E":` + large + `,"unused":{"$id":"other.json","type":"number"}}}`, false},
		{"unreferenced external definition", `{"properties":{"choice":` + large + `},"$defs":{"unused":{"$ref":"external.json"}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(tc.schema)
			out, changed, err := truncateOversizedEnums(raw)
			if tc.unsafe {
				var unsafe *UnsafeEnumTruncationError
				if !errors.As(err, &unsafe) || changed || string(out) != tc.schema {
					t.Fatalf("unsafe narrowing must refuse atomically: changed=%v error=%v", changed, err)
				}
				if unsafe.Path == "" || unsafe.Reason == "" {
					t.Fatalf("refusal must identify the schema location and reason: %+v", unsafe)
				}
				return
			}
			if err != nil || !changed {
				t.Fatalf("safe narrowing refused: changed=%v error=%v", changed, err)
			}
			want := strings.ReplaceAll(tc.schema, large, `{"enum":[`+strings.Join(values[:250], ",")+`]}`)
			if string(out) != want {
				t.Fatal("safe rewrite changed bytes beyond the enum suffix")
			}
		})
	}
}

func TestEnumTruncationHonorsDeclaredSchemaDialect(t *testing.T) {
	large := `{"enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}`
	for _, dialect := range []string{
		"http://json-schema.org/draft-04/schema#", "http://json-schema.org/draft-06/schema#",
		"http://json-schema.org/draft-07/schema#", "https://json-schema.org/draft/2019-09/schema",
		"https://json-schema.org/draft/2020-12/schema",
	} {
		t.Run(dialect, func(t *testing.T) {
			schema := `{"$schema":"` + dialect + `","properties":{"choice":` + large + `}}`
			_, changed, err := truncateOversizedEnums(json.RawMessage(schema))
			if err != nil || !changed {
				t.Fatalf("supported declared dialect: changed=%v error=%v", changed, err)
			}
		})
	}
	for _, tc := range []struct{ name, schema string }{
		{"draft3 disallow", `{"$schema":"http://json-schema.org/draft-03/schema#","properties":{"choice":{"disallow":[{"$ref":"#/definitions/E"}]}},"definitions":{"E":` + large + `}}`},
		{"custom dialect", `{"$schema":"https://example.com/my-schema","properties":{"choice":` + large + `}}`},
		{"relative dialect", `{"$schema":"json-schema.org/draft-04/schema","properties":{"choice":` + large + `}}`},
		{"nested dialect", `{"properties":{"choice":{"$id":"other.json","$schema":"http://json-schema.org/draft-03/schema#","properties":{"v":{"disallow":[{"$ref":"#/definitions/E"}]}},"definitions":{"E":` + large + `}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := truncateOversizedEnums(json.RawMessage(tc.schema))
			var unsafe *UnsafeEnumTruncationError
			if !errors.As(err, &unsafe) || changed || string(out) != tc.schema {
				t.Fatalf("unsupported dialect must refuse atomically: changed=%v error=%v", changed, err)
			}
			small := strings.ReplaceAll(tc.schema, large, `{"enum":["small"]}`)
			out, changed, err = truncateOversizedEnums(json.RawMessage(small))
			if err != nil || changed || string(out) != small {
				t.Fatalf("no rewrite must pass unchanged: changed=%v error=%v", changed, err)
			}
		})
	}
}

func TestEnumTruncationResolvesAnchorsInTheirDialect(t *testing.T) {
	values := longEnumVals(300, 100)
	large := `{"enum":[` + strings.Join(values, ",") + `]}`
	for _, dialect := range []struct{ name, uri, id string }{
		{"draft04", "http://json-schema.org/draft-04/schema#", "id"},
		{"draft06", "http://json-schema.org/draft-06/schema#", "$id"},
		{"draft07", "http://json-schema.org/draft-07/schema#", "$id"},
	} {
		for _, keyword := range []string{"$anchor", "$dynamicAnchor"} {
			t.Run(dialect.name+"/"+keyword, func(t *testing.T) {
				// The legacy identifier resolves E; the modern keyword on F
				// is ignored. Treating F as E hides the enum's negative use.
				schema := `{"$schema":"` + dialect.uri + `","not":{"$ref":"#E"},"definitions":{"E":{"` + dialect.id + `":"#E","allOf":[` + large + `]},"F":{"` + keyword + `":"E","type":"number"}}}`
				out, changed, err := truncateOversizedEnums(json.RawMessage(schema))
				var unsafe *UnsafeEnumTruncationError
				if !errors.As(err, &unsafe) || changed || string(out) != schema {
					t.Fatalf("legacy reference must refuse atomically: changed=%v error=%v", changed, err)
				}
				small := strings.Replace(schema, large, `{"enum":["small"]}`, 1)
				out, changed, err = truncateOversizedEnums(json.RawMessage(small))
				if err != nil || changed || string(out) != small {
					t.Fatalf("no rewrite must pass unchanged: changed=%v error=%v", changed, err)
				}
			})
		}
	}
	for _, tc := range []struct {
		name, schema string
		unsafe       bool
	}{
		{"2019 anchor", `{"$schema":"https://json-schema.org/draft/2019-09/schema","$ref":"#E","$defs":{"E":{"$anchor":"E","allOf":[` + large + `]}}}`, false},
		{"2019 ignores dynamic anchor collision", `{"$schema":"https://json-schema.org/draft/2019-09/schema","$ref":"#E","$defs":{"E":{"$anchor":"E","allOf":[` + large + `]},"F":{"$dynamicAnchor":"E","type":"number"}}}`, false},
		{"2019 dynamic anchor is unresolved", `{"$schema":"https://json-schema.org/draft/2019-09/schema","$ref":"#E","$defs":{"E":{"$dynamicAnchor":"E","allOf":[` + large + `]}}}`, true},
		{"2020 dynamic anchor", `{"$schema":"https://json-schema.org/draft/2020-12/schema","$ref":"#E","$defs":{"E":{"$dynamicAnchor":"E","allOf":[` + large + `]}}}`, false},
		{"nested dialect cannot activate anchor", `{"$schema":"http://json-schema.org/draft-07/schema#","not":{"$ref":"#E"},"definitions":{"E":{"$id":"#E","allOf":[` + large + `]},"F":{"$schema":"https://json-schema.org/draft/2020-12/schema","$anchor":"E","type":"number"}}}`, true},
		{"declared legacy fragment beats modern anchor", `{"$schema":"http://json-schema.org/draft-07/schema#","not":{"$ref":"#E"},"definitions":{"E":{"$id":"#E","allOf":[` + large + `]},"F":{"$anchor":"E","type":"number"}}}`, true},
		{"undeclared fragment binds anchor and refuses", `{"not":{"$ref":"#E"},"definitions":{"E":{"$id":"#E","allOf":[` + large + `]},"F":{"$anchor":"E","type":"number"}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := truncateOversizedEnums(json.RawMessage(tc.schema))
			if tc.unsafe {
				var unsafe *UnsafeEnumTruncationError
				if !errors.As(err, &unsafe) || changed || string(out) != tc.schema {
					t.Fatalf("unresolved reference must refuse atomically: changed=%v error=%v", changed, err)
				}
				return
			}
			want := strings.Replace(tc.schema, large, `{"enum":[`+strings.Join(values[:250], ",")+`]}`, 1)
			if err != nil || !changed || string(out) != want {
				t.Fatalf("valid anchor must retain the exact enum prefix: changed=%v error=%v", changed, err)
			}
		})
	}
}

func TestEnumTruncationReferenceBoundariesAndCycles(t *testing.T) {
	large := `{"enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}`
	for _, tc := range []struct {
		name, schema string
		unsafe       bool
	}{
		{"external", `{"$ref":"external.json","allOf":[` + large + `]}`, true},
		{"dynamic", `{"$dynamicRef":"#E","$defs":{"E":{"$dynamicAnchor":"E","allOf":[` + large + `]}}}`, true},
		{"recursive", `{"$recursiveRef":"#","allOf":[` + large + `]}`, true},
		{"nested resource", `{"$ref":"#/$defs/E","$defs":{"E":{"$id":"other.json","$ref":"#","allOf":[` + large + `]}}}`, true},
		{"pointer into unsupported resource dialect", `{"$ref":"#/$defs/resource/properties/value","$defs":{"resource":{"$id":"other.json","$schema":"http://json-schema.org/draft-03/schema#","properties":{"value":` + large + `}}}}`, true},
		{"pointer inherits supported resource dialect", `{"$ref":"#/$defs/resource/properties/value","$defs":{"resource":{"$id":"other.json","$schema":"https://json-schema.org/draft/2020-12/schema","properties":{"value":` + large + `}}}}`, false},
		{"reference into annotation", `{"$ref":"#/default","default":{},"allOf":[` + large + `]}`, true},
		{"positive cycle", `{"anyOf":[` + large + `,{"$ref":"#"}]}`, false},
		{"empty reference cycle", `{"anyOf":[` + large + `,{"$ref":""}]}`, false},
		{"negative cycle", `{"anyOf":[` + large + `,{"not":{"$ref":"#"}}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := truncateOversizedEnums(json.RawMessage(tc.schema))
			var unsafe *UnsafeEnumTruncationError
			if tc.unsafe {
				if !errors.As(err, &unsafe) || changed || string(out) != tc.schema {
					t.Fatalf("want atomic reference refusal, got changed=%v error=%v", changed, err)
				}
			} else if err != nil || !changed {
				t.Fatalf("positive recursion must terminate and truncate: changed=%v error=%v", changed, err)
			}
			withoutEdit := strings.ReplaceAll(tc.schema, large, `{"enum":["small"]}`)
			out, changed, err = truncateOversizedEnums(json.RawMessage(withoutEdit))
			if err != nil || changed || string(out) != withoutEdit {
				t.Fatalf("a schema needing no rewrite must pass unchanged: changed=%v error=%v", changed, err)
			}
		})
	}
}

func TestEnumTruncationPreservesDataAndUntouchedBytes(t *testing.T) {
	values := longEnumVals(300, 100)
	array := `[` + strings.Join(values, ",") + `]`
	for _, key := range []string{"default", "const", "examples", "example", "x-metadata"} {
		t.Run(key, func(t *testing.T) {
			payload := `{ "enum" : ` + array + `, "not" : {"$ref":"external.json"} }`
			if key == "examples" {
				payload = "[" + payload + "]"
			}
			schema := `{ "type" : "object", "` + key + `" : ` + payload + `, "properties" : { "choice" : {"en\u0075m": ` + array + `, "description": "keep <>& \\u0041", "maximum": 1.00e+10} } }`
			out, changed, err := truncateOversizedEnums(json.RawMessage(schema))
			if err != nil || !changed {
				t.Fatalf("changed=%v error=%v", changed, err)
			}
			want := strings.Replace(schema, `"en\u0075m": `+array, `"en\u0075m": [`+strings.Join(values[:250], ",")+`]`, 1)
			if string(out) != want {
				t.Fatal("literal data, extension data or untouched schema bytes changed")
			}
		})
	}
}

func TestEnumTruncationKeepsLongestValidPrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		kept   int
	}{
		{"count condition", longEnumVals(300, 100), 250},
		{"length condition", longEnumVals(400, 40), 375},
		{"large first value", append([]string{`"` + strings.Repeat("z", 16000) + `"`}, longEnumVals(250, 100)...), 250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := `{"enum":[` + strings.Join(tc.values, ",") + `]}`
			out, changed, err := truncateOversizedEnums(json.RawMessage(schema))
			want := `{"enum":[` + strings.Join(tc.values[:tc.kept], ",") + `]}`
			if err != nil || !changed || string(out) != want {
				t.Fatalf("expected longest valid prefix of %d values: changed=%v error=%v", tc.kept, changed, err)
			}
		})
	}
}

// longEnumVals builds n string enum literals of contentLen characters each
// (plus quotes), the shape that trips BOTH arms of the upstream limit.
func longEnumVals(n, contentLen int) []string {
	vals := make([]string, n)
	for i := range vals {
		s := strconv.Itoa(i)
		if len(s) < contentLen {
			s += strings.Repeat("x", contentLen-len(s))
		}
		vals[i] = `"` + s + `"`
	}
	return vals
}

func TestTruncateOversizedEnums(t *testing.T) {
	// Under both limits: byte-identical, unchanged.
	small := json.RawMessage(`{"type":"object","properties":{"c":{"type":"string","enum":["a","b"]}}}`)
	if got, changed, err := truncateOversizedEnums(small); err != nil || changed || string(got) != string(small) {
		t.Fatalf("small enum: got %s changed=%v err=%v, want byte-identical", got, changed, err)
	}

	// Exactly 250 values: under the count arm, combined length small.
	vals := make([]string, 250)
	for i := range vals {
		vals[i] = `"v` + strings.Repeat("x", i%3) + `"`
	}
	exact := json.RawMessage(`{"type":"string","enum":[` + strings.Join(vals, ",") + `]}`)
	if got, changed, err := truncateOversizedEnums(exact); err != nil || changed || string(got) != string(exact) {
		t.Fatalf("250 values: changed=%v err=%v", changed, err)
	}

	// 251 SHORT values: over the count arm only. The documented rule is
	// a conjunction (both arms), so this enum is valid and must pass
	// through byte-identical — truncating it would delete allowed values
	// for no upstream reason.
	vals = append(vals, `"dropped"`)
	overCount := json.RawMessage(`{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(vals, ",") + `]},"description":"keep me"}}`)
	if got, changed, err := truncateOversizedEnums(overCount); err != nil || changed || string(got) != string(overCount) {
		t.Fatalf("251 short values: got changed=%v err=%v, want byte-identical", changed, err)
	}

	// 300 values of 100 characters each: trips BOTH arms (300 > 250 and
	// 30000 > 15000). Truncation keeps the longest prefix satisfying the conjunction: 250 values. The
	// character condition applies only above that count.
	longVals := longEnumVals(300, 100)
	both := json.RawMessage(`{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(longVals, ",") + `]},"description":"keep me"}}`)
	got, changed, err := truncateOversizedEnums(both)
	if err != nil || !changed {
		t.Fatalf("both arms exceeded: changed=%v err=%v", changed, err)
	}
	want := `{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(longVals[:250], ",") + `]},"description":"keep me"}}`
	if string(got) != want {
		t.Fatalf("both arms exceeded:\n got %s\nwant %s", got, want)
	}
	if strings.Contains(string(got), longVals[299]) {
		t.Fatalf("truncated enum must not contain dropped value")
	}

	// Combined length over 15000 characters with few values: over the length
	// arm only, so valid under the conjunction and left byte-identical.
	long := `"` + strings.Repeat("é", 8000) + `"`
	byLen := json.RawMessage(`{"enum":[` + long + `,"x"]}`)
	if got, changed, err := truncateOversizedEnums(byLen); err != nil || changed || string(got) != string(byLen) {
		t.Fatalf("long-only enum: changed=%v err=%v, want byte-identical", changed, err)
	}

	// 15000 characters exactly with 2 values: under the limit, unchanged.
	exactLen := `"` + strings.Repeat("z", 14999) + `"`
	atLimit := json.RawMessage(`{"enum":[` + exactLen + `,"x"]}`)
	if got, changed, err := truncateOversizedEnums(atLimit); err != nil || changed || string(got) != string(atLimit) {
		t.Fatalf("at-limit enum: changed=%v err=%v", changed, err)
	}

	// A single string value longer than the combined limit trips only
	// the length arm: left whole and unchanged (shortening it would
	// change the value, not just the constraint's breadth).
	huge := `"` + strings.Repeat("z", 16000) + `"`
	hugeEnum := json.RawMessage(`{"enum":[` + huge + `]}`)
	if got, changed, err := truncateOversizedEnums(hugeEnum); err != nil || changed || string(got) != string(hugeEnum) {
		t.Fatalf("single huge value: changed=%v err=%v, want byte-identical", changed, err)
	}

	// The combined limit is counted in characters (runes), not bytes:
	// 300 values of 50 two-byte runes are exactly 15000 characters, so
	// the enum is valid and must pass through byte-identical.
	runeVals := make([]string, 300)
	for i := range runeVals {
		runeVals[i] = `"` + strings.Repeat("é", 50) + `"`
	}
	runeExact := json.RawMessage(`{"enum":[` + strings.Join(runeVals, ",") + `]}`)
	if got, changed, err := truncateOversizedEnums(runeExact); err != nil || changed || string(got) != string(runeExact) {
		t.Fatalf("15000-rune enum: changed=%v err=%v, want byte-identical", changed, err)
	}
	// 300 values of 100 runes (30000 characters) trip both arms: cut to
	// the longest valid prefix (250 values; the count condition is false).
	for i := range runeVals {
		runeVals[i] = `"` + strings.Repeat("é", 100) + `"`
	}
	runeOver := json.RawMessage(`{"enum":[` + strings.Join(runeVals, ",") + `]}`)
	got, changed, err = truncateOversizedEnums(runeOver)
	if err != nil || !changed {
		t.Fatalf("30000-rune enum: changed=%v err=%v", changed, err)
	}
	if want := `{"enum":[` + strings.Join(runeVals[:250], ",") + `]}`; string(got) != want {
		t.Fatalf("30000-rune enum truncation:\n got %s\nwant %s", got, want)
	}

	// A triggering enum whose first value alone exceeds the character
	// limit still retains the first 250 values whole: the count arm
	// is false, so the conjunction the upstream enforces cannot trip.
	firstHuge := json.RawMessage(`{"enum":[` + huge + `,` + strings.Join(longEnumVals(299, 100), ",") + `]}`)
	got, changed, err = truncateOversizedEnums(firstHuge)
	if err != nil || !changed {
		t.Fatalf("first-huge triggering enum: changed=%v err=%v", changed, err)
	}
	if want := `{"enum":[` + huge + `,` + strings.Join(longEnumVals(299, 100)[:249], ",") + `]}`; string(got) != want {
		t.Fatalf("first-huge triggering enum: got %s…, want the first 250 values kept whole", string(got)[:80])
	}

	// A float-overflow element (1e400) counts as a value without
	// defeating the oversize count: append it to a both-arms enum.
	overflowVals := append(longEnumVals(300, 100), "1e400")
	overflowEnum := json.RawMessage(`{"enum":[` + strings.Join(overflowVals, ",") + `]}`)
	got, changed, err = truncateOversizedEnums(overflowEnum)
	if err != nil || !changed {
		t.Fatalf("overflow-element enum: changed=%v err=%v, want truncation", changed, err)
	}
	if want := `{"enum":[` + strings.Join(longEnumVals(300, 100)[:250], ",") + `]}`; string(got) != want {
		t.Fatalf("overflow-element enum truncation mismatch")
	}

	// An escaped "enum" key spelling does not bypass truncation.
	escaped := json.RawMessage(`{"\u0065num":[` + strings.Join(longEnumVals(300, 100), ",") + `]}`)
	got, changed, err = truncateOversizedEnums(escaped)
	if err != nil || !changed {
		t.Fatalf("escaped enum key: changed=%v err=%v, want truncation", changed, err)
	}
	if !strings.Contains(string(got), `\u0065num`) {
		t.Fatalf("escaped enum key spelling must be preserved: %s", got)
	}

	// Non-string enum values count toward the count arm but contribute
	// no combined string length, so 251 numerics never trip both arms.
	nums := make([]string, 251)
	for i := range nums {
		nums[i] = "1"
	}
	numEnum := json.RawMessage(`{"enum":[` + strings.Join(nums, ",") + `]}`)
	if got, changed, err := truncateOversizedEnums(numEnum); err != nil || changed || string(got) != string(numEnum) {
		t.Fatalf("251 numeric values: changed=%v err=%v, want byte-identical", changed, err)
	}

	// An "enum" key that is not an array is data, not an enum: kept verbatim.
	notArray := json.RawMessage(`{"default":{"enum":"not-an-array"}}`)
	if got, changed, err := truncateOversizedEnums(notArray); err != nil || changed || string(got) != string(notArray) {
		t.Fatalf("non-array enum member: got %s changed=%v err=%v", got, changed, err)
	}

	// "enum" arrays inside data payloads (default, const) are literal
	// data, not schema keywords, even when oversized: byte-identical.
	bigArray := `[` + strings.Join(longVals, ",") + `]`
	for _, dataKey := range []string{"default", "const"} {
		payload := json.RawMessage(`{"type":"object","properties":{"c":{"` + dataKey + `":{"enum":` + bigArray + `}}}}`)
		if got, changed, err := truncateOversizedEnums(payload); err != nil || changed || string(got) != string(payload) {
			t.Fatalf("%s payload enum array: changed=%v err=%v, want byte-identical", dataKey, changed, err)
		}
	}

	// Literal object values inside a real enum array are data: an
	// "enum" field on such an object is never truncated.
	literal := json.RawMessage(`{"type":"object","properties":{"c":{"enum":[{"enum":` + bigArray + `}]}}}`)
	if got, changed, err := truncateOversizedEnums(literal); err != nil || changed || string(got) != string(literal) {
		t.Fatalf("literal enum object value: changed=%v err=%v, want byte-identical", changed, err)
	}

	// Nested oversized enums (inside properties, items, anyOf, $defs)
	// are all rewritten; enums elsewhere in the document are untouched
	// when small.
	nested := json.RawMessage(`{"type":"object","properties":{"a":{"enum":[` + strings.Join(longVals, ",") + `]},"b":{"type":"array","items":{"enum":["x","y"]}}},"$defs":{"E":{"enum":[` + strings.Join(longVals, ",") + `]}}}`)
	got, changed, err = truncateOversizedEnums(nested)
	if err != nil || !changed {
		t.Fatalf("nested: changed=%v err=%v", changed, err)
	}
	if strings.Contains(string(got), longVals[299]) {
		t.Fatalf("nested: dropped value must be gone: %s", got)
	}
	if strings.Count(string(got), `"enum":[`+strings.Join(longVals[:250], ",")) != 2 {
		t.Fatalf("nested: both oversized enums must keep exactly the in-limit prefix: %s", got)
	}
	if !strings.Contains(string(got), `"items":{"enum":["x","y"]}`) {
		t.Fatalf("nested: small enum must be verbatim: %s", got)
	}

	// A property NAMED "enum" whose value is a sub-schema object: the
	// inner oversized enum is truncated too (name-map values are
	// schemas regardless of the name).
	named := json.RawMessage(`{"type":"object","properties":{"enum":{"type":"object","properties":{"x":{"enum":[` + strings.Join(longVals, ",") + `]}}}}}`)
	got, changed, err = truncateOversizedEnums(named)
	if err != nil || !changed {
		t.Fatalf("enum-named property: changed=%v err=%v", changed, err)
	}
	if strings.Contains(string(got), longVals[299]) {
		t.Fatalf("enum-named property: inner dropped value must be gone: %s", got)
	}

	// No enum anywhere: byte-identical fast path.
	noEnum := json.RawMessage(`{"type":"object","properties":{"n":{"type":"number"}}}`)
	if got, changed, err := truncateOversizedEnums(noEnum); err != nil || changed || string(got) != string(noEnum) {
		t.Fatalf("no enum: got %s changed=%v err=%v", got, changed, err)
	}

	// Trailing data is an error.
	if _, _, err := truncateOversizedEnums(json.RawMessage(`{"enum":["a"]} {}`)); err == nil {
		t.Fatal("trailing data must be an error")
	}
}

func TestRenderChatRequestTruncatesOversizedToolEnum(t *testing.T) {
	// 300 values of 100 characters each trip BOTH arms of the limit.
	vals := longEnumVals(300, 100)
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(vals, ",") + `]}},"required":["choice"],"additionalProperties":false}`
	request := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
		}},
		Tools: []CanonicalTool{{
			Name:       "pick",
			JSONSchema: json.RawMessage(schema),
		}},
	}

	// Truncation narrows the schema, so the strict policy refuses it.
	if _, _, err := RenderChatRequest(request, testExchangeContext(), ChatCapabilities{StructuredOutputs: true}); err == nil || !strings.Contains(err.Error(), string(FeatureToolSchemaEnumSize)) {
		t.Fatalf("strict policy error = %v, want %s rejection", err, FeatureToolSchemaEnumSize)
	}

	// Under a policy allowing the loss, the enum is cut to the longest
	// valid prefix (250 values; the count condition is false) and recorded as a loss.
	context := testExchangeContext()
	context.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaEnumSize: {}, FeatureToolSchemaStrictness: {}}}
	rendered, report, err := RenderChatRequest(request, context, ChatCapabilities{StructuredOutputs: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rendered), `"enum":[`+strings.Join(vals[:250], ",")+`]`) {
		t.Fatalf("rendered request must carry the truncated enum")
	}
	if strings.Contains(string(rendered), vals[299]) {
		t.Fatalf("rendered request must not carry dropped enum values")
	}
	if !reportHasAt(report, FeatureToolSchemaEnumSize, "tools[].function.parameters.enum") {
		t.Fatalf("report = %+v, want %s at tools[].function.parameters.enum", report.Losses, FeatureToolSchemaEnumSize)
	}
	for _, loss := range report.Losses {
		if loss.Feature == FeatureToolSchemaEnumSize && loss.Kind != LossRecord {
			t.Fatalf("enum truncation must be a policy-gated loss, got kind %v", loss.Kind)
		}
	}

	// A small enum renders byte-exact with no record.
	small := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
		}},
		Tools: []CanonicalTool{{
			Name:       "pick",
			JSONSchema: json.RawMessage(`{"type":"object","properties":{"c":{"enum":["a","b"]}}}`),
		}},
	}
	rendered, report, err = RenderChatRequest(small, testExchangeContext(), ChatCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rendered), `"enum":["a","b"]`) {
		t.Fatalf("small enum must render verbatim: %s", rendered)
	}
	if reportHasFeature(report, FeatureToolSchemaEnumSize) {
		t.Fatalf("small enum must not record the loss: %+v", report.Losses)
	}
}

// TestOversizedToolEnumTruncationIsOpenAITargetsOnly pins the enum gate's
// scope: the OpenAI-side size limit is a compatibility rewrite for OpenAI
// dialects, so Chat and Responses truncate and record the loss, while
// Messages, Gemini, and Interactions upstreams carry large enums natively and
// receive the schema byte-exact (the upstream owns its own validation).
func TestOversizedToolEnumTruncationIsOpenAITargetsOnly(t *testing.T) {
	values := longEnumVals(300, 100)
	schema := json.RawMessage(`{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(values, ",") + `]}}}`)
	request := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
		}},
		Tools: []CanonicalTool{{Name: "t", Description: "d", JSONSchema: schema}},
	}
	maxOutput := 64
	request.MaxOutputTokens = &maxOutput
	for _, tc := range []struct {
		name      string
		truncates bool
		render    func(CanonicalRequest, *ExchangeContext) ([]byte, ConversionReport, error)
	}{
		{"chat", true, func(req CanonicalRequest, ctx *ExchangeContext) ([]byte, ConversionReport, error) {
			return RenderChatRequest(req, ctx, ChatCapabilities{})
		}},
		{"responses", true, RenderResponsesRequest},
		{"messages", false, RenderMessagesRequest},
		{"gemini", false, RenderGeminiRequest},
		{"interactions", false, RenderInteractionsRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			context := testExchangeContext()
			context.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaEnumSize: {}, FeatureToolSchemaStrictness: {}}}
			context.Capabilities.LargeToolEnums = false
			out, report, err := tc.render(request, context)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(out, []byte(values[0])) {
				t.Fatalf("enum prefix missing from the %s render: %s", tc.name, out)
			}
			if got := bytes.Contains(out, []byte(values[299])); got == tc.truncates {
				t.Fatalf("%s truncates = %v, but oversized value present = %v: %s", tc.name, tc.truncates, got, out)
			}
			recorded := false
			for _, loss := range report.Losses {
				if loss.Feature == FeatureToolSchemaEnumSize {
					recorded = true
				}
			}
			if recorded != tc.truncates {
				t.Fatalf("%s recorded tool_schema_enum_size = %v, want %v: %+v", tc.name, recorded, tc.truncates, report.Losses)
			}
		})
	}
}
