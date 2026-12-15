package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestSchemaCapabilitiesPreserveSupportedRequests(t *testing.T) {
	outputSchema := `{"type":"object","properties":{"name":{"type":"string"},"age":{"type":"integer"}},"required":["name","age"]}`
	for _, test := range []struct {
		name       string
		capability string
		feature    transcode.Feature
		target     string
		schema     string
		fields     string
	}{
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
					// Structured-output cases forward verbatim in every
					// setting (dialect-enforced strictness is a Note, never a
					// refusal); the extended_structured_outputs capability
					// only suppresses that Note.
					if err != nil {
						t.Fatalf("dialect-enforced strictness must never refuse: %v", err)
					}
					if !strings.Contains(string(rendered), test.schema) || !strings.Contains(string(rendered), `"strict":true`) {
						t.Fatalf("supported schema was changed or omitted: %s", rendered)
					}
					wantNote := setting != "enabled"
					foundNote := false
					for _, loss := range report.Losses {
						if loss.Feature == test.feature {
							if loss.Kind == transcode.NoteRecord {
								foundNote = true
							} else {
								t.Fatalf("supported schema reported a policy-gated loss: %+v", loss)
							}
						}
					}
					if foundNote != wantNote {
						t.Fatalf("setting=%s strict_defaults=%v: structured_output_strictness note present = %v, want %v (losses: %+v)",
							setting, strictDefaults, foundNote, wantNote, report.Losses)
					}
				})
			}
		}
	}
}
