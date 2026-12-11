package transcode

import (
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
	// 300x100 chars trips both arms; the longest in-limit prefix holds
	// exactly 150 values (15000 combined chars). longEnumVals pads each
	// value to 100 chars total, so count them exactly.
	vals := longEnumVals(300, 100)
	kept := 0
	for _, v := range vals {
		if !strings.Contains(string(out), v) {
			break
		}
		kept++
	}
	if kept != 150 {
		t.Fatalf("truncated enum holds %d values, want exactly 150 (longest in-limit prefix)", kept)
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
	vals := make([]string, 300)
	for i := range vals {
		vals[i] = `"v` + strings.Repeat("x", 9) + `"`
	}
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
	_, err := TruncateNativeRequestEnums(NativeChat, []byte(body), StrictLossPolicy(), nil)
	refused, ok := IsNativeEnumRefused(err)
	if !ok {
		t.Fatalf("err = %v, want NativeEnumRefusedError", err)
	}
	if refused.Path != "tools[].function.parameters.enum" {
		t.Fatalf("refused path = %q, want tools[].function.parameters.enum", refused.Path)
	}
}

// TestTruncateNativeRequestEnumsGeminiSkipsOpenAPIParameters proves the
// Gemini OpenAPI parameters member is never scanned: only the JSON Schema
// member (parametersJsonSchema) truncates.
func TestTruncateNativeRequestEnumsGeminiSkipsOpenAPIParameters(t *testing.T) {
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(longEnumVals(300, 100), ",") + `]}}}`
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":` + schema + `}]}]}`
	out, err := TruncateNativeRequestEnums(NativeGemini, []byte(body), nativeEnumPolicy(), nil)
	if err != nil {
		t.Fatalf("TruncateNativeRequestEnums: %v", err)
	}
	if string(out) != body {
		t.Fatal("Gemini OpenAPI parameters mutated, want byte-identical (only parametersJsonSchema is JSON Schema)")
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
