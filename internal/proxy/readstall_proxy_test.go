package proxy

import (
	"context"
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

// TestNativeStalledUploadBoundedByAdmissionDeadline drives the native
// read through the real admission path (serveLimited stamps the
// deadline): a partial body followed by silence must be cut at the
// queue timeout with a 504, promptly, without contacting upstream.
// Removing either stamp or the SetReadDeadline interrupt hangs this
// test past its bound.
func TestNativeStalledUploadBoundedByAdmissionDeadline(t *testing.T) {
	upstreamHit := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit <- struct{}{}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	pat, _ := route.Parse("POST /v1/chat/completions:1")
	met := metrics.NewCollector()
	nr := nativeRoute(t, transcode.NativeChat, "/v1/chat/completions")
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(met),
		WithQueueTimeout(300*time.Millisecond),
		WithNativeRoutes(nr),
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
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", pipeReader)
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
	if _, err := pipeWriter.Write([]byte(`{"model":"chat-model","messages":[`)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.status != http.StatusGatewayTimeout {
			t.Fatalf("stalled native upload = %d (%s), want 504 queue timeout", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled native upload was not interrupted at the admission deadline")
	}
	select {
	case <-upstreamHit:
		t.Fatal("upstream contacted for a stalled upload")
	default:
	}
	if snap := met.Snapshot(); snap.TotalTimeout != 1 {
		t.Fatalf("TotalTimeout = %d, want 1 (deadline-expiry refusal must count)", snap.TotalTimeout)
	}
}

// TestNativeParentDeadlineIsNotQueueTimeout proves an unstamped parent
// deadline is not attributed to the admission queue timeout: with no
// -queue-timeout the parent deadline interrupts the read, but the exchange
// stays a generic 400 and never increments the timeout metric.
func TestNativeParentDeadlineIsNotQueueTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	pat, _ := route.Parse("POST /v1/chat/completions:1")
	met := metrics.NewCollector()
	nr := nativeRoute(t, transcode.NativeChat, "/v1/chat/completions")
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(met),
		WithQueueTimeout(0),
		WithNativeRoutes(nr),
	)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A parent deadline with no admission stamp: readCtx is the bare
		// parent, so its expiry must not be reported as the queue timeout.
		ctx, cancel := context.WithTimeout(r.Context(), 200*time.Millisecond)
		defer cancel()
		p.ServeHTTP(w, r.WithContext(ctx))
	}))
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
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", pipeReader)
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
	if _, err := pipeWriter.Write([]byte(`{"model":"chat-model","messages":[`)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.status != http.StatusBadRequest {
			t.Fatalf("parent-deadline read outcome = %d (%s), want 400 (never 504 queue timeout)", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent-deadline read was not interrupted")
	}
	if snap := met.Snapshot(); snap.TotalTimeout != 0 {
		t.Fatalf("TotalTimeout = %d, want 0: a parent deadline is not a queue timeout", snap.TotalTimeout)
	}
}
