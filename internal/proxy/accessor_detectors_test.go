package proxy

import (
	"context"
	"net/http"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// Direct behavioral detectors for proxy accessors whose behavior is not
// otherwise observable by an isolated source mutation.
func TestProxyAccessorDetectors(t *testing.T) {
	j := journal.New(8, 1<<16)
	key := transcode.RouteKey{Method: http.MethodPost, Path: "/v1/messages"}
	p := &Proxy{
		journal:             j,
		transcodeHandlerMap: map[transcode.RouteKey]http.Handler{key: http.NotFoundHandler()},
	}
	if p.Journal() != j {
		t.Fatal("Journal did not return the mount journal")
	}
	if p.Catalog() != nil {
		t.Fatal("Catalog should be nil when not configured")
	}
	if got := p.HandlerForRouteKey(key); got == nil {
		t.Fatal("HandlerForRouteKey lost a mapped handler")
	}
	ctx := context.Background()
	if got := withCopyErrorState(ctx, nil); got == nil {
		t.Fatal("withCopyErrorState returned nil context")
	}
	if got := withUpstreamAttemptState(ctx, &upstreamAttemptState{}); got == nil {
		t.Fatal("withUpstreamAttemptState returned nil context")
	}
}
