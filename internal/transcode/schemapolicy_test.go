package transcode

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// The Responses renderer's empty-schema substitution happens before
// strict resolution, so a dialect-enforced empty schema is judged by the
// schema actually emitted ({"type":"object"} is strict-incompatible and
// forwards verbatim with a Note — never a silent downgrade, never a
// local refusal: the upstream owns the verdict).
func TestRenderResponsesEmptySchemaResolvedAfterSubstitution(t *testing.T) {
	request := CanonicalRequest{
		ClientModel: "m",
		Turns:       []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
		StructuredOutput: &CanonicalStructuredOutput{
			Name:   "response",
			Schema: nil,
			Strict: true,
		},
	}
	for name, policy := range map[string]LossPolicy{
		"approved": {Allowed: map[Feature]struct{}{FeatureStructuredOutputStrictness: {}}},
		"strict":   StrictLossPolicy(),
	} {
		rendered, report, err := RenderResponsesRequest(request, &ExchangeContext{UpstreamModel: "m", LossPolicy: policy})
		if err != nil {
			t.Fatalf("%s: dialect-enforced strictness must never refuse locally: %v", name, err)
		}
		if !strings.Contains(string(rendered), `"strict":true`) || !strings.Contains(string(rendered), `{"type":"object"}`) {
			t.Fatalf("%s: expected verbatim strict:true with substituted schema: %s", name, rendered)
		}
		if !reportHasFeature(report, FeatureStructuredOutputStrictness) {
			t.Fatalf("%s: report = %+v, want structured_output_strictness note", name, report.Losses)
		}
	}
}

func TestOpenAIStrictSchemaCompatible(t *testing.T) {
	compatible := []struct {
		name   string
		schema string
	}{
		{
			name:   "simple object",
			schema: `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`,
		},
		{
			name:   "empty properties with empty required",
			schema: `{"type":"object","properties":{},"required":[],"additionalProperties":false}`,
		},
		{
			name:   "nullable union via type array",
			schema: `{"type":"object","properties":{"ok":{"type":"boolean"},"reason":{"type":["string","null"]},"impossible":{"type":["boolean","null"]}},"required":["ok","reason","impossible"],"additionalProperties":false}`,
		},
		{
			name:   "nullable union via anyOf",
			schema: `{"type":"object","properties":{"reason":{"anyOf":[{"type":"string"},{"type":"null"}]}},"required":["reason"],"additionalProperties":false}`,
		},
		{
			name:   "nested object and array items",
			schema: `{"type":"object","properties":{"items":{"type":"array","items":{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"],"additionalProperties":false}}},"required":["items"],"additionalProperties":false}`,
		},
		{
			name:   "local $defs and recursive $ref",
			schema: `{"type":"object","$defs":{"Node":{"type":"object","properties":{"val":{"type":"string"},"next":{"anyOf":[{"$ref":"#/$defs/Node"},{"type":"null"}]}},"required":["val","next"],"additionalProperties":false}},"properties":{"root":{"$ref":"#/$defs/Node"}},"required":["root"],"additionalProperties":false}`,
		},
		{
			name:   "enum const and annotations",
			schema: `{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"Hook","description":"Result","type":"object","properties":{"status":{"type":"string","enum":["ok","fail"]},"version":{"type":"integer","const":1}},"required":["status","version"],"additionalProperties":false}`,
		},
		{
			name:   "documented string number and array restrictions",
			schema: `{"type":"object","properties":{"handle":{"type":"string","pattern":"^@[a-z]+$"},"email":{"type":"string","format":"email"},"temp":{"type":"number","minimum":-130,"maximum":130,"multipleOf":0.5},"tags":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":5}},"required":["handle","email","temp","tags"],"additionalProperties":false}`,
		},
		{
			name:   "string minimum length",
			schema: `{"type":"object","properties":{"v":{"type":"string","minLength":1}},"required":["v"],"additionalProperties":false}`,
		},
		{
			name:   "string maximum length",
			schema: `{"type":"object","properties":{"v":{"type":"string","maxLength":8}},"required":["v"],"additionalProperties":false}`,
		},
		{
			name:   "nullable string length bounds",
			schema: `{"type":"object","properties":{"v":{"type":["string","null"],"minLength":0,"maxLength":8}},"required":["v"],"additionalProperties":false}`,
		},
		{
			name:   "tilde-escaped definition name ref",
			schema: `{"type":"object","$defs":{"A/B":{"type":"string"}},"properties":{"v":{"$ref":"#/$defs/A~1B"}},"required":["v"],"additionalProperties":false}`,
		},
		{
			name:   "recursive root ref",
			schema: `{"type":"object","properties":{"child":{"type":"array","items":{"$ref":"#"}}},"required":["child"],"additionalProperties":false}`,
		},
		{
			name:   "numeric bound past float64 range",
			schema: `{"type":"object","properties":{"v":{"type":"number","maximum":1e400}},"required":["v"],"additionalProperties":false}`,
		},
		{
			name:   "integral number past float64 range",
			schema: `{"type":"object","properties":{"v":{"type":"integer","const":1e400}},"required":["v"],"additionalProperties":false}`,
		},
	}

	for _, tc := range compatible {
		t.Run("compatible/"+tc.name, func(t *testing.T) {
			ok, reason := openAIStrictSchemaCompatible(json.RawMessage(tc.schema))
			if !ok {
				t.Fatalf("expected compatible, got false (%s)", reason)
			}
		})
	}

	incompatible := []struct {
		name        string
		schema      string
		wantContain string
	}{
		{
			name:        "optional property omitted from required",
			schema:      `{"type":"object","properties":{"ok":{"type":"boolean"},"reason":{"type":"string"},"impossible":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`,
			wantContain: `property "impossible" is missing from required`,
		},
		{
			name:        "missing additionalProperties false",
			schema:      `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`,
			wantContain: "additionalProperties: false",
		},
		{
			name:        "additionalProperties true",
			schema:      `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":true}`,
			wantContain: "additionalProperties: false",
		},
		{
			name:        "nested object optional property",
			schema:      `{"type":"object","properties":{"child":{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["a"],"additionalProperties":false}},"required":["child"],"additionalProperties":false}`,
			wantContain: `property "b" is missing from required`,
		},
		{
			name:        "array item object missing additionalProperties",
			schema:      `{"type":"object","properties":{"list":{"type":"array","items":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}}},"required":["list"],"additionalProperties":false}`,
			wantContain: "additionalProperties: false",
		},
		{
			name:        "anyOf branch object missing required property",
			schema:      `{"type":"object","properties":{"v":{"anyOf":[{"type":"object","properties":{"x":{"type":"string"}},"additionalProperties":false},{"type":"null"}]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "object schema missing required",
		},
		{
			name:        "$defs object missing required property",
			schema:      `{"type":"object","$defs":{"Sub":{"type":"object","properties":{"k":{"type":"string"}},"additionalProperties":false}},"properties":{"s":{"$ref":"#/$defs/Sub"}},"required":["s"],"additionalProperties":false}`,
			wantContain: "object schema missing required",
		},
		{
			name:        "non-object root",
			schema:      `{"type":"array","items":{"type":"string"}}`,
			wantContain: `root schema must have type "object"`,
		},
		{
			name:        "unsupported keyword oneOf",
			schema:      `{"type":"object","properties":{"v":{"oneOf":[{"type":"string"},{"type":"integer"}]}},"required":["v"],"additionalProperties":false}`,
			wantContain: `unsupported keyword "oneOf"`,
		},
		{
			name:        "ref with sibling keyword",
			schema:      `{"type":"object","$defs":{"A":{"type":"string"}},"properties":{"v":{"$ref":"#/$defs/A","description":"desc"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "$ref cannot have sibling keywords",
		},
		{
			name:        "external ref",
			schema:      `{"type":"object","properties":{"v":{"$ref":"https://example.com/a.json"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "$ref must resolve to a top-level definition",
		},
		{
			name:        "required lists unknown property",
			schema:      `{"type":"object","properties":{"a":{"type":"string"}},"required":["a","ghost"],"additionalProperties":false}`,
			wantContain: `required lists unknown property "ghost"`,
		},
		{
			name:        "tuple items array",
			schema:      `{"type":"object","properties":{"pair":{"type":"array","items":[{"type":"string"},{"type":"integer"}]}},"required":["pair"],"additionalProperties":false}`,
			wantContain: "items must be a single schema object",
		},
		{
			name:        "object missing properties",
			schema:      `{"type":"object","additionalProperties":false}`,
			wantContain: "object schema missing properties",
		},
		{
			name:        "object missing required with empty properties",
			schema:      `{"type":"object","properties":{},"additionalProperties":false}`,
			wantContain: "object schema missing required",
		},
		{
			name:        "array missing items",
			schema:      `{"type":"object","properties":{"v":{"type":"array"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "array schema missing items",
		},
		{
			name:        "nullable array missing items",
			schema:      `{"type":"object","properties":{"v":{"type":["array","null"]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "array schema missing items",
		},
		{
			name:        "empty untyped schema",
			schema:      `{"type":"object","properties":{"v":{}},"required":["v"],"additionalProperties":false}`,
			wantContain: "schema must have a 'type' key",
		},
		{
			name:        "annotation-only schema",
			schema:      `{"type":"object","properties":{"v":{"description":"anything"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "schema must have a 'type' key",
		},
		{
			name:        "untyped const",
			schema:      `{"type":"object","properties":{"v":{"const":1}},"required":["v"],"additionalProperties":false}`,
			wantContain: "schema must have a 'type' key",
		},
		{
			name:        "untyped enum",
			schema:      `{"type":"object","properties":{"v":{"enum":["a"]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "schema must have a 'type' key",
		},
		{
			name:        "root anyOf alongside type object",
			schema:      `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false,"anyOf":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}]}`,
			wantContain: "root schema must not be anyOf",
		},
		{
			name:        "type combined with anyOf nested",
			schema:      `{"type":"object","properties":{"v":{"type":"string","anyOf":[{"type":"string"}]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "anyOf cannot be combined with type",
		},
		{
			name:        "dangling ref",
			schema:      `{"type":"object","properties":{"v":{"$ref":"#/$defs/Missing"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "$ref must resolve to a top-level definition",
		},
		{
			name:        "deep ref pointer",
			schema:      `{"type":"object","$defs":{"A":{"type":"object","properties":{"b":{"type":"string"}},"required":["b"],"additionalProperties":false}},"properties":{"v":{"$ref":"#/$defs/A/properties/b"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "$ref must resolve to a top-level definition",
		},
		{
			name:        "empty definition name ref",
			schema:      `{"type":"object","properties":{"v":{"$ref":"#/$defs/"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "$ref must resolve to a top-level definition",
		},
		{
			name:        "nested definitions",
			schema:      `{"type":"object","properties":{"v":{"type":"object","$defs":{"A":{"type":"string"}},"properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}},"required":["v"],"additionalProperties":false}`,
			wantContain: "$defs must be declared at the root schema",
		},
		{
			name:        "items on non-array type",
			schema:      `{"type":"object","properties":{"v":{"type":"string","items":{"type":"string"}}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"items" requires type "array"`,
		},
		{
			name:        "properties on non-object type",
			schema:      `{"type":"object","properties":{"v":{"type":"string","properties":{"a":{"type":"string"}}}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"properties" requires type "object"`,
		},
		{
			name:        "unsupported format value",
			schema:      `{"type":"object","properties":{"v":{"type":"string","format":"uri"}},"required":["v"],"additionalProperties":false}`,
			wantContain: `unsupported format "uri"`,
		},
		{
			name:        "pattern on integer",
			schema:      `{"type":"object","properties":{"v":{"type":"integer","pattern":"^a$"}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"pattern" requires type "string"`,
		},
		{
			name:        "minLength on integer",
			schema:      `{"type":"object","properties":{"v":{"type":"integer","minLength":1}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"minLength" requires type "string"`,
		},
		{
			name:        "maxLength on array",
			schema:      `{"type":"object","properties":{"v":{"type":"array","items":{"type":"string"},"maxLength":8}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"maxLength" requires type "string"`,
		},
		{
			name:        "non-number bound",
			schema:      `{"type":"object","properties":{"v":{"type":"number","minimum":"low"}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"minimum" must be a number`,
		},
		{
			name:        "multi-non-null type array",
			schema:      `{"type":"object","properties":{"v":{"type":["string","number"]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "at most one non-null type",
		},
		{
			name:        "anyOf combined with enum",
			schema:      `{"type":"object","properties":{"v":{"anyOf":[{"type":"string"}],"enum":["a"]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "enum cannot be combined with anyOf",
		},
		{
			name:        "invalid pattern regex",
			schema:      `{"type":"object","properties":{"v":{"type":"string","pattern":"["}},"required":["v"],"additionalProperties":false}`,
			wantContain: "valid regular expression",
		},
		{
			name:        "zero multipleOf",
			schema:      `{"type":"object","properties":{"v":{"type":"number","multipleOf":0}},"required":["v"],"additionalProperties":false}`,
			wantContain: "greater than zero",
		},
		{
			name:        "enum values not matching declared type",
			schema:      `{"type":"object","properties":{"v":{"type":"string","enum":[1,2]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "enum value does not match the declared type",
		},
		{
			name:        "const not matching declared type",
			schema:      `{"type":"object","properties":{"v":{"type":"integer","const":"one"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "const value does not match the declared type",
		},
		{
			name:        "fractional const for integer type",
			schema:      `{"type":"object","properties":{"v":{"type":"integer","const":1.5}},"required":["v"],"additionalProperties":false}`,
			wantContain: "const value does not match the declared type",
		},
		{
			name:        "composite enum value",
			schema:      `{"type":"object","properties":{"v":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false,"enum":[{"a":"x"}]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "enum values must be scalars",
		},
		{
			name:        "composite const value",
			schema:      `{"type":"object","properties":{"v":{"type":"array","items":{"type":"string"},"const":["a"]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "const value must be a scalar",
		},
		{
			name:        "enum string with quote",
			schema:      `{"type":"object","properties":{"v":{"type":"string","enum":["a\"b"]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "must not contain quotes or newlines",
		},
		{
			name:        "enum string with newline",
			schema:      "{\"type\":\"object\",\"properties\":{\"v\":{\"type\":\"string\",\"enum\":[\"a\\nb\"]}},\"required\":[\"v\"],\"additionalProperties\":false}",
			wantContain: "must not contain quotes or newlines",
		},
		{
			name:        "non-string description annotation",
			schema:      `{"type":"object","properties":{"v":{"type":"string","description":123}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"description" must be a string`,
		},
		{
			name:        "duplicate type entries",
			schema:      `{"type":"object","properties":{"v":{"type":["string","null","null"]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "type array must not contain duplicates",
		},
		{
			name:        "duplicate required entries",
			schema:      `{"type":"object","properties":{"a":{"type":"string"}},"required":["a","a"],"additionalProperties":false}`,
			wantContain: "more than once",
		},
		{
			name:        "percent-encoded slash ref segment",
			schema:      `{"type":"object","$defs":{"A/B":{"type":"string"}},"properties":{"v":{"$ref":"#/$defs/A%2FB"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "$ref must resolve to a top-level definition",
		},
		{
			name:        "property name with quote",
			schema:      `{"type":"object","properties":{"a\"b":{"type":"string"}},"required":["a\"b"],"additionalProperties":false}`,
			wantContain: "property names must not contain quotes or newlines",
		},
		{
			name:        "negative minItems",
			schema:      `{"type":"object","properties":{"v":{"type":"array","items":{"type":"string"},"minItems":-1}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"minItems" must be a non-negative integer`,
		},
		{
			name:        "fractional lexeme that rounds to an integer in float64",
			schema:      `{"type":"object","properties":{"v":{"type":"integer","const":1.0000000000000001}},"required":["v"],"additionalProperties":false}`,
			wantContain: "const value does not match the declared type",
		},
		{
			name:        "fractional enum lexeme that rounds to an integer in float64",
			schema:      `{"type":"object","properties":{"v":{"type":"integer","enum":[1.0000000000000001]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "enum value does not match the declared type",
		},
		{
			name:        "fractional count lexeme that rounds to an integer in float64",
			schema:      `{"type":"object","properties":{"v":{"type":"string","minLength":1.0000000000000001}},"required":["v"],"additionalProperties":false}`,
			wantContain: `"minLength" must be a non-negative integer`,
		},
		{
			name:        "definition name with quote",
			schema:      `{"type":"object","$defs":{"a\"b":{"type":"string"}},"properties":{"v":{"type":"string"}},"required":["v"],"additionalProperties":false}`,
			wantContain: "definition names must not contain quotes or newlines",
		},
		{
			name:        "definition name with newline",
			schema:      "{\"type\":\"object\",\"$defs\":{\"a\\nb\":{\"type\":\"string\"}},\"properties\":{\"v\":{\"type\":\"string\"}},\"required\":[\"v\"],\"additionalProperties\":false}",
			wantContain: "definition names must not contain quotes or newlines",
		},
		{
			name:        "all-null type array",
			schema:      `{"type":"object","properties":{"v":{"type":["null"],"const":null}},"required":["v"],"additionalProperties":false}`,
			wantContain: "type array may include at most one non-null type",
		},
	}

	for _, tc := range incompatible {
		t.Run("incompatible/"+tc.name, func(t *testing.T) {
			ok, reason := openAIStrictSchemaCompatible(json.RawMessage(tc.schema))
			if ok {
				t.Fatalf("expected incompatible, got true")
			}
			if !strings.Contains(reason, tc.wantContain) {
				t.Fatalf("reason = %q, want substring %q", reason, tc.wantContain)
			}
		})
	}

	// Scale limits: each generated schema breaches exactly one budget.
	scaleCases := []struct {
		name        string
		schema      string
		wantContain string
	}{
		{
			name:        "single enum over both arms",
			schema:      `{"type":"object","properties":{"v":{"type":"string","enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}},"required":["v"],"additionalProperties":false}`,
			wantContain: "more than 250 values exceeds",
		},
		{
			name:        "total enum values over 1000",
			schema:      `{"type":"object","properties":{"a":{"type":"string","enum":[` + strings.Join(longEnumVals(600, 2), ",") + `]},"b":{"type":"string","enum":[` + strings.Join(longEnumVals(600, 2), ",") + `]}},"required":["a","b"],"additionalProperties":false}`,
			wantContain: "exceeds 1000 enum values",
		},
	}
	// Nesting: wrap a leaf object in 11 property levels (root is level 1).
	deep := `{"type":"object","properties":{"leaf":{"type":"string"}},"required":["leaf"],"additionalProperties":false}`
	for range 11 {
		deep = `{"type":"object","properties":{"n":` + deep + `},"required":["n"],"additionalProperties":false}`
	}
	scaleCases = append(scaleCases, struct {
		name        string
		schema      string
		wantContain string
	}{"nesting over 10 levels", deep, "nesting exceeds 10 levels"})

	// Properties: 5001 properties breach the 5000 cap.
	var props, req strings.Builder
	for i := range 5001 {
		name := "p" + strconv.Itoa(i)
		if i > 0 {
			props.WriteString(",")
			req.WriteString(",")
		}
		props.WriteString(`"` + name + `":{"type":"string"}`)
		req.WriteString(`"` + name + `"`)
	}
	scaleCases = append(scaleCases, struct {
		name        string
		schema      string
		wantContain string
	}{"properties over 5000", `{"type":"object","properties":{` + props.String() + `},"required":[` + req.String() + `],"additionalProperties":false}`, "exceeds 5000 object properties"})

	// Characters: one 120001-character enum value breaches the total budget.
	scaleCases = append(scaleCases, struct {
		name        string
		schema      string
		wantContain string
	}{"string content over 120000 chars", `{"type":"object","properties":{"v":{"type":"string","enum":["` + strings.Repeat("z", 120001) + `"]}},"required":["v"],"additionalProperties":false}`, "exceeds 120000 characters"})

	for _, tc := range scaleCases {
		t.Run("incompatible/"+tc.name, func(t *testing.T) {
			ok, reason := openAIStrictSchemaCompatible(json.RawMessage(tc.schema))
			if ok {
				t.Fatalf("expected incompatible, got true")
			}
			if !strings.Contains(reason, tc.wantContain) {
				t.Fatalf("reason = %q, want substring %q", reason, tc.wantContain)
			}
		})
	}
}

func TestOpenAIStrictCountKeywordValues(t *testing.T) {
	for _, keyword := range []struct {
		name       string
		schemaType string
		items      string
	}{
		{"minLength", "string", ""},
		{"maxLength", "string", ""},
		{"minItems", "array", `,"items":{"type":"string"}`},
		{"maxItems", "array", `,"items":{"type":"string"}`},
	} {
		for _, value := range []struct {
			name string
			json string
			want bool
		}{
			{"zero", "0", true},
			{"positive", "1", true},
			{"integral decimal", "1.0", true},
			{"integral exponent", "1e2", true},
			{"above int64", "1e19", true},
			{"negative", "-1", false},
			{"fractional", "0.5", false},
			{"string", `"1"`, false},
			{"boolean", "true", false},
			{"null", "null", false},
			{"array", "[]", false},
			{"object", "{}", false},
		} {
			t.Run(keyword.name+"/"+value.name, func(t *testing.T) {
				schema := fmt.Sprintf(`{"type":"object","properties":{"v":{"type":%q,%q:%s%s}},"required":["v"],"additionalProperties":false}`,
					keyword.schemaType, keyword.name, value.json, keyword.items)
				ok, reason := openAIStrictSchemaCompatible(json.RawMessage(schema))
				if ok != value.want {
					t.Fatalf("compatible = %v, want %v: %s", ok, value.want, reason)
				}
				if !value.want && !strings.Contains(reason, fmt.Sprintf("%q must be a non-negative integer", keyword.name)) {
					t.Fatalf("unexpected incompatibility: %s", reason)
				}
			})
		}
	}
}
