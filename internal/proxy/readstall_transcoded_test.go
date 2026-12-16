package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestTranscodedStalledUploadBoundedThroughAdmission drives a stalled
// transcoded upload through the real admission path (serveLimited stamps
// the deadline; the servePassthrough path is covered in
// readstall_passthrough_test.go): removing the production stamp must fail
// this test, pinning the wiring the handler-level stall test stamps by hand.
func TestTranscodedStalledUploadBoundedThroughAdmission(t *testing.T) {
	upstreamHit := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit <- struct{}{}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1710000000,"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	pat, _ := route.Parse("POST /v1/responses:1")
	met := metrics.NewCollector()
	key, err := transcode.NewRouteKey(http.MethodPost, "/v1/responses")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(met),
		WithQueueTimeout(300*time.Millisecond),
		WithTranscodeMapping(TranscodeMapping{
			ClientRoute:      key,
			ClientProtocol:   transcode.ClientResponses,
			UpstreamProtocol: transcode.UpstreamChatCompletions,
			UpstreamPath:     "/v1/chat/completions",
			ModelMap:         transcode.ModelMap{AllowIdentity: true},
			Auth:             transcode.AuthPolicy{Mode: transcode.AuthNone},
			LossPolicy:       transcode.StrictLossPolicy(),
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()

	pipeReader, pipeWriter := io.Pipe()
	defer pipeReader.Close()
	defer pipeWriter.Close()
	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", pipeReader)
		if err != nil {
			done <- result{status: -1, body: err.Error()}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- result{status: -2, body: err.Error()}
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: string(data)}
	}()
	if _, err := pipeWriter.Write([]byte(`{"model":"m","input":"x"`)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.status != http.StatusGatewayTimeout {
			t.Fatalf("stalled transcoded upload = %d (%s), want 504 queue timeout", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled transcoded upload was not interrupted at the admission deadline")
	}
	select {
	case <-upstreamHit:
		t.Fatal("upstream contacted for a stalled upload")
	default:
	}
	if snap := met.Snapshot(); snap.TotalTimeout != 1 {
		t.Fatalf("TotalTimeout = %d, want 1 (handler-phase timeout must count)", snap.TotalTimeout)
	}
}
