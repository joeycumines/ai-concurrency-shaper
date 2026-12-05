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
	for _, schema := range []string{
		`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`,
		// An upstream that cannot enforce optional properties owns that
		// rejection. The gateway must not weaken or rewrite the schema.
		`{"type":"object","properties":{"answer":{"type":"string"}}}`,
	} {
		for _, source := range []struct {
			name string
			body string
			want bool
		}{
			{"messages", `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":` + schema + `}}}`, true},
			{"gemini", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"responseMimeType":"application/json","responseJsonSchema":` + schema + `}}`, true},
			{"interactions", `{"model":"m","input":"hi","response_format":{"type":"text","mime_type":"application/json","schema":` + schema + `}}`, true},
			{"responses strict", `{"model":"m","input":"hi","text":{"format":{"type":"json_schema","name":"response","schema":` + schema + `,"strict":true}}}`, true},
			{"responses best effort", `{"model":"m","input":"hi","text":{"format":{"type":"json_schema","name":"response","schema":` + schema + `,"strict":false}}}`, false},
		} {
			t.Run(source.name+"/"+schema, func(t *testing.T) {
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
					t.Run(target, func(t *testing.T) {
						ctx := &ExchangeContext{UpstreamModel: "m", LossPolicy: StrictLossPolicy()}
						var rendered []byte
						var report ConversionReport
						if target == "chat" {
							rendered, report, err = RenderChatRequest(decoded.Request, ctx, ChatCapabilities{StructuredOutputs: true})
						} else {
							rendered, report, err = RenderResponsesRequest(decoded.Request, ctx)
						}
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
						if sub(format, "strict") != source.want || !strings.Contains(string(rendered), schema) {
							t.Fatalf("schema or enforcement changed: %s", rendered)
						}
						if reportHasFeature(report, FeatureStructuredOutput) {
							t.Fatalf("lossless schema carriage reported a loss or weakening: %+v", report)
						}
					})
				}
			})
		}
	}
}
