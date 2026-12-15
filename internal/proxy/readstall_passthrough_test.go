package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
)

// TestPassthroughStalledUploadBoundedByAdmissionDeadline mirrors
// TestNativeStalledUploadBoundedByAdmissionDeadline for the transparent
// passthrough path: with the single global-limiter slot occupied by a slow
// upstream exchange, a partial body followed by silence must be cut at the
// queue timeout with a 504, promptly, without contacting upstream again.
func TestPassthroughStalledUploadBoundedByAdmissionDeadline(t *testing.T) {
	upstreamHits := make(chan struct{}, 4)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	// The path matches no limited pattern, so ServeHTTP dispatches to
	// servePassthrough; the global limiter still bounds it.
	pat, _ := route.Parse("POST /other:1")
	met := metrics.NewCollector()
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithGlobalLimiter(queue.NewLimiterWithCooldown(1, 0)),
		WithMetrics(met),
		WithQueueTimeout(300*time.Millisecond),
	)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()

	// Occupy the single global slot: this request is admitted (it is
	// the only one) and its upstream answer waits on release.
	occupyDone := make(chan struct{})
	go func() {
		defer close(occupyDone)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{}`))
		if err != nil {
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
	// Wait for the occupier to reach the upstream (it holds the slot).
	select {
	case <-upstreamHits:
	case <-time.After(5 * time.Second):
		t.Fatal("occupier never reached the upstream")
	}
	// The upstream handler runs after admission, so the global slot is
	// held by now; a short grace period covers scheduler jitter.
	time.Sleep(50 * time.Millisecond)

	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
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
	select {
	case got := <-done:
		if got.status != http.StatusGatewayTimeout {
			t.Fatalf("queued passthrough request = %d (%s), want 504 queue timeout", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued passthrough request was not interrupted at the queue timeout")
	}
	// Only the occupier may have reached the upstream.
	select {
	case <-upstreamHits:
		t.Fatal("upstream contacted for a stalled upload")
	default:
	}
	if snap := met.Snapshot(); snap.TotalTimeout < 1 {
		t.Fatalf("TotalTimeout = %d, want >= 1 (deadline-expiry refusal must count)", snap.TotalTimeout)
	}
	// Release the occupier so the test server can shut down cleanly.
	close(release)
	<-occupyDone
}
