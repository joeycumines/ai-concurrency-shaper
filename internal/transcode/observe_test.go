package transcode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestObserveValidatorLogsPrivacySafeFingerprintOnce(t *testing.T) {
	var logs []string
	obs := newObserveValidator(func(format string, args ...any) {
		logs = append(logs, format)
	})

	// Planted divergence: stop_sequences dropped on chat target without report.
	src := []byte(`{"model":"m","max_tokens":32,"stop_sequences":["SECRET_PROMPT_MARKER"],"messages":[{"role":"user","content":"SUPER_PRIVATE_USER_TEXT"}]}`)
	dst := []byte(`{"model":"up","max_completion_tokens":32,"messages":[{"role":"user","content":"SUPER_PRIVATE_USER_TEXT"}]}`)

	obs.observeRequest(ClientMessages, UpstreamChatCompletions, src, dst, ConversionReport{})
	obs.observeRequest(ClientMessages, UpstreamChatCompletions, src, dst, ConversionReport{})

	if len(logs) != 1 {
		t.Fatalf("expected deduplicated single log line, got %d: %v", len(logs), logs)
	}
	for _, line := range logs {
		if strings.Contains(line, "SUPER_PRIVATE_USER_TEXT") || strings.Contains(line, "SECRET_PROMPT_MARKER") {
			t.Fatalf("observe log leaked prompt content: %s", line)
		}
	}
}

func TestHandlerObserveModeDoesNotAlterBytes(t *testing.T) {
	mapping := messagesMapping(t, UpstreamChatCompletions)
	mapping.ModelMap = ModelMap{AllowIdentity: true}
	mapping.Auth = AuthPolicy{Mode: AuthNone}
	mapping.AllowedClientQuery = map[string]struct{}{}
	mapping.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{
		FeatureUsageCacheReadUnknown:  {},
		FeatureUsageCacheWriteUnknown: {},
		FeatureUsageReasoningUnknown:  {},
	}}
	mapping.VerifyMode = "observe"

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
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)),
			}, nil
		},
		nil,
	)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"ping"}]}`))
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pong"`) {
		t.Fatalf("observe mode altered exchange: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
