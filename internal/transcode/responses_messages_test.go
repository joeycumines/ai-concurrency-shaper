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

func TestResponsesToMessagesNonStreamingAndStreaming(t *testing.T) {
	allAllowed := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, e := range lossRegistry {
		allAllowed.Allowed[e.Key] = struct{}{}
	}

	makeHandler := func(rt RoundTrip) *TranscodeHandler {
		return NewTranscodeHandler(
			HandlerConfig{
				Mapping: Mapping{
					ClientProtocol:     ClientResponses,
					UpstreamProtocol:   UpstreamMessages,
					ClientRoute:        RouteKey{Method: http.MethodPost, Path: "/v1/responses"},
					UpstreamPath:       "/v1/messages",
					ModelMap:           ModelMap{AllowIdentity: true},
					Auth:               AuthPolicy{Mode: AuthNone},
					AllowedClientQuery: map[string]struct{}{},
					LossPolicy:         allAllowed,
				},
				Upstream: mustParseURL(t, "https://upstream.example"),
				BodyLimits: BodyLimits{
					AcceptedRequestBytes:    1 << 20,
					SuccessfulResponseBytes: 1 << 20,
				},
			},
			rt,
			nil,
		)
	}

	t.Run("non_streaming_tool_call_and_text", func(t *testing.T) {
		var gotUpstreamPath string
		var gotUpstreamBody []byte
		h := makeHandler(func(r *http.Request) (*http.Response, error) {
			gotUpstreamPath = r.URL.Path
			gotUpstreamBody, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{
					"id": "msg_1",
					"type": "message",
					"role": "assistant",
					"model": "claude-sonnet-4-5",
					"content": [
						{"type": "text", "text": "checking"},
						{"type": "tool_use", "id": "toolu_1", "name": "lookup", "input": {"k": "v"}}
					],
					"stop_reason": "tool_use",
					"usage": {"input_tokens": 12, "output_tokens": 8}
				}`)),
			}, nil
		})

		reqBody := `{
			"model": "claude-sonnet-4-5",
			"max_output_tokens": 128,
			"instructions": "Be concise.",
			"input": [{"role": "user", "content": [{"type": "input_text", "text": "find k"}]}],
			"tools": [{"type": "function", "name": "lookup", "strict": false, "parameters": {"type": "object", "properties": {"k": {"type": "string"}}}}]
		}`
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(reqBody)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if gotUpstreamPath != "/v1/messages" {
			t.Fatalf("upstream path = %q, want /v1/messages", gotUpstreamPath)
		}
		if !strings.Contains(string(gotUpstreamBody), `"max_tokens":128`) || !strings.Contains(string(gotUpstreamBody), `"Be concise."`) {
			t.Fatalf("unexpected upstream body: %s", gotUpstreamBody)
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp["status"] != "completed" {
			t.Fatalf("status = %v, body=%s", resp["status"], rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"function_call"`) || !strings.Contains(rec.Body.String(), `"toolu_1"`) {
			t.Fatalf("missing function_call in responses reply: %s", rec.Body.String())
		}
	})

	t.Run("streaming_sse_text_and_tool_call", func(t *testing.T) {
		sse := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"pong"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n")

		h := makeHandler(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})

		reqBody := `{"model":"claude-sonnet-4-5","max_output_tokens":64,"stream":true,"input":[{"role":"user","content":[{"type":"input_text","text":"ping"}]}]}`
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(reqBody)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		out := rec.Body.String()
		for _, want := range []string{"event: response.created", "event: response.output_text.delta", `"pong"`, "event: response.completed"} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %q in Responses SSE:\n%s", want, out)
			}
		}
	})
}
