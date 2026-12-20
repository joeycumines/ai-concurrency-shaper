package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
)

// TestProxyStripsProxyOwnedUpstreamHeaders proves the sticky routing token the
// subscription transport owns never reaches a client, while unrelated upstream
// headers still pass through.
func TestProxyStripsProxyOwnedUpstreamHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Codex-Turn-State", "opaque-routing-token")
		w.Header().Set("X-Codex-Plan-Type", "plus")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	pattern, err := route.Parse("GET /health")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(
		WithUpstream(target),
		WithMatcher(route.NewMatcher([]route.Pattern{pattern})),
		WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
		WithMetrics(metrics.NewCollector()),
		WithQueueTimeout(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := rec.Header().Get("X-Codex-Turn-State"); got != "" {
		t.Errorf("X-Codex-Turn-State reached the client: %q", got)
	}
	if got := rec.Header().Get("X-Codex-Plan-Type"); got != "plus" {
		t.Errorf("unrelated upstream header was dropped: %q", got)
	}
}
