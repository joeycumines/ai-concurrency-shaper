package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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
	cs := &copyErrorState{}
	cctx := withCopyErrorState(ctx, cs)
	if copyErrorStateFromContext(cctx) != cs {
		t.Fatal("withCopyErrorState lost the state")
	}
	us := &upstreamAttemptState{}
	uctx := withUpstreamAttemptState(ctx, us)
	if upstreamAttemptStateFromContext(uctx) != us {
		t.Fatal("withUpstreamAttemptState lost the state")
	}
	if got := switchingProtocolsResponseBodyStateFromContext(withSwitchingProtocolsResponseBodyState(ctx)); got == nil {
		t.Fatal("switching protocols response body state lost")
	}
	if !downstreamCanHijackFromContext(withDownstreamUpgradeSupport(ctx, true)) {
		t.Fatal("downstream upgrade support lost")
	}
	p2 := &Proxy{geminiRoutes: true}
	r := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", nil)
	if got := p2.statsRouteKey(r); got != "/v1beta/models/{model}:generateContent" {
		t.Fatalf("statsRouteKey = %q", got)
	}
}

func TestProxyContextDetectors(t *testing.T) {
	ctx := context.Background()
	if _, ok := nativeAliasFromContext(ctx); ok {
		t.Fatal("bare context reported a native alias")
	}
	alias := nativeAlias{surrogate: "alias-model", wire: "wire-model", protocol: transcode.NativeChat, respCap: 1024}
	ctx = withNativeAlias(ctx, alias)
	if got, ok := nativeAliasFromContext(ctx); !ok || got.surrogate != alias.surrogate {
		t.Fatalf("withNativeAlias lost the alias: %+v %v", got, ok)
	}
	if _, ok := nativeMissFromContext(ctx); ok {
		t.Fatal("bare context reported a native miss")
	}
	info := nativeMissInfo{clientModel: "test-model", via: transcode.NativeChat}
	ctx = withNativeMiss(ctx, info)
	if got, ok := nativeMissFromContext(ctx); !ok || got.clientModel != "test-model" {
		t.Fatalf("withNativeMiss lost the miss: %+v %v", got, ok)
	}
}

func TestProxyRetryDetector(t *testing.T) {
	if got := detectRetryTransport(nil); got.found || got.breaker != nil {
		t.Fatalf("detectRetryTransport(nil) = %+v", got)
	}
	rec := &statusRecorder{}
	if rec.dialectErrorFramed {
		t.Fatal("fresh recorder should not be framed")
	}
	rec.SuppressFailedCloseComment()
	if !rec.dialectErrorFramed {
		t.Fatal("SuppressFailedCloseComment did not set the flag")
	}
}

func TestProxyNilReceiverDetectors(t *testing.T) {
	var transport *attemptMarkingTransport
	if got := transport.Unwrap(); got != nil {
		t.Fatalf("nil transport Unwrap = %v", got)
	}
	if got := (&attemptMarkingTransport{inner: http.DefaultTransport}).Unwrap(); got != http.DefaultTransport {
		t.Fatalf("Unwrap = %v, want the inner transport", got)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	result := classifyNativeExchange(nil, r, nil, true, false, 0, time.Now())
	if !result.upstreamAttempted || result.upstreamSuccess || result.upstreamFailure {
		t.Fatalf("unrecorded exchange = %+v", result)
	}
}

func TestCloneProfileMapDetector(t *testing.T) {
	original := transcode.ProfileMap{Profiles: map[string]transcode.ProfileMapping{"p": {}}}
	clone := cloneProfileMap(original)
	clear(original.Profiles)
	if len(clone.Profiles) != 1 {
		t.Fatal("cloneProfileMap aliases the profile map")
	}
}
