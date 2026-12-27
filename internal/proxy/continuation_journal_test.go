package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestProxyJournalOmitsRenderedGatewayStatus proves a transcode transport
// failure under -queue-comments journals the upstream error fact without
// recording the rendered 502 gateway status as an observed upstream status.
func TestProxyJournalOmitsRenderedGatewayStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(upstream.Close)
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	key, err := transcode.NewRouteKey(http.MethodPost, "/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	mapping := transcode.Mapping{
		ClientRoute:      key,
		ClientProtocol:   transcode.ClientMessages,
		UpstreamProtocol: transcode.UpstreamChatCompletions,
		UpstreamPath:     "/v1/chat/completions",
		LossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
			transcode.FeatureClientQuery:            {},
			transcode.FeatureUsageCacheReadUnknown:  {},
			transcode.FeatureUsageCacheWriteUnknown: {},
			transcode.FeatureUsageReasoningUnknown:  {},
			transcode.FeatureUsageUnknown:           {},
		}},
		ModelMap:           transcode.ModelMap{AllowIdentity: true},
		Auth:               transcode.AuthPolicy{Mode: transcode.AuthNone},
		AllowedClientQuery: map[string]struct{}{"beta": {}},
	}
	pattern, err := route.Parse("POST /v1/messages:1")
	if err != nil {
		t.Fatal(err)
	}
	j := journal.New(512, 1<<20)
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pattern})),
		WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
		WithMetrics(metrics.NewCollector()),
		WithJournal(j),
		WithQueueComments(20*time.Millisecond),
		WithQueueTimeout(10*time.Second),
		WithMaxRetries(0),
		WithTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp 10.0.0.1:443: connect: connection refused")
		})),
		WithTranscodeMapping(transcodeMapping(mapping)),
	)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	request, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages?beta=true",
		strings.NewReader(`{"model":"m","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept", "text/event-stream")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	entries := j.Entries()
	if len(entries) != 1 {
		t.Fatalf("journal entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.UpstreamStatus != 0 {
		t.Fatalf("journal recorded rendered gateway status %d as an observed upstream status", e.UpstreamStatus)
	}
	if !e.UpstreamError {
		t.Fatalf("a transport failure is not marked as an upstream error: %+v", e)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("client status = %d, want the committed 200", response.StatusCode)
	}
}
