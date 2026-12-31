package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestStripToolSchemaPatternsBehavior(t *testing.T) {
	artifactData := json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"collection":{"type":"string","maxLength":1000,"pattern":"^(?!\\.\\.?(?:\\/|$))[A-Za-z0-9_\\-.~:@+]{1,200}(?:\\/(?!\\.\\.?(?:\\/|$))[A-Za-z0-9_\\-.~:@+]{1,200}){0,14}$"},"doc_id":{"type":"string","pattern":"^(?!\\.\\.?(?:\\/|$))[A-Za-z0-9_\\-.~:@+]{1,200}$"},"pattern":{"type":"string","description":"property literally named pattern"},"example_obj":{"type":"object","default":{"pattern":"literal data"}}},"required":["collection"]}`)

	t.Run("capability granted keeps bytes untouched", func(t *testing.T) {
		var report ConversionReport
		noted := false
		out, changed, err := stripToolSchemaPatterns(artifactData, true, StrictLossPolicy(), &report, "tools[].function.parameters.pattern", &noted)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if changed || !bytes.Equal(out, artifactData) {
			t.Fatalf("expected untouched schema, changed=%v", changed)
		}
		if len(report.Losses) != 0 {
			t.Fatalf("expected no losses, got %+v", report.Losses)
		}
	})

	t.Run("withdrawn without approval refuses before proof", func(t *testing.T) {
		negated := json.RawMessage(`{"not":{"type":"string","pattern":"^bad$"}}`)
		var report ConversionReport
		noted := false
		_, _, err := stripToolSchemaPatterns(negated, false, StrictLossPolicy(), &report, "tools[].function.parameters.pattern", &noted)
		var unsupported *UnsupportedFeatureError
		if !errors.As(err, &unsupported) || unsupported.Feature != string(FeatureToolSchemaPattern) {
			t.Fatalf("expected UnsupportedFeatureError for %s, got %v", FeatureToolSchemaPattern, err)
		}
	})

	t.Run("withdrawn with approval strips only schema pattern keywords and preserves literal data", func(t *testing.T) {
		policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaPattern: {}}}
		var report ConversionReport
		noted := false
		out, changed, err := stripToolSchemaPatterns(artifactData, false, policy, &report, "tools[].function.parameters.pattern", &noted)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !changed {
			t.Fatal("expected schema to change")
		}
		var parsed map[string]any
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("output is not valid JSON: %v\n%s", err, out)
		}
		props := parsed["properties"].(map[string]any)
		for _, name := range []string{"collection", "doc_id"} {
			if _, exists := props[name].(map[string]any)["pattern"]; exists {
				t.Fatalf("pattern keyword remained on %s: %s", name, out)
			}
		}
		if _, exists := props["collection"].(map[string]any)["maxLength"]; !exists {
			t.Fatalf("unrelated maxLength removed: %s", out)
		}
		if _, exists := props["pattern"]; !exists {
			t.Fatalf("property literally named pattern was removed: %s", out)
		}
		def := props["example_obj"].(map[string]any)["default"].(map[string]any)
		if def["pattern"] != "literal data" {
			t.Fatalf("literal default.pattern changed: %v", def["pattern"])
		}
		if len(report.Losses) != 1 || report.Losses[0].Feature != FeatureToolSchemaPattern || report.Losses[0].Kind != LossRecord {
			t.Fatalf("unexpected losses: %+v", report.Losses)
		}
	})

	t.Run("property literally named pattern is untouched and records no loss", func(t *testing.T) {
		schema := json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string","description":"glob"}},"required":["pattern"]}`)
		policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaPattern: {}}}
		var report ConversionReport
		noted := false
		out, changed, err := stripToolSchemaPatterns(schema, false, policy, &report, "tools[].function.parameters.pattern", &noted)
		if err != nil || changed || !bytes.Equal(out, schema) || len(report.Losses) != 0 {
			t.Fatalf("unexpected change=%v err=%v losses=%+v out=%s", changed, err, report.Losses, out)
		}
	})

	t.Run("non-string malformed pattern is untouched", func(t *testing.T) {
		schema := json.RawMessage(`{"type":"object","properties":{"x":{"type":"string","pattern":123}}}`)
		policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaPattern: {}}}
		var report ConversionReport
		noted := false
		out, changed, err := stripToolSchemaPatterns(schema, false, policy, &report, "tools[].function.parameters.pattern", &noted)
		if err != nil || changed || !bytes.Equal(out, schema) || len(report.Losses) != 0 {
			t.Fatalf("expected malformed non-string pattern preserved, got changed=%v err=%v out=%s", changed, err, out)
		}
	})

	t.Run("null-valued pattern is untouched in positive and negative positions", func(t *testing.T) {
		policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaPattern: {}}}
		for name, schema := range map[string]json.RawMessage{
			"positive": json.RawMessage(`{"type":"string","pattern":null}`),
			"negative": json.RawMessage(`{"not":{"type":"string","pattern":null}}`),
		} {
			var report ConversionReport
			noted := false
			out, changed, err := stripToolSchemaPatterns(schema, false, policy, &report, "tools[].function.parameters.pattern", &noted)
			if err != nil || changed || !bytes.Equal(out, schema) || len(report.Losses) != 0 {
				t.Fatalf("%s: expected null pattern preserved, got changed=%v err=%v out=%s", name, changed, err, out)
			}
		}
	})

	t.Run("pattern in negative schema position is refused", func(t *testing.T) {
		schema := json.RawMessage(`{"not":{"type":"string","pattern":"^bad$"}}`)
		policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaPattern: {}}}
		var report ConversionReport
		noted := false
		_, _, err := stripToolSchemaPatterns(schema, false, policy, &report, "tools[].function.parameters.pattern", &noted)
		var unsafe *UnsafePatternRemovalError
		if !errors.As(err, &unsafe) || !strings.Contains(unsafe.Error(), "pattern") {
			t.Fatalf("expected UnsafePatternRemovalError, got %v", err)
		}
	})

	t.Run("chat request renderer aggregates single loss across multiple tools", func(t *testing.T) {
		req := CanonicalRequest{
			ClientModel: "m",
			Turns:       []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
			Tools: []CanonicalTool{
				{Name: "A", JSONSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string","pattern":"^a$"}}}`)},
				{Name: "B", JSONSchema: json.RawMessage(`{"type":"object","properties":{"y":{"type":"string","pattern":"^b$"}}}`)},
			},
		}
		ctx := testExchangeContext()
		ctx.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaPattern: {}}}
		rendered, report, err := RenderChatRequest(req, ctx, ChatCapabilities{Float64Bounds: true, SchemaPatterns: false})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var decoded ChatRequest
		if err := json.Unmarshal(rendered, &decoded); err != nil {
			t.Fatalf("rendered chat request is not valid JSON: %v", err)
		}
		for _, tool := range decoded.Tools {
			if strings.Contains(string(tool.Function.Parameters), `"pattern"`) {
				t.Fatalf("tool %s still contains pattern: %s", tool.Function.Name, tool.Function.Parameters)
			}
		}
		var count int
		for _, loss := range report.Losses {
			if loss.Feature == FeatureToolSchemaPattern {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected 1 aggregated %s loss, got %d (%+v)", FeatureToolSchemaPattern, count, report.Losses)
		}
	})
}
