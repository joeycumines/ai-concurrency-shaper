package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestTranscodedMessagesCountTokensReturns501WithoutPanic(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"upstream":"reached"}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	msgRoute, _ := transcode.NewRouteKey(http.MethodPost, "/v1/messages")
	respRoute, _ := transcode.NewRouteKey(http.MethodPost, "/v1/responses")
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher(nil)),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(metrics.NewCollector()),
		WithTranscodeMapping(TranscodeMapping{
			Mapping: transcode.Mapping{
				ClientRoute:      msgRoute,
				ClientProtocol:   transcode.ClientMessages,
				UpstreamProtocol: transcode.UpstreamChatCompletions,
				UpstreamPath:     "/v1/chat/completions",
				LossPolicy:       transcode.StrictLossPolicy(),
				ModelMap: transcode.ModelMap{
					Exact: map[string]transcode.ModelMapping{
						"m": {UpstreamModel: "m", ClientResponseModel: "m"},
					},
				},
			},
		}),
		WithTranscodeMapping(TranscodeMapping{
			Mapping: transcode.Mapping{
				ClientRoute:      respRoute,
				ClientProtocol:   transcode.ClientResponses,
				UpstreamProtocol: transcode.UpstreamChatCompletions,
				UpstreamPath:     "/v1/chat/completions",
				LossPolicy:       transcode.StrictLossPolicy(),
				ModelMap: transcode.ModelMap{
					Exact: map[string]transcode.ModelMapping{
						"m": {UpstreamModel: "m", ClientResponseModel: "m"},
					},
				},
			},
		}),
	)
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	// POST /v1/messages/count_tokens must return 501 Anthropic error without panicking.
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"m","messages":[]}`))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("messages count_tokens status = %d, want 501 (body=%s)", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal 501 body: %v", err)
	}
	if payload["type"] != "error" {
		t.Fatalf("unexpected 501 payload: %v", payload)
	}

	// POST /v1/responses/count_tokens is NOT a Messages route and must pass through to upstream.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/responses/count_tokens", strings.NewReader(`{}`))
	rec2 := httptest.NewRecorder()
	p.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("responses count_tokens status = %d, want 200 passthrough", rec2.Code)
	}

	// HEAD /api/hello on a proxy serving transcoded Messages routes returns 200 OK cleanly.
	req3 := httptest.NewRequest(http.MethodHead, "/api/hello", nil)
	rec3 := httptest.NewRecorder()
	p.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || rec3.Body.Len() != 0 {
		t.Fatalf("HEAD /api/hello status=%d bodyLen=%d, want 200 empty", rec3.Code, rec3.Body.Len())
	}
}
