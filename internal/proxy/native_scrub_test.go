package proxy

import (
	"bytes"
	"io"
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

func TestNativeMessagesRouteScrubsProxyOwnedReasoningSignatures(t *testing.T) {
	var upstreamBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		upstreamBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-real","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(
		WithUpstream(u),
		WithMatcher(route.NewMatcher(nil)),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(metrics.NewCollector()),
		WithNativeRoutes(NativeRoute{
		RouteKey: transcode.RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
		Protocol: transcode.NativeMessages,
		ModelMap: transcode.ModelMap{
			Exact: map[string]transcode.ModelMapping{
				"claude-alias": {
					UpstreamModel:       "claude-real",
					ClientResponseModel: "claude-alias",
					Via:                 transcode.NativeMessages,
				},
			},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}

	reqBody := `{"model":"claude-alias","max_tokens":32,"messages":[{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"proxy synth","signature":"` + transcode.SyntheticThinkingSignature + `"},` +
		`{"type":"thinking","thinking":"","signature":"` + transcode.ReasoningEnvelopePrefix + `payload.mac"},` +
		`{"type":"text","text":"hello"}]}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(reqBody))
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(upstreamBody), transcode.SyntheticThinkingSignature) ||
		strings.Contains(string(upstreamBody), transcode.ReasoningEnvelopePrefix) {
		t.Fatalf("proxy-owned signature leaked to native upstream: %s", upstreamBody)
	}
	if !strings.Contains(string(upstreamBody), `"claude-real"`) || !strings.Contains(string(upstreamBody), `"hello"`) {
		t.Fatalf("expected rewritten model and preserved text, got: %s", upstreamBody)
	}
}
