package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestProxyJournalUpstreamErrorFact proves the journal records the upstream
// failure fact and its bounded reason for transcode exchanges, independent of
// the Aborted delivery flag: an upstream 422 marks the entry as an upstream
// error (not aborted), a clean 200 does not mark it, and an in-band stream
// error marks it even though the downstream response was delivered.
func TestProxyJournalUpstreamErrorFact(t *testing.T) {
	const successBody = `{"id":"chatcmpl-1","object":"chat.completion","created":1710000000,"model":"m","choices":[{"index":0,"logprobs":null,"finish_reason":"stop","message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`
	tests := []struct {
		name              string
		stream            bool
		upstream          func(w http.ResponseWriter)
		wantUpstreamError bool
	}{
		{
			name: "upstream 422",
			upstream: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":{"message":"input rejected by content safety screening"}}`))
			},
			wantUpstreamError: true,
		},
		{
			name: "clean 200",
			upstream: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(successBody))
			},
		},
		{
			name:   "in-band stream error",
			stream: true,
			upstream: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"in-band boom\"}}\n\n"))
			},
			wantUpstreamError: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.upstream(w)
			}))
			t.Cleanup(upstream.Close)
			upstreamURL, _ := url.Parse(upstream.URL)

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
			pattern, err := route.Parse("POST /v1/messages")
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
				WithTranscodeMapping(transcodeMapping(mapping)),
			)
			if err != nil {
				t.Fatal(err)
			}
			body := `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
			if tc.stream {
				body = `{"model":"m","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", strings.NewReader(body)))

			entries := j.Entries()
			if len(entries) != 1 {
				t.Fatalf("journal entries = %d, want 1", len(entries))
			}
			e := entries[0]
			if e.UpstreamError != tc.wantUpstreamError {
				t.Fatalf("UpstreamError = %v, want %v (status %d, aborted %v)", e.UpstreamError, tc.wantUpstreamError, e.StatusCode, e.Aborted)
			}
			if e.Aborted {
				t.Fatalf("Aborted = true for a delivered response")
			}
			if tc.wantUpstreamError && e.ErrorDetail == "" {
				t.Fatalf("UpstreamError without a recorded reason")
			}
			if !tc.wantUpstreamError && e.ErrorDetail != "" {
				t.Fatalf("clean exchange carries a reason: %q", e.ErrorDetail)
			}
		})
	}
}
