package transcode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A Messages client that waits through a silent upstream is pinged after
// message_start and never after message_stop.
func TestAnthropicPingDuringSilence(t *testing.T) {
	policy := permissiveLossPolicy()
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		_, _ = pw.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"))
		time.Sleep(60 * time.Millisecond)
		_, _ = pw.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
	}()
	handler := NewTranscodeHandler(
		HandlerConfig{
			Mapping: Mapping{
				ClientProtocol:        ClientMessages,
				UpstreamProtocol:      UpstreamChatCompletions,
				ClientRoute:           RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
				UpstreamPath:          "/v1/chat/completions",
				ModelMap:              ModelMap{AllowIdentity: true},
				Auth:                  AuthPolicy{Mode: AuthNone},
				AllowedClientQuery:    map[string]struct{}{},
				LossPolicy:            policy,
				AnthropicPingInterval: 15 * time.Millisecond,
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
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       pr,
			}, nil
		},
		nil,
	)
	rec := httptest.NewRecorder()
	reqBody := `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"go"}]}`
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(reqBody)))
	body := rec.Body.String()
	startIdx := strings.Index(body, "event: message_start")
	pingIdx := strings.Index(body, "event: ping")
	stopIdx := strings.Index(body, "event: message_stop")
	if startIdx < 0 || pingIdx < 0 || stopIdx < 0 {
		t.Fatalf("missing expected events (start=%d ping=%d stop=%d):\n%s", startIdx, pingIdx, stopIdx, body)
	}
	if !(startIdx < pingIdx && pingIdx < stopIdx) {
		t.Fatalf("ping out of lifecycle bounds (start=%d ping=%d stop=%d)", startIdx, pingIdx, stopIdx)
	}
	if strings.LastIndex(body, "event: ping") > stopIdx {
		t.Fatalf("ping emitted after message_stop:\n%s", body)
	}
}
