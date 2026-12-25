// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package proxy

// The continuation observer must be wired from the proxy into the exchange:
// a hop followed by the handler is counted on the provider collector.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestContinuationHopCounted proves the proxy hands the continuation observer
// to the exchange, so a followed hop reaches shaper_continuation_hops_total.
func TestContinuationHopCounted(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	collector := metrics.NewCollector()
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher(route.DefaultPatterns())),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(collector),
		WithTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(
						`{"candidates":[{"content":{"role":"model","parts":[{"text":"one"}]},"finishReason":"STOP","index":0,"continuationToken":"next"}],` +
							`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4},"modelVersion":"gemini-2.5-flash"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"two"}]},"finishReason":"STOP","index":0}],` +
						`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4},"modelVersion":"gemini-2.5-flash"}`)),
			}, nil
		})),
		WithTranscodeMapping(TranscodeMapping{
			ClientRoute:      transcode.RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
			ClientProtocol:   transcode.ClientMessages,
			UpstreamProtocol: transcode.UpstreamGemini,
			UpstreamPath:     "/v1beta",
			ModelMap:         transcode.ModelMap{AllowIdentity: true},
			LossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
				transcode.FeatureProviderReasoningText:  {},
				transcode.FeatureAuthenticatedThinking:  {},
				transcode.FeatureUsageUnknown:           {},
				transcode.FeatureUsageCacheReadUnknown:  {},
				transcode.FeatureUsageCacheWriteUnknown: {},
				transcode.FeatureUsageReasoningUnknown:  {},
			}},
			Auth:             transcode.AuthPolicy{Mode: transcode.AuthNone},
			AutoContinue:     true,
			MaxContinuations: 4,
		}),
	)
	if err != nil {
		t.Fatalf("New proxy: %v", err)
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want the hop dialed", calls.Load())
	}
	hops := collector.Snapshot().ContinuationHops
	if hops["gemini\x00completed"] == 0 {
		t.Fatalf("continuation hops = %+v, want a completed Gemini hop", hops)
	}
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestLaterHopFailureIsAJournalFact proves that a continuation hop's own
// failure is recorded as the observed upstream status even when the client
// already received the committed 200 stream start: the delivered status and
// the observed one are distinct facts.
func TestLaterHopFailureIsAJournalFact(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	j := journal.New(64, 1<<20)
	collector := metrics.NewCollector()
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher(route.DefaultPatterns())),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(collector),
		WithJournal(j),
		WithTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 2 {
				// The follow-up hop runs inside the SAME admitted slot: a
				// future change that re-admits would show two active here.
				if active := collector.Snapshot().Active; active != 1 {
					t.Errorf("active admissions at the second hop = %d, want 1", active)
				}
			}
			if calls.Load() == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(
						`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"one"}]},"finishReason":"STOP","index":0,"continuationToken":"next"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4},"modelVersion":"gemini-2.5-flash"}` + "\n\n")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`)),
			}, nil
		})),
		WithTranscodeMapping(TranscodeMapping{
			ClientRoute:      transcode.RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
			ClientProtocol:   transcode.ClientMessages,
			UpstreamProtocol: transcode.UpstreamGemini,
			UpstreamPath:     "/v1beta",
			ModelMap:         transcode.ModelMap{AllowIdentity: true},
			LossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
				transcode.FeatureProviderReasoningText:  {},
				transcode.FeatureAuthenticatedThinking:  {},
				transcode.FeatureUsageUnknown:           {},
				transcode.FeatureUsageCacheReadUnknown:  {},
				transcode.FeatureUsageCacheWriteUnknown: {},
				transcode.FeatureUsageReasoningUnknown:  {},
			}},
			Auth:             transcode.AuthPolicy{Mode: transcode.AuthNone},
			AutoContinue:     true,
			MaxContinuations: 4,
		}),
	)
	if err != nil {
		t.Fatalf("New proxy: %v", err)
	}
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Accept", "text/event-stream")
	p.ServeHTTP(rec, request)
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want the hop dialed", calls.Load())
	}
	entries := j.Entries()
	if len(entries) != 1 {
		t.Fatalf("journal entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.StatusCode != http.StatusOK {
		t.Fatalf("delivered status = %d, want the committed 200", e.StatusCode)
	}
	if !e.UpstreamError || e.UpstreamStatus != http.StatusTooManyRequests {
		t.Fatalf("upstream error = %v status = %d, want true/429", e.UpstreamError, e.UpstreamStatus)
	}
}
