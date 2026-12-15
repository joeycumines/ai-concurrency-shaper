package transcode

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func nativeEnumPolicy() LossPolicy {
	return LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaEnumSize: {}}}
}

func oversizedEnumBody(schema string) string {
	return `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"pick","parameters":` + schema + `}}]}`
}

// TestTruncateNativeRequestEnumsChat proves native Chat truncation splices
// only the schema span: sibling keys, message content, and every other
// byte survive, and exactly one loss is recorded.
func TestTruncateNativeRequestEnumsChat(t *testing.T) {
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}}}`
	body := oversizedEnumBody(schema)
	var report ConversionReport
	out, err := TruncateNativeRequestEnums(NativeChat, []byte(body), nativeEnumPolicy(), &report)
	if err != nil {
		t.Fatalf("TruncateNativeRequestEnums: %v", err)
	}
	// 300x100 chars trips both arms. The longest valid prefix holds 250
	// values: it exceeds the character arm, but not the count arm.
	vals := longEnumVals(300, 100)
	kept := 0
	for _, v := range vals {
		if !strings.Contains(string(out), v) {
			break
		}
		kept++
	}
	if kept != 250 {
		t.Fatalf("truncated enum holds %d values, want exactly 250 (longest valid prefix)", kept)
	}
	if !strings.Contains(string(out), `"content":"hi"`) {
		t.Fatalf("message content mutated: %s", out)
	}
	if len(report.Losses) != 1 || report.Losses[0].Feature != FeatureToolSchemaEnumSize || report.Losses[0].Kind != LossRecord {
		t.Fatalf("report = %+v, want one tool_schema_enum_size loss", report.Losses)
	}
	if report.Losses[0].Path != "tools[].function.parameters.enum" {
		t.Fatalf("loss path = %q, want tools[].function.parameters.enum", report.Losses[0].Path)
	}
}

// TestTruncateNativeRequestEnumsCountOnlyUntouched proves an enum over
// only the count arm (300 short values, 3000 combined chars) is valid
// under the conjunction rule and passes through byte-identical.
func TestTruncateNativeRequestEnumsCountOnlyUntouched(t *testing.T) {
	vals := longEnumVals(300, 10)
	schema := `{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(vals, ",") + `]}}}`
	body := oversizedEnumBody(schema)
	var report ConversionReport
	out, err := TruncateNativeRequestEnums(NativeChat, []byte(body), nativeEnumPolicy(), &report)
	if err != nil {
		t.Fatalf("TruncateNativeRequestEnums: %v", err)
	}
	if string(out) != body {
		t.Fatal("count-only enum mutated, want byte-identical")
	}
	if len(report.Losses) != 0 {
		t.Fatalf("report = %+v, want no losses for a valid enum", report.Losses)
	}
}

// TestTruncateNativeRequestEnumsDeniedRefuses proves a denying policy
// refuses with a typed error naming the path and leaves the body intact.
func TestTruncateNativeRequestEnumsDeniedRefuses(t *testing.T) {
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}}}`
	body := oversizedEnumBody(schema)
	out, err := TruncateNativeRequestEnums(NativeChat, []byte(body), StrictLossPolicy(), nil)
	refused, ok := IsNativeEnumRefused(err)
	if !ok {
		t.Fatalf("err = %v, want NativeEnumRefusedError", err)
	}
	if refused.Path != "tools[].function.parameters.enum" {
		t.Fatalf("refused path = %q, want tools[].function.parameters.enum", refused.Path)
	}
	if string(out) != body {
		t.Fatal("refused request body changed")
	}
}

// Native Gemini admits both the JSON and original protobuf field names.
// Each combination must take the same enum decision without normalizing
// field spellings, whitespace, or bytes outside the schema value.
func TestTruncateNativeGeminiEnumsFieldNames(t *testing.T) {
	schema := func(values []string) string {
		return `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(values, ",") + `]}},"required":["choice"],"additionalProperties":false}`
	}
	values := longEnumVals(300, 100)
	oversized := schema(values)
	prefix := schema(values[:250])
	for _, declarationsKey := range []string{"functionDeclarations", "function_declarations"} {
		for _, parametersKey := range []string{"parametersJsonSchema", "parameters_json_schema"} {
			t.Run(declarationsKey+"/"+parametersKey, func(t *testing.T) {
				body := fmt.Sprintf("{\n  \"contents\" : [{\"role\":\"user\",\"parts\":[{\"text\":\"keep <&>\"}]}],\n  \"tools\" : [{%q : [{\"name\":\"pick\",\"description\":\"Choose a value.\",%q : %s}]}]\n}", declarationsKey, parametersKey, oversized)
				path := fmt.Sprintf("tools[].%s[].%s.enum", declarationsKey, parametersKey)
				t.Run("denied", func(t *testing.T) {
					var report ConversionReport
					out, err := TruncateNativeRequestEnums(NativeGemini, []byte(body), StrictLossPolicy(), &report)
					refused, ok := IsNativeEnumRefused(err)
					if !ok || refused.Path != path {
						t.Fatalf("error = %v, want NativeEnumRefusedError at %s", err, path)
					}
					if string(out) != body || len(report.Losses) != 0 {
						t.Fatalf("denial changed the body or recorded an approved loss: %+v", report.Losses)
					}
				})
				t.Run("approved", func(t *testing.T) {
					var report ConversionReport
					out, err := TruncateNativeRequestEnums(NativeGemini, []byte(body), nativeEnumPolicy(), &report)
					if err != nil {
						t.Fatal(err)
					}
					if string(out) != strings.Replace(body, oversized, prefix, 1) {
						t.Fatal("forwarded body differs from the longest valid enum prefix or changes bytes outside the schema")
					}
					if len(report.Losses) != 1 || report.Losses[0].Feature != FeatureToolSchemaEnumSize || report.Losses[0].Kind != LossRecord || report.Losses[0].Path != path {
						t.Fatalf("report = %+v, want one enum loss at %s", report.Losses, path)
					}
				})
				t.Run("within_limit", func(t *testing.T) {
					body := strings.Replace(body, oversized, schema(longEnumVals(300, 10)), 1)
					var report ConversionReport
					out, err := TruncateNativeRequestEnums(NativeGemini, []byte(body), StrictLossPolicy(), &report)
					if err != nil || string(out) != body || len(report.Losses) != 0 {
						t.Fatalf("in-limit enum: error = %v, changed = %v, report = %+v", err, string(out) != body, report.Losses)
					}
				})
			})
		}
	}
}

// TestTruncateNativeNamespaceChildPathNamesDepth proves the loss path
// for a namespace child's enum names the actual nesting depth.
func TestTruncateNativeNamespaceChildPathNamesDepth(t *testing.T) {
	values := longEnumVals(300, 100)
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(values, ",") + `]}},"required":["choice"],"additionalProperties":false}`
	body := []byte(`{"model":"m","tools":[{"type":"namespace","name":"ns","tools":[{"type":"function","name":"pick","parameters":` + schema + `}]}]}`)
	var report ConversionReport
	out, err := TruncateNativeRequestEnums(NativeResponses, body, LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaEnumSize: {}}}, &report)
	if err != nil {
		t.Fatal(err)
	}
	if !reportHasAt(report, FeatureToolSchemaEnumSize, "tools[].tools[].parameters.enum") {
		t.Fatalf("loss path = %+v, want tools[].tools[].parameters.enum", report.Losses)
	}
	if len(out) >= len(body) {
		t.Fatal("oversized namespace-child enum was not truncated")
	}
}

// TestNativeEnumDenialNamesPolicy proves a denying route reports the
// policy denial even when the oversized enum is also unsafe to rewrite.
func TestNativeEnumDenialNamesPolicy(t *testing.T) {
	values := longEnumVals(300, 100)
	large := `{"enum":[` + strings.Join(values, ",") + `]}`
	schema := `{"type":"object","properties":{"choice":{"type":"string","not":` + large + `}},"required":["choice"],"additionalProperties":false}`
	body := []byte(`{"model":"m","tools":[{"type":"function","name":"pick","parameters":` + schema + `}]}`)
	_, err := TruncateNativeRequestEnums(NativeResponses, body, StrictLossPolicy(), nil)
	var refused *NativeEnumRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %T %v, want NativeEnumRefusedError", err, err)
	}
	if refused.Path != "tools[].parameters.enum" {
		t.Fatalf("refused path = %q, want tools[].parameters.enum", refused.Path)
	}
}

func TestTruncateNativeRequestEnumsUnsafeRewriteIsAtomic(t *testing.T) {
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}},"required":["choice"],"additionalProperties":false}`
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"first","parameters":` + schema + `}},{"type":"function","function":{"name":"second","parameters":{"type":"object","not":` + schema + `}}}]}`
	var report ConversionReport
	out, err := TruncateNativeRequestEnums(NativeChat, []byte(body), nativeEnumPolicy(), &report)
	if _, ok := errors.AsType[*UnsafeEnumTruncationError](err); !ok {
		t.Fatalf("error = %v, want UnsafeEnumTruncationError", err)
	}
	if !strings.Contains(err.Error(), "tools[].function.parameters") || !strings.Contains(err.Error(), string(FeatureToolSchemaEnumSize)) {
		t.Fatalf("error must name the native schema location and feature: %v", err)
	}
	if string(out) != body {
		t.Fatal("a later unsafe schema left an earlier tool partially truncated")
	}
	if len(report.Losses) != 0 {
		t.Fatalf("rejected exchange recorded an approved loss: %+v", report.Losses)
	}
}

// TestTruncateNativeRequestEnumsGeminiSkipsOpenAPIParameters proves the
// Gemini OpenAPI parameters member is never scanned: only the JSON Schema
// member (parametersJsonSchema) truncates.
func TestTruncateNativeRequestEnumsGeminiSkipsOpenAPIParameters(t *testing.T) {
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}}}`
	for _, declarationsKey := range []string{"functionDeclarations", "function_declarations"} {
		body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"` + declarationsKey + `":[{"name":"f","parameters":` + schema + `}]}]}`
		out, err := TruncateNativeRequestEnums(NativeGemini, []byte(body), StrictLossPolicy(), nil)
		if err != nil {
			t.Fatalf("TruncateNativeRequestEnums: %v", err)
		}
		if string(out) != body {
			t.Fatal("Gemini OpenAPI parameters mutated, want byte-identical (only parametersJsonSchema is JSON Schema)")
		}
	}
}

// TestTruncateNativeRequestEnumsMessageContentUntouched proves
// enum-shaped data inside message content is never treated as a schema.
func TestTruncateNativeRequestEnumsMessageContentUntouched(t *testing.T) {
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}}}`
	body := `{"model":"m","messages":[{"role":"user","content":` + schema + `}]}`
	out, err := TruncateNativeRequestEnums(NativeChat, []byte(body), nativeEnumPolicy(), nil)
	if err != nil {
		t.Fatalf("TruncateNativeRequestEnums: %v", err)
	}
	if string(out) != body {
		t.Fatal("message content mutated, want byte-identical")
	}
}

// TestTruncateNativeResponsesNamespaceDepthFailsClosed proves the depth
// bound never disables the enum policy: a namespace nested past the bound
// whose unseen children carry an enum is refused under a denying policy
// (naming the feature) and under an approving one (the rewrite cannot be
// completed, so no partial schema is sent).
func TestTruncateNativeResponsesNamespaceDepthFailsClosed(t *testing.T) {
	values := longEnumVals(300, 100)
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(values, ",") + `]}},"required":["choice"],"additionalProperties":false}`
	nested := func(leaf string) []byte {
		tool := leaf
		for range maxNativeNamespaceDepth + 1 {
			tool = `{"type":"namespace","name":"ns","tools":[` + tool + `]}`
		}
		return []byte(`{"model":"m","tools":[` + tool + `]}`)
	}
	approved := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaEnumSize: {}}}

	body := nested(`{"type":"function","name":"leaf","parameters":` + schema + `}`)
	_, err := TruncateNativeRequestEnums(NativeResponses, body, StrictLossPolicy(), nil)
	var refused *NativeEnumRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("denied policy: err = %T %v, want NativeEnumRefusedError", err, err)
	}
	if !strings.Contains(err.Error(), string(FeatureToolSchemaEnumSize)) {
		t.Fatalf("denied policy error must name the feature: %v", err)
	}
	out, err := TruncateNativeRequestEnums(NativeResponses, body, approved, &ConversionReport{})
	var unsafe *UnsafeEnumTruncationError
	if !errors.As(err, &unsafe) {
		t.Fatalf("approved policy: err = %T %v, want UnsafeEnumTruncationError", err, err)
	}
	if string(out) != string(body) {
		t.Fatal("a refused deep rewrite must return the original body")
	}

	// No enum below the bound (the small enum sits on the outermost tool):
	// the bounded walk forwards unchanged.
	tool := `{"type":"function","name":"leaf","parameters":{"type":"object"}}`
	for range maxNativeNamespaceDepth {
		tool = `{"type":"namespace","name":"ns","tools":[` + tool + `]}`
	}
	clean := []byte(`{"model":"m","tools":[{"type":"namespace","name":"root","parameters":{"type":"object","properties":{"n":{"type":"string","enum":["a"]}}},"tools":[` + tool + `]}]}`)
	out, err = TruncateNativeRequestEnums(NativeResponses, clean, approved, nil)
	if err != nil {
		t.Fatalf("deep namespace without an enum below the bound: %v", err)
	}
	if string(out) != string(clean) {
		t.Fatal("deep namespace without an enum below the bound was changed")
	}
}
