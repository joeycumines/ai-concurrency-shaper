package transcode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeminiInteractionsClientAndUpstreamEndToEnd(t *testing.T) {
	allAllowed := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, e := range lossRegistry {
		allAllowed.Allowed[e.Key] = struct{}{}
	}

	t.Run("interactions_client_to_chat_upstream", func(t *testing.T) {
		h := NewTranscodeHandler(
			HandlerConfig{
				Mapping: Mapping{
					ClientProtocol:     ClientGeminiInteractions,
					UpstreamProtocol:   UpstreamChatCompletions,
					ClientRoute:        RouteKey{Method: http.MethodPost, Path: "/v1beta/interactions"},
					UpstreamPath:       "/v1/chat/completions",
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
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)),
				}, nil
			},
			nil,
		)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1beta/interactions", bytes.NewBufferString(`{"model":"gemini-3.5-flash-lite","input":"ping"}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"model_output"`) || !strings.Contains(rec.Body.String(), `"pong"`) {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("responses_client_to_interactions_upstream", func(t *testing.T) {
		h := NewTranscodeHandler(
			HandlerConfig{
				Mapping: Mapping{
					ClientProtocol:     ClientResponses,
					UpstreamProtocol:   UpstreamGeminiInteractions,
					ClientRoute:        RouteKey{Method: http.MethodPost, Path: "/v1/responses"},
					UpstreamPath:       "/v1beta/interactions",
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
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"int_1","model":"gemini-3.5-flash-lite","status":"completed","steps":[{"type":"model_output","text":"hello"}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`)),
				}, nil
			},
			nil,
		)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"gemini-3.5-flash-lite","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"hello"`) {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("messages_client_to_interactions_upstream", func(t *testing.T) {
		h := NewTranscodeHandler(
			HandlerConfig{
				Mapping: Mapping{
					ClientProtocol:     ClientMessages,
					UpstreamProtocol:   UpstreamGeminiInteractions,
					ClientRoute:        RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
					UpstreamPath:       "/v1beta/interactions",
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
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"int_2","model":"gemini-3.5-flash-lite","status":"completed","steps":[{"type":"model_output","text":"from-interactions"}],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}`)),
				}, nil
			},
			nil,
		)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"gemini-3.5-flash-lite","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"from-interactions"`) {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestInteractionsStrictDecodeLossGatingAndStreaming(t *testing.T) {
	// Unknown field inside input step must be rejected strictly.
	if _, err := DecodeInteractionsRequest([]byte(`{"model":"m","input":[{"type":"user_input","text":"hi","bogus":1}]}`), StrictLossPolicy()); err == nil {
		t.Fatal("expected unknown field inside input step to fail strict decode")
	}
	// Contradictory union arm on user_input must be rejected.
	if _, err := DecodeInteractionsRequest([]byte(`{"model":"m","input":[{"type":"user_input","text":"hi","call_id":"c1"}]}`), StrictLossPolicy()); err == nil {
		t.Fatal("expected contradictory union arm on user_input to fail")
	}
	// Non-function tool type must be rejected.
	if _, err := DecodeInteractionsRequest([]byte(`{"model":"m","input":"hi","tools":[{"type":"code_execution","name":"ce"}]}`), StrictLossPolicy()); err == nil {
		t.Fatal("expected non-function tool type to fail")
	}

	// RenderInteractionsRequest must refuse non-portable controls under strict policy (never silent drop).
	req := CanonicalRequest{
		ClientModel: "m",
		Turns:       []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
		Metadata:    map[string]string{"k": "v"},
	}
	if _, _, err := RenderInteractionsRequest(req, &ExchangeContext{LossPolicy: StrictLossPolicy()}); err == nil {
		t.Fatal("expected strict policy to refuse metadata in RenderInteractionsRequest")
	}

	// RenderInteractionsResponse must preserve incomplete status.
	incompleteBytes, _, err := RenderInteractionsResponse(CanonicalResponse{
		ID:     "int_inc",
		Model:  "m",
		Status: CanonicalResponseIncomplete,
		Items:  []CanonicalResponseItem{&CanonicalMessageItem{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "partial"}}}},
	}, &ExchangeContext{LossPolicy: StrictLossPolicy()})
	if err != nil {
		t.Fatalf("RenderInteractionsResponse: %v", err)
	}
	if !strings.Contains(string(incompleteBytes), `"status":"incomplete"`) {
		t.Fatalf("expected status incomplete, got %s", string(incompleteBytes))
	}

	// Streaming: interactionsToResponsesConverter emits real non-empty lifecycle frames.
	rConv := newInteractionsToResponsesConverter("resp_1", "m", 1234)
	b1, err := rConv.Convert(SSEEvent{Data: []byte(`{"event_type":"interaction.created","interaction":{"id":"int_1"}}`)})
	if err != nil || len(b1.Events) < 2 {
		t.Fatalf("created batch: err=%v events=%d", err, len(b1.Events))
	}
	b2, err := rConv.Convert(SSEEvent{Data: []byte(`{"event_type":"step.delta","delta":{"type":"text","text":"hello"}}`)})
	if err != nil || len(b2.Events) < 3 {
		t.Fatalf("delta batch: err=%v events=%d", err, len(b2.Events))
	}
	b3, err := rConv.Convert(SSEEvent{Data: []byte(`{"event_type":"interaction.completed"}`)})
	if err != nil || !b3.Terminal || len(b3.Events) < 4 {
		t.Fatalf("completed batch: err=%v terminal=%v events=%d", err, b3.Terminal, len(b3.Events))
	}

	// Streaming: interactionsToMessagesConverter emits real Anthropic SSE frames.
	mConv := newInteractionsToMessagesConverter("msg_1", "m")
	mb1, err := mConv.Convert(SSEEvent{Data: []byte(`{"event_type":"step.delta","delta":{"type":"text","text":"yo"}}`)})
	if err != nil || len(mb1.Events) < 3 {
		t.Fatalf("messages delta batch: err=%v events=%d", err, len(mb1.Events))
	}
	mb2, err := mConv.Convert(SSEEvent{Data: []byte(`{"event_type":"interaction.completed"}`)})
	if err != nil || !mb2.Terminal || len(mb2.Events) < 3 {
		t.Fatalf("messages completed batch: err=%v terminal=%v events=%d", err, mb2.Terminal, len(mb2.Events))
	}
}
