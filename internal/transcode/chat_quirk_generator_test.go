package transcode

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type chatQuirkCase struct {
	name            string
	missingObject   bool
	missingIndex    bool
	interleaveText  bool
	nullFields      bool
	duplicateFinish bool
	usageInTail     bool
}

func generateChatQuirkStream(c chatQuirkCase) string {
	objField := `"object":"chat.completion.chunk",`
	if c.missingObject {
		objField = ""
	}
	nullExtras := ""
	if c.nullFields {
		nullExtras = `,"refusal":null,"reasoning_content":null`
	}
	idxField := `"index":0,`
	if c.missingIndex {
		idxField = ""
	}
	chunk := func(delta, finish, usage string) string {
		var b strings.Builder
		b.WriteString(`data: {"id":"chatcmpl_q",`)
		b.WriteString(objField)
		b.WriteString(`"created":1700000000,"model":"q-model","choices":[`)
		if delta != "" || finish != "" {
			b.WriteString(`{"index":0,"delta":`)
			if delta == "" {
				b.WriteString(`{}`)
			} else {
				b.WriteString(delta)
			}
			b.WriteString(`,"finish_reason":`)
			if finish == "" {
				b.WriteString(`null`)
			} else {
				b.WriteString(`"` + finish + `"`)
			}
			b.WriteString(`}`)
		}
		b.WriteString(`]`)
		if usage != "" {
			b.WriteString(`,"usage":` + usage)
		}
		b.WriteString("}\n\n")
		return b.String()
	}

	usageJSON := `{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}`
	var out strings.Builder
	out.WriteString(chunk(`{"role":"assistant","content":"hi"`+nullExtras+`}`, "", ""))
	out.WriteString(chunk(`{"tool_calls":[{`+idxField+`"id":"call_q","type":"function","function":{"name":"lookup","arguments":"{\"k\":"}}]}`, "", ""))
	if c.interleaveText {
		out.WriteString(chunk(`{"content":" there"`+nullExtras+`}`, "", ""))
	}
	out.WriteString(chunk(`{"tool_calls":[{`+idxField+`"function":{"arguments":"\"v\"}"}}]}`, "", ""))

	finishUsage := ""
	if !c.usageInTail {
		finishUsage = usageJSON
	}
	out.WriteString(chunk(`{}`, "tool_calls", finishUsage))
	if c.duplicateFinish {
		out.WriteString(chunk(`{}`, "tool_calls", usageJSON))
	} else if c.usageInTail {
		out.WriteString(chunk("", "", usageJSON))
	}
	out.WriteString("data: [DONE]\n\n")
	return out.String()
}

func TestChatProviderQuirkGeneratorAllDirections(t *testing.T) {
	quirks := []chatQuirkCase{
		{name: "baseline"},
		{name: "missing_object", missingObject: true},
		{name: "missing_index", missingIndex: true},
		{name: "interleave_text", interleaveText: true},
		{name: "null_fields", nullFields: true},
		{name: "duplicate_finish", duplicateFinish: true},
		{name: "usage_in_tail", usageInTail: true},
		{
			name:            "all_quirks_combined",
			missingObject:   true,
			missingIndex:    true,
			interleaveText:  true,
			nullFields:      true,
			duplicateFinish: true,
			usageInTail:     true,
		},
	}

	type direction struct {
		name           string
		clientProtocol ClientProtocol
		path           string
		reqBody        string
		verify         func(t *testing.T, body string, c chatQuirkCase)
	}

	directions := []direction{
		{
			name:           "messages_chat",
			clientProtocol: ClientMessages,
			path:           "/v1/messages",
			reqBody:        `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"go"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`,
			verify: func(t *testing.T, body string, c chatQuirkCase) {
				got := accumulateMessages(t, body)
				if got.failed != "" || !got.finished {
					t.Fatalf("messages stream failed: %+v\n%s", got, body)
				}
				if got.tools["lookup"] != `{"k":"v"}` {
					t.Fatalf("tool args = %q, want {\"k\":\"v\"}", got.tools["lookup"])
				}
				wantText := "hi"
				if c.interleaveText {
					wantText = "hi there"
				}
				if got.text != wantText {
					t.Fatalf("text = %q, want %q", got.text, wantText)
				}
			},
		},
		{
			name:           "responses_chat",
			clientProtocol: ClientResponses,
			path:           "/v1/responses",
			reqBody:        `{"model":"m","stream":true,"input":[{"role":"user","content":[{"type":"input_text","text":"go"}]}],"tools":[{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object"}}]}`,
			verify: func(t *testing.T, body string, c chatQuirkCase) {
				if !strings.Contains(body, "event: response.completed") {
					t.Fatalf("missing response.completed:\n%s", body)
				}
				if !strings.Contains(body, `\"k\":\"v\"`) {
					t.Fatalf("missing complete tool args:\n%s", body)
				}
				if strings.Contains(body, "event: error") || strings.Contains(body, "response.failed") {
					t.Fatalf("unexpected error terminal:\n%s", body)
				}
			},
		},
		{
			name:           "gemini_chat",
			clientProtocol: ClientGemini,
			path:           "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
			reqBody:        `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"OBJECT"}}]}]}`,
			verify: func(t *testing.T, body string, c chatQuirkCase) {
				if !strings.Contains(body, `"functionCall"`) || !strings.Contains(body, `"k":"v"`) {
					t.Fatalf("missing complete gemini functionCall:\n%s", body)
				}
				if !strings.Contains(body, `"finishReason":"STOP"`) {
					t.Fatalf("missing STOP finishReason:\n%s", body)
				}
			},
		},
	}

	policy := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureUsageUnknown:           {},
		FeatureUsageCacheReadUnknown:  {},
		FeatureUsageCacheWriteUnknown: {},
		FeatureUsageReasoningUnknown:  {},
	}}

	for _, dir := range directions {
		for _, q := range quirks {
			t.Run(dir.name+"/"+q.name, func(t *testing.T) {
				sse := generateChatQuirkStream(q)
				clientPath := dir.path
				if dir.clientProtocol == ClientGemini {
					clientPath = "/v1beta/models/{model}:generateContent"
				}
				mapping := Mapping{
					ClientProtocol:     dir.clientProtocol,
					UpstreamProtocol:   UpstreamChatCompletions,
					ClientRoute:        RouteKey{Method: http.MethodPost, Path: clientPath},
					UpstreamPath:       "/v1/chat/completions",
					ModelMap:           ModelMap{AllowIdentity: true},
					Auth:               AuthPolicy{Mode: AuthNone},
					AllowedClientQuery: map[string]struct{}{},
					LossPolicy:         policy,
				}
				handler := NewTranscodeHandler(
					HandlerConfig{
						Mapping:  mapping,
						Upstream: mustParseURL(t, "https://upstream.example"),
						BodyLimits: BodyLimits{
							AcceptedRequestBytes:    1 << 20,
							SuccessfulResponseBytes: 1 << 20,
						},
					},
					func(*http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sse)),
						}, nil
					},
					nil,
				)
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, dir.path, bytes.NewBufferString(dir.reqBody))
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					var errObj map[string]any
					_ = json.Unmarshal(rec.Body.Bytes(), &errObj)
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				dir.verify(t, rec.Body.String(), q)
			})
		}
	}
}
