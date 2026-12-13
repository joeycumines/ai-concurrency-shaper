package transcode

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestStoragePreferenceReachesUpstreamAndContinuity(t *testing.T) {
	for _, direction := range modelDirections() {
		if direction.client.protocol != ClientResponses && direction.client.protocol != ClientInteractions {
			continue
		}
		for _, preference := range []string{"absent", "false", "true"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/store=%s/stream=%v", direction.name(), preference, stream), func(t *testing.T) {
					request := obj{"model": "m", "input": "hi", "stream": stream}
					if direction.client.protocol == ClientResponses {
						request["max_output_tokens"] = 64
					} else {
						request["generation_config"] = obj{"max_output_tokens": 64}
					}
					if preference != "absent" {
						request["store"] = preference == "true"
					}
					reply := modelReply{Blocks: []modelBlock{{Kind: modelText, Text: "answer"}}, Stop: "end", Usage: modelUsage{Input: 1, Output: 1}}
					body, contentType := direction.upstream.batch(reply), "application/json"
					if stream {
						body, contentType = strings.Join(direction.upstream.stream(reply, splitWhole), ""), "text/event-stream"
					}
					store := NewContinuityStore(ContinuityConfig{})
					var sent []byte
					var outcome Outcome
					h := NewTranscodeHandler(HandlerConfig{
						Mapping: direction.mapping(), Upstream: mustParseURL(t, "https://upstream.example"),
						Continuity: store, ContinuityKey: "provider",
					}, func(r *http.Request) (*http.Response, error) {
						var err error
						sent, err = io.ReadAll(r.Body)
						if err != nil {
							return nil, err
						}
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
					}, func(o Outcome) { outcome = o })
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, direction.client.path, strings.NewReader(modelJSON(request))))
					if rec.Code != http.StatusOK || !outcome.DownstreamComplete || outcome.UpstreamFailure || outcome.LocalFailure {
						t.Fatalf("exchange failed: status=%d outcome=%+v body=%s", rec.Code, outcome, rec.Body)
					}
					var upstream struct {
						Store *bool `json:"store"`
					}
					if err := json.Unmarshal(sent, &upstream); err != nil {
						t.Fatal(err)
					}
					var want *bool
					switch direction.upstream.protocol {
					case UpstreamChatCompletions, UpstreamResponses:
						if preference == "false" || (preference == "true" && direction.client.protocol == ClientResponses) {
							want = new(preference == "true")
						}
					case UpstreamInteractions:
						want = new(false) // This target is always rendered statelessly.
					}
					if (want == nil) != (upstream.Store == nil) || (want != nil && upstream.Store != nil && *want != *upstream.Store) {
						t.Fatalf("upstream storage preference = %v, want %v: %s", upstream.Store, want, sent)
					}
					wantRetained := 1
					if preference == "false" {
						wantRetained = 0
					}
					if got := store.Len(); got != wantRetained {
						t.Fatalf("retained %d conversations, want %d", got, wantRetained)
					}
				})
			}
		}
	}
}

func TestStructuredOutputEnforcementSurvivesOpenAIRendering(t *testing.T) {
	strictSchema := `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`
	optionalPropSchema := `{"type":"object","properties":{"ok":{"type":"boolean"},"reason":{"type":"string"},"impossible":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`
	openObjectSchema := `{"properties":{"name":{"title":"Name","type":"string"},"age":{"title":"Age","type":"integer"}},"required":["name","age"],"title":"People","type":"object"}`

	for _, schemaCase := range []struct {
		name           string
		schema         string
		openAIStrictOK bool
	}{
		{"openai-strict-compatible", strictSchema, true},
		{"string-min-length", `{"type":"object","properties":{"answer":{"type":"string","minLength":1}},"required":["answer"],"additionalProperties":false}`, true},
		{"string-max-length", `{"type":"object","properties":{"answer":{"type":"string","maxLength":8}},"required":["answer"],"additionalProperties":false}`, true},
		{"nullable-string-length-bounds", `{"type":"object","properties":{"answer":{"type":["string","null"],"minLength":0,"maxLength":8}},"required":["answer"],"additionalProperties":false}`, true},
		{"optional-properties", optionalPropSchema, false},
		// Ordinary Pydantic models omit additionalProperties:false. Providers
		// such as vLLM support these schemas directly through response_format.
		{"open-object", openObjectSchema, false},
	} {
		for _, source := range []struct {
			name     string
			body     string
			explicit bool
			want     bool
		}{
			{"messages", `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":` + schemaCase.schema + `}}}`, false, true},
			{"gemini", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"responseMimeType":"application/json","responseJsonSchema":` + schemaCase.schema + `}}`, false, true},
			{"interactions", `{"model":"m","input":"hi","response_format":{"type":"text","mime_type":"application/json","schema":` + schemaCase.schema + `}}`, false, true},
			{"responses strict", `{"model":"m","input":"hi","text":{"format":{"type":"json_schema","name":"response","schema":` + schemaCase.schema + `,"strict":true}}}`, true, true},
			{"responses best effort", `{"model":"m","input":"hi","text":{"format":{"type":"json_schema","name":"response","schema":` + schemaCase.schema + `,"strict":false}}}`, true, false},
		} {
			t.Run(source.name+"/"+schemaCase.name, func(t *testing.T) {
				var decoded DecodeResult
				var err error
				switch source.name {
				case "messages":
					decoded, err = DecodeMessagesRequest([]byte(source.body), StrictLossPolicy())
				case "gemini":
					decoded, _, err = DecodeGeminiRequest([]byte(source.body), StrictLossPolicy(), UpstreamResponses)
				case "interactions":
					decoded, _, err = DecodeInteractionsRequest([]byte(source.body), StrictLossPolicy())
				default:
					decoded, _, err = DecodeResponsesRequest([]byte(source.body), StrictLossPolicy())
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, target := range []string{"chat", "responses"} {
					for _, extendedSchema := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/extended=%t", target, extendedSchema), func(t *testing.T) {
							// Dialect-enforced schemas outside the OpenAI subset
							// forward verbatim with a Note under every policy.
							needsDowngrade := !extendedSchema && !source.explicit && source.want && !schemaCase.openAIStrictOK
							render := func(policy LossPolicy) ([]byte, ConversionReport, error) {
								ctx := &ExchangeContext{UpstreamModel: "m", LossPolicy: policy}
								capabilities := ChatCapabilities{StructuredOutputs: true, ExtendedStructuredOutputs: extendedSchema}
								if target == "chat" {
									// Chat reads its explicit capability argument; Responses
									// uses the exchange context's capability carrier.
									return RenderChatRequest(decoded.Request, ctx, capabilities)
								}
								ctx.Capabilities = capabilities
								return RenderResponsesRequest(decoded.Request, ctx)
							}

							if needsDowngrade {
								for name, policy := range map[string]LossPolicy{
									"strict":   StrictLossPolicy(),
									"approved": {Allowed: map[Feature]struct{}{FeatureStructuredOutputStrictness: {}}},
								} {
									rendered, report, err := render(policy)
									if err != nil {
										t.Fatalf("%s: dialect-enforced strictness must never refuse locally: %v", name, err)
									}
									var doc obj
									if err := json.Unmarshal(rendered, &doc); err != nil {
										t.Fatal(err)
									}
									format := sub(doc, "text", "format")
									if target == "chat" {
										format = sub(doc, "response_format", "json_schema")
									}
									if sub(format, "strict") != true || !strings.Contains(string(rendered), schemaCase.schema) {
										t.Fatalf("%s: expected verbatim strict:true with byte-exact schema: %s", name, rendered)
									}
									if !reportHasAt(report, FeatureStructuredOutputStrictness, "structured_output.strict") {
										t.Fatalf("%s: report = %+v, want %s note at structured_output.strict", name, report.Losses, FeatureStructuredOutputStrictness)
									}
								}
								return
							}

							for _, approved := range []bool{false, true} {
								t.Run(fmt.Sprintf("allow_strictness_loss=%t", approved), func(t *testing.T) {
									policy := StrictLossPolicy()
									if approved {
										policy = LossPolicy{Allowed: map[Feature]struct{}{FeatureStructuredOutputStrictness: {}}}
									}
									rendered, report, err := render(policy)
									if err != nil {
										t.Fatal(err)
									}
									var doc obj
									if err := json.Unmarshal(rendered, &doc); err != nil {
										t.Fatal(err)
									}
									format := sub(doc, "text", "format")
									if target == "chat" {
										format = sub(doc, "response_format", "json_schema")
									}
									if sub(format, "strict") != source.want || !strings.Contains(string(rendered), schemaCase.schema) {
										t.Fatalf("schema or enforcement changed: %s", rendered)
									}
									if reportHasFeature(report, FeatureStructuredOutput) {
										t.Fatalf("lossless schema carriage reported a structured-output loss: %+v", report)
									}
									// With extended schemas enabled, forwarding needs no
									// OpenAI-subset warning. Otherwise an explicit strict:true
									// outside the subset still forwards with a note.
									explicitIncompatible := !extendedSchema && source.explicit && source.want && !schemaCase.openAIStrictOK
									if explicitIncompatible {
										found := false
										for _, loss := range report.Losses {
											if loss.Feature == FeatureStructuredOutputStrictness && loss.Kind == NoteRecord && loss.Path == "structured_output.strict" {
												found = true
											}
										}
										if !found {
											t.Fatalf("explicit incompatible strict:true must record a Note: %+v", report.Losses)
										}
									} else if reportHasFeature(report, FeatureStructuredOutputStrictness) {
										t.Fatalf("lossless schema carriage reported a strictness record: %+v", report)
									}
								})
							}
						})
					}
				}
			})
		}
	}
}

func TestExtendedStructuredOutputsDoesNotEnableChatFormat(t *testing.T) {
	request := CanonicalRequest{
		ClientModel: "m",
		Turns:       []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
		StructuredOutput: &CanonicalStructuredOutput{
			Name:   "response",
			Schema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`),
			Strict: true,
		},
	}
	capabilities := ChatCapabilities{ExtendedStructuredOutputs: true}
	ctx := &ExchangeContext{LossPolicy: StrictLossPolicy()}
	if _, _, err := RenderChatRequest(request, ctx, capabilities); err == nil || !strings.Contains(err.Error(), `"`+string(FeatureStructuredOutput)+`"`) {
		t.Fatalf("withdrawn structured_outputs must reject without approval: %v", err)
	}
	ctx.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{FeatureStructuredOutput: {}}}
	rendered, report, err := RenderChatRequest(request, ctx, capabilities)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rendered), `"response_format"`) {
		t.Fatalf("extended schemas enabled a withdrawn response_format: %s", rendered)
	}
	if !reportHasFeature(report, FeatureStructuredOutput) || reportHasFeature(report, FeatureStructuredOutputStrictness) {
		t.Fatalf("report = %+v, want only the structured-output loss", report)
	}
}
