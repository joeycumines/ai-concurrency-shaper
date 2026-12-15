package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestSchemaCapabilitiesPreserveSupportedRequests(t *testing.T) {
	values := make([]string, 300)
	for i := range values {
		values[i] = fmt.Sprintf("%03d%s", i, strings.Repeat("x", 97))
	}
	enum, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	toolSchema := `{"type":"object","properties":{"choice":{"type":"string","enum":` + string(enum) + `}},"required":["choice"],"additionalProperties":false}`
	negatedToolSchema := `{"type":"object","properties":{"choice":{"type":"string","not":{"enum":` + string(enum) + `}}},"required":["choice"],"additionalProperties":false}`
	outputSchema := `{"type":"object","properties":{"name":{"type":"string"},"age":{"type":"integer"}},"required":["name","age"]}`
	for _, test := range []struct {
		name       string
		capability string
		feature    transcode.Feature
		target     string
		schema     string
		fields     string
	}{
		{"chat tool enum", "large_tool_enums", transcode.FeatureToolSchemaEnumSize, "chat", toolSchema,
			`,"tools":[{"name":"pick","input_schema":` + toolSchema + `}]`},
		{"chat negated tool enum", "large_tool_enums", transcode.FeatureToolSchemaEnumSize, "chat", negatedToolSchema,
			`,"tools":[{"name":"pick","input_schema":` + negatedToolSchema + `}]`},
		{"responses tool enum", "large_tool_enums", transcode.FeatureToolSchemaEnumSize, "responses", toolSchema,
			`,"tools":[{"name":"pick","input_schema":` + toolSchema + `}]`},
		{"responses negated tool enum", "large_tool_enums", transcode.FeatureToolSchemaEnumSize, "responses", negatedToolSchema,
			`,"tools":[{"name":"pick","input_schema":` + negatedToolSchema + `}]`},
		{"chat structured output", "extended_structured_outputs", transcode.FeatureStructuredOutputStrictness, "chat", outputSchema,
			`,"output_config":{"format":{"type":"json_schema","schema":` + outputSchema + `}}`},
		{"responses structured output", "extended_structured_outputs", transcode.FeatureStructuredOutputStrictness, "responses", outputSchema,
			`,"output_config":{"format":{"type":"json_schema","schema":` + outputSchema + `}}`},
	} {
		for _, strictDefaults := range []bool{false, true} {
			for _, setting := range []string{"unset", "enabled", "negated"} {
				t.Run(fmt.Sprintf("%s/strict_defaults=%v/%s", test.name, strictDefaults, setting), func(t *testing.T) {
					args := []string{
						"-upstream", "https://api.example.com",
						"-transcode-messages-" + test.target,
						"-transcode-allow-loss", "!" + string(test.feature),
					}
					if strictDefaults {
						args = append(args, "-transcode-strict-defaults", "-transcode-chat-capability", "structured_outputs")
						if test.target == "responses" {
							args = append(args, "-transcode-allow-loss", "tool_schema_strictness")
						}
					}
					if setting == "enabled" {
						args = append(args, "-transcode-chat-capability", test.capability)
					} else if setting == "negated" {
						args = append(args, "-transcode-chat-capability", "!"+test.capability)
					}
					cfg, err := Parse(args)
					if err != nil {
						t.Fatal(err)
					}
					if err := cfg.ResolveAndValidate(); err != nil {
						t.Fatal(err)
					}
					mapping := cfg.Providers[0].TranscodeMappings()[0].Mapping
					body := `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]` + test.fields + `}`
					decoded, err := transcode.DecodeMessagesRequest([]byte(body), mapping.LossPolicy)
					if err != nil {
						t.Fatal(err)
					}
					context := &transcode.ExchangeContext{
						UpstreamModel: "m",
						LossPolicy:    mapping.LossPolicy,
						Capabilities:  mapping.ChatCapabilities,
					}
					var rendered []byte
					var report transcode.ConversionReport
					if test.target == "chat" {
						rendered, report, err = transcode.RenderChatRequest(decoded.Request, context, mapping.ChatCapabilities)
					} else {
						rendered, report, err = transcode.RenderResponsesRequest(decoded.Request, context)
					}
					if setting != "enabled" {
						if err == nil || !strings.Contains(err.Error(), string(test.feature)) {
							t.Fatalf("error = %v, want refusal of %s", err, test.feature)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(string(rendered), test.schema) {
						t.Fatal("supported schema was changed or omitted")
					}
					if test.feature == transcode.FeatureStructuredOutputStrictness && !strings.Contains(string(rendered), `"strict":true`) {
						t.Fatal("structured-output enforcement was weakened")
					}
					for _, loss := range report.Losses {
						if loss.Feature == test.feature {
							t.Fatalf("supported schema reported a conversion: %+v", loss)
						}
					}
				})
			}
		}
	}
}
