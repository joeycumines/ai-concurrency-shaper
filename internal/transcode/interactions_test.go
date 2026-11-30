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
}
