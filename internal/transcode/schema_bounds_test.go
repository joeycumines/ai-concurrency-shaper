package transcode

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDropVacuousNumericBoundsRespectsDirectionAndExclusion(t *testing.T) {
	for _, tc := range []struct {
		name, schema string
		vacuous      bool
	}{
		{"inclusive upper endpoint", `{"maximum":1.7976931348623157e308}`, true},
		{"inclusive lower endpoint", `{"minimum":-1.7976931348623157e308}`, true},
		{"restrictive positive minimum", `{"minimum":1.7976931348623157e308}`, false},
		{"restrictive negative maximum", `{"maximum":-1.7976931348623157e308}`, false},
		{"exclusive upper endpoint", `{"exclusiveMaximum":1.7976931348623157e308}`, false},
		{"exclusive lower endpoint", `{"exclusiveMinimum":-1.7976931348623157e308}`, false},
		{"restrictive positive exclusive minimum", `{"exclusiveMinimum":1.7976931348623157e308}`, false},
		{"restrictive negative exclusive maximum", `{"exclusiveMaximum":-1.7976931348623157e308}`, false},
		{"inclusive upper overflow", `{"maximum":1e400}`, true},
		{"inclusive lower overflow", `{"minimum":-1e400}`, true},
		{"exclusive upper overflow", `{"exclusiveMaximum":1e400}`, true},
		{"exclusive lower overflow", `{"exclusiveMinimum":-1e400}`, true},
		{"restrictive minimum overflow", `{"minimum":1e400}`, false},
		{"restrictive maximum overflow", `{"maximum":-1e400}`, false},
		{"restrictive exclusive minimum overflow", `{"exclusiveMinimum":1e400}`, false},
		{"restrictive exclusive maximum overflow", `{"exclusiveMaximum":-1e400}`, false},
		{"quoted upper bound", `{"maximum":"1e400"}`, false},
		{"draft4 exclusive lower endpoint", `{"minimum":-1.7976931348623157e308,"exclusiveMinimum":true}`, false},
		{"draft4 exclusive upper endpoint", `{"maximum":1.7976931348623157e308,"exclusiveMaximum":true}`, false},
		{"draft4 inclusive lower endpoint", `{"minimum":-1.7976931348623157e308,"exclusiveMinimum":false}`, true},
		{"draft4 inclusive upper endpoint", `{"maximum":1.7976931348623157e308,"exclusiveMaximum":false}`, true},
		{"draft4 exclusive lower overflow", `{"exclusiveMinimum":true,"minimum":-1e400}`, true},
		{"draft4 exclusive upper overflow", `{"exclusiveMaximum":true,"maximum":1e400}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := dropVacuousNumericBounds(json.RawMessage(tc.schema))
			want := tc.schema
			if tc.vacuous {
				want = `{}`
			}
			if err != nil || changed != tc.vacuous || string(out) != want {
				t.Fatalf("got %s changed=%v error=%v; want %s changed=%v", out, changed, err, want, tc.vacuous)
			}
		})
	}
}

func TestDropVacuousNumericBoundsSplicesOnlyBoundMembers(t *testing.T) {
	for _, tc := range []struct{ name, schema, want string }{
		{"first", `{ "maximum" : 1e400, "type" : "number" }`, `{ "type" : "number" }`},
		{"middle", `{ "type" : "number", "maximum" : 1e400, "multipleOf" : 0.50 }`, `{ "type" : "number", "multipleOf" : 0.50 }`},
		{"last", `{ "type" : "number", "maximum" : 1e400 }`, `{ "type" : "number" }`},
		{"consecutive", `{ "maximum":1e400, "minimum":-1e400, "type":"number" }`, `{ "type":"number" }`},
		{"all", `{ "maximum":1e400, "minimum":-1e400 }`, `{  }`},
		{"separated", `{ "maximum":1e400, "type":"number", "minimum":-1e400 }`, `{ "type":"number" }`},
		{"nested", `{ "maximum":1e400, "properties":{"n": {"maximum":1e400, "description":"<>& \\u0041", "multipleOf":0.50}}, "minimum":-1e400 }`, `{ "properties":{"n": {"description":"<>& \\u0041", "multipleOf":0.50}} }`},
		{"annotation and extension", `{ "maximum":1e400, "default":{ "maximum":1e400 }, "x-metadata":{"minimum":-1e400}, "examples":[{"exclusiveMaximum":1e400}] }`, `{ "default":{ "maximum":1e400 }, "x-metadata":{"minimum":-1e400}, "examples":[{"exclusiveMaximum":1e400}] }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed, err := dropVacuousNumericBounds(json.RawMessage(tc.schema))
			if err != nil || !changed || string(out) != tc.want || !json.Valid(out) {
				t.Fatalf("got %s changed=%v error=%v; want %s", out, changed, err, tc.want)
			}
		})
	}
}

func TestDropVacuousNumericBounds(t *testing.T) {
	clean := json.RawMessage(`{"type":"object","properties":{"n":{"type":"number","minimum":0,"maximum":1e3}}}`)
	got, changed, err := dropVacuousNumericBounds(clean)
	if err != nil || changed || string(got) != string(clean) {
		t.Fatalf("clean schema: got %s changed=%v err=%v, want byte-identical", got, changed, err)
	}

	zod := json.RawMessage(`{"type":"object","properties":{"z":{"type":"string","description":"—"},"n":{"anyOf":[{"type":"number","minimum":-1.7976931348623157e+308,"maximum":1.7976931348623157e+308,"multipleOf":0.50},{"type":"string"}]},"m":{"type":"integer","exclusiveMaximum":1e309,"minimum":2}},"required":[]}`)
	got, changed, err = dropVacuousNumericBounds(zod)
	if err != nil || !changed {
		t.Fatalf("zod schema: changed=%v err=%v", changed, err)
	}
	want := `{"type":"object","properties":{"z":{"type":"string","description":"—"},"n":{"anyOf":[{"type":"number","multipleOf":0.50},{"type":"string"}]},"m":{"type":"integer","minimum":2}},"required":[]}`
	if string(got) != want {
		t.Fatalf("zod schema:\n got %s\nwant %s", got, want)
	}

	// Properties and definitions named after bound keywords are
	// sub-schemas, not bounds: they are kept, and their own bounds dropped.
	named := json.RawMessage(`{"type":"object","properties":{"maximum":{"type":"number","maximum":1.7976931348623157e308,"minimum":1},"minimum":{"anyOf":[{"type":"number","minimum":-1.7976931348623157e308}]}},"$defs":{"exclusiveMinimum":{"type":"number","exclusiveMinimum":-1e400}}}`)
	got, changed, err = dropVacuousNumericBounds(named)
	if err != nil || !changed {
		t.Fatalf("bound-named properties: changed=%v err=%v", changed, err)
	}
	want = `{"type":"object","properties":{"maximum":{"type":"number","minimum":1},"minimum":{"anyOf":[{"type":"number"}]}},"$defs":{"exclusiveMinimum":{"type":"number"}}}`
	if string(got) != want {
		t.Fatalf("bound-named properties:\n got %s\nwant %s", got, want)
	}
	// A quoted number under a bound keyword's name is data (here inside
	// default and examples), not a bound: it is kept verbatim.
	quoted := json.RawMessage(`{"type":"object","default":{"maximum":"1.7976931348623157e+308"},"examples":[{"minimum":"-1e400"}]}`)
	if got, changed, err := dropVacuousNumericBounds(quoted); err != nil || changed || string(got) != string(quoted) {
		t.Fatalf("quoted numeric strings: got %s changed=%v err=%v, want byte-identical", got, changed, err)
	}
	cleanNamed := json.RawMessage(`{"properties":{"maximum":{"type":"number", "maximum":10}}}`)
	if got, changed, err := dropVacuousNumericBounds(cleanNamed); err != nil || changed || string(got) != string(cleanNamed) {
		t.Fatalf("clean bound-named property: got %s changed=%v err=%v, want byte-identical", got, changed, err)
	}
	// Numeric vacuous-looking values inside data payloads are literal
	// data, not bounds: default/const/examples values and literal
	// objects inside an enum array pass through byte-identical.
	for _, payload := range []string{
		`{"type":"object","properties":{"n":{"type":"number","default":{"maximum":1.7976931348623157e+308}}}}`,
		`{"type":"object","properties":{"n":{"type":"object","const":{"minimum":-1.7976931348623157e+308}}}}`,
		`{"type":"object","properties":{"n":{"type":"array","examples":[{"exclusiveMaximum":1e400}]}}}`,
		`{"type":"object","properties":{"n":{"enum":[{"maximum":1.7976931348623157e+308}]}}}`,
	} {
		raw := json.RawMessage(payload)
		if got, changed, err := dropVacuousNumericBounds(raw); err != nil || changed || string(got) != string(raw) {
			t.Fatalf("data payload bounds must be kept verbatim: got %s changed=%v err=%v, want byte-identical", got, changed, err)
		}
	}

	// An escaped bound-key spelling does not bypass the rewrite.
	escaped := json.RawMessage(`{"type":"number","max\u0069mum":1.7976931348623157e+308,"minimum":1}`)
	got, changed, err = dropVacuousNumericBounds(escaped)
	if err != nil || !changed || string(got) != `{"type":"number","minimum":1}` {
		t.Fatalf("escaped bound key: got %s changed=%v err=%v, want vacuous bound dropped", got, changed, err)
	}

	if _, _, err := dropVacuousNumericBounds(json.RawMessage(`{"maximum":1e400} {}`)); err == nil {
		t.Fatalf("trailing data must be an error")
	}
}

// TestSchemaWalkBoundsIndexAllocations proves the schema index bound: a
// document with a single node but a huge number of member/index entries
// (each duplicate property charges a location and a member allocation)
// refuses with SchemaTooLargeError instead of allocating without limit.
func TestSchemaWalkBoundsIndexAllocations(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"enum":[],"properties":{`)
	for i := range maxSchemaIndexAllocs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"0":0`)
	}
	b.WriteString(`}}`)
	if _, err := readSchemaDocument(json.RawMessage(b.String())); err == nil {
		t.Fatal("walk with more than maxSchemaIndexAllocs index allocations did not fail")
	} else if _, ok := IsSchemaTooLarge(err); !ok {
		t.Fatalf("err = %T %v, want SchemaTooLargeError", err, err)
	}
}
