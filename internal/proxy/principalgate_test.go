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

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/circuitbreaker"
	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// funcPrincipalResolver adapts a function to transcode.PrincipalResolver.
type funcPrincipalResolver struct {
	resolve func(*http.Request) (string, error)
	header  string
	keep    bool
}

func (r *funcPrincipalResolver) Resolve(_ context.Context, req *http.Request) (string, error) {
	return r.resolve(req)
}

func (r *funcPrincipalResolver) Close() error { return nil }

func (r *funcPrincipalResolver) ConsumedHeader() string { return r.header }

func (r *funcPrincipalResolver) KeepsForwardedHeader() bool { return r.keep }

// principalGateFixture builds one Messages-to-chat proxy over a blocking
// upstream, with a resolver that fails only when the request carries
// X-Principal-Fail.
type principalGateFixture struct {
	p         *Proxy
	limiter   *queue.Limiter
	breaker   *circuitbreaker.Breaker
	journal   *journal.Journal
	met       *metrics.Collector
	entered   chan struct{}
	release   chan struct{}
	enteredMu sync.Once
}

func newPrincipalGateFixture(t *testing.T, resolver transcode.PrincipalResolver, forwardsInbound bool) *principalGateFixture {
	t.Helper()
	f := &principalGateFixture{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.enteredMu.Do(func() { close(f.entered) })
		<-f.release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
	}))
	t.Cleanup(upstream.Close)
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.limiter = queue.NewLimiterWithCooldown(1, 0)
	f.journal = journal.New(8, 1<<20)
	f.met = metrics.NewCollector()
	f.breaker = mustBreaker(t,
		circuitbreaker.WithFailureThreshold(2),
		circuitbreaker.WithWindow(10*time.Second),
		circuitbreaker.WithOpenTimeout(20*time.Millisecond),
		circuitbreaker.WithMaxOpenTimeout(20*time.Millisecond),
	)
	pat, _ := route.Parse("POST /v1/messages")
	policy := transcode.AuthPolicy{Mode: transcode.AuthNone}
	if forwardsInbound {
		policy = transcode.AuthPolicy{Mode: transcode.AuthBearer, Inbound: true, AnthropicVersion: "2023-06-01"}
	}
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(f.limiter),
		WithMetrics(f.met),
		WithJournal(f.journal),
		WithBreaker(f.breaker),
		WithQueueComments(5*time.Millisecond),
		WithPrincipalResolver(resolver),
		WithTranscodeMapping(TranscodeMapping{
			ClientRoute:      transcode.RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
			ClientProtocol:   transcode.ClientMessages,
			UpstreamProtocol: transcode.UpstreamChatCompletions,
			UpstreamPath:     "/v1/chat/completions",
			ModelMap:         transcode.ModelMap{AllowIdentity: true},
			Auth:             policy,
			LossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
				transcode.FeatureAuthenticatedThinking:      {},
				transcode.FeatureReasoningPrincipalMismatch: {},
				transcode.FeatureUsageUnknown:               {},
			}},
		}),
	)
	if err != nil {
		t.Fatalf("New proxy: %v", err)
	}
	f.p = p
	t.Cleanup(func() {
		select {
		case <-f.release:
		default:
			close(f.release)
		}
	})
	return f
}

// post sends one Messages request through p.
func (f *principalGateFixture) post(t *testing.T, header http.Header, accept string, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	if stream {
		body = `{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	rec := httptest.NewRecorder()
	f.p.ServeHTTP(rec, req)
	return rec
}

// TestPrincipalGateStoresPrincipalAndStripsHeader proves a resolved principal
// reaches the exchange context and the header it came from is deleted.
func TestPrincipalGateStoresPrincipalAndStripsHeader(t *testing.T) {
	resolver := &funcPrincipalResolver{
		header: "X-Test-Principal",
		resolve: func(r *http.Request) (string, error) {
			return "user-" + r.Header.Get("X-Test-Principal"), nil
		},
	}
	f := newPrincipalGateFixture(t, resolver, false)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("X-Test-Principal", "a")
	out, ok := f.p.applyPrincipalGate(httptest.NewRecorder(), req, nil)
	if !ok {
		t.Fatal("gate refused a valid request")
	}
	if principal := transcode.PrincipalFromContext(out.Context()); principal != "user-a" {
		t.Fatalf("principal = %q, want user-a", principal)
	}
	if got := out.Header.Get("X-Test-Principal"); got != "" {
		t.Fatalf("consumed header survived the gate: %q", got)
	}
}

// TestPrincipalGateKeepsForwardedAuthorization proves an Authorization JWT
// survives when the route forwards the inbound credential, because it is that
// credential; a dedicated header never survives.
func TestPrincipalGateKeepsForwardedAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		keep   bool
		auth   bool
		want   bool
	}{
		{"authorization forwarded", "Authorization", true, true, true},
		{"authorization not forwarded", "Authorization", true, false, false},
		{"dedicated header forwarded", "X-Principal-JWT", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &funcPrincipalResolver{
				header:  tc.header,
				keep:    tc.keep,
				resolve: func(*http.Request) (string, error) { return "user-a", nil },
			}
			f := newPrincipalGateFixture(t, resolver, tc.auth)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
			req.Header.Set(tc.header, "Bearer token")
			out, ok := f.p.applyPrincipalGate(httptest.NewRecorder(), req, nil)
			if !ok {
				t.Fatal("gate refused a valid request")
			}
			survived := out.Header.Get(tc.header) != ""
			if survived != tc.want {
				t.Fatalf("%s survived = %v, want %v", tc.header, survived, tc.want)
			}
		})
	}
}

// TestPrincipalGateScrubsConsumedJournalHeader proves the verified principal
// credential is deleted from the journal entry too, while unrelated headers
// stay.
func TestPrincipalGateScrubsConsumedJournalHeader(t *testing.T) {
	resolver := &funcPrincipalResolver{
		header:  "X-Test-Principal",
		resolve: func(*http.Request) (string, error) { return "user-a", nil },
	}
	f := newPrincipalGateFixture(t, resolver, false)
	close(f.release)
	rec := f.post(t, http.Header{"X-Test-Principal": {"secret-jwt"}, "X-Keep": {"kept"}}, "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	entries := f.journal.Entries()
	if len(entries) == 0 {
		t.Fatal("no journal entry was recorded")
	}
	entry := entries[len(entries)-1]
	if got := entry.RequestHeaders.Get("X-Test-Principal"); got != "" {
		t.Fatalf("the principal credential was retained in the journal: %q", got)
	}
	if got := entry.RequestHeaders.Get("X-Keep"); got != "kept" {
		t.Fatalf("an unrelated header was dropped from the journal: %q", got)
	}
}

// TestPrincipalGateRefusalPrecedesAdmission proves a principal refusal happens
// before the breaker peek, the queue-depth bound, queue-comment commit, and
// slot acquisition: with the only slot occupied and an SSE-accepting request,
// the refusal is a plain dialect error, the queue stays empty, and the breaker
// is untouched (its half-open probe is still claimable afterwards).
func TestPrincipalGateRefusalPrecedesAdmission(t *testing.T) {
	resolver := &funcPrincipalResolver{
		resolve: func(r *http.Request) (string, error) {
			if r.Header.Get("X-Principal-Fail") == "1" {
				return "", &transcode.PrincipalAuthError{
					Status:  http.StatusUnauthorized,
					Type:    "authentication_error",
					Code:    "invalid_principal_credentials",
					Message: "the principal token is invalid",
				}
			}
			return "user-a", nil
		},
	}
	f := newPrincipalGateFixture(t, resolver, false)
	waitForHalfOpenProbeWindow(t, f.breaker)

	// Occupy the only slot: the first request resolves a principal, is
	// admitted, and blocks in the upstream.
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- f.post(t, nil, "", false)
	}()
	select {
	case <-f.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first request never reached the upstream")
	}

	// The refused request must not queue, commit SSE comments, or touch the
	// breaker, even though it is queue-comment eligible.
	before := f.breaker.Stats()
	rec := f.post(t, http.Header{"X-Principal-Fail": {"1"}}, "text/event-stream", true)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want the 401 principal refusal; body: %s", rec.Code, rec.Body)
	}
	if body := rec.Body.String(); strings.Contains(body, "queue-wait") || strings.Contains(body, "event:") {
		t.Fatalf("refusal committed a stream: %s", body)
	}
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := decodeJSON(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("refusal is not the dialect error shape: %v: %s", err, rec.Body)
	}
	if envelope.Error.Type != "authentication_error" || !strings.Contains(envelope.Error.Message, "invalid") {
		t.Fatalf("refusal = %+v, want the authentication_error dialect shape", envelope.Error)
	}
	if waiters := f.limiter.Stats().Waiters; waiters != 0 {
		t.Fatalf("queue waiters = %d, want the refusal to consume no queue", waiters)
	}
	// The refusal is journaled and counted with its observed status.
	entries := f.journal.Entries()
	if len(entries) == 0 || entries[len(entries)-1].StatusCode != http.StatusUnauthorized {
		t.Fatalf("journal entries = %+v, want the 401 refusal recorded", entries)
	}
	if counts := f.met.Snapshot().StatusCounts; counts[4] != 1 {
		t.Fatalf("4xx status count = %d, want 1", counts[4])
	}
	after := f.breaker.Stats()
	if before.State != after.State || before.Failures != after.Failures ||
		before.TotalFailures != after.TotalFailures || before.TotalSuccesses != after.TotalSuccesses {
		t.Fatalf("breaker changed by a principal refusal: before %+v after %+v", before, after)
	}
	close(f.release)
	select {
	case rec := <-firstDone:
		if rec.Code != http.StatusOK {
			t.Fatalf("first request status = %d, want 200; body: %s", rec.Code, rec.Body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first request never finished")
	}
	// The in-flight half-open probe survived the refusal: its success still
	// closes the breaker.
	if state := f.breaker.State(); state != circuitbreaker.Closed {
		t.Fatalf("breaker state after the probe success = %s, want CLOSED (the refusal must not cancel the probe)", state)
	}
}

// TestPrincipalGateRefusalRendersClientDialect proves the refusal uses the
// matched route's client dialect: a Messages client receives the Anthropic
// error envelope.
func TestPrincipalGateRefusalRendersClientDialect(t *testing.T) {
	resolver := &funcPrincipalResolver{
		resolve: func(*http.Request) (string, error) {
			return "", &transcode.PrincipalAuthError{
				Status:  http.StatusForbidden,
				Type:    "permission_error",
				Code:    "untrusted_principal_proxy",
				Message: "peer is not a trusted proxy",
			}
		},
	}
	f := newPrincipalGateFixture(t, resolver, false)
	rec := f.post(t, nil, "", false)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	var envelope struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := decodeJSON(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode refusal: %v: %s", err, rec.Body)
	}
	if envelope.Type != "error" || envelope.Error.Type != "permission_error" {
		t.Fatalf("refusal = %+v, want the Anthropic error envelope", envelope)
	}
}

// TestPrincipalGateNonPOSTBypasses proves the gate is method-scoped: native
// GET routes (model discovery) are not principal-gated, while a dedicated
// principal header is still removed before it can reach an upstream and a
// shared Authorization header stays as the client's own credential.
func TestPrincipalGateNonPOSTBypasses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		keep   bool
		want   string
	}{
		{"dedicated header", "X-Test-Principal", false, ""},
		{"shared authorization", "Authorization", true, "Bearer token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &funcPrincipalResolver{
				header: tc.header,
				keep:   tc.keep,
				resolve: func(*http.Request) (string, error) {
					return "", errors.New("must not be called")
				},
			}
			f := newPrincipalGateFixture(t, resolver, false)
			req := httptest.NewRequest(http.MethodGet, "/v1/messages", nil)
			req.Header.Set(tc.header, "Bearer token")
			out, ok := f.p.applyPrincipalGate(httptest.NewRecorder(), req, nil)
			if !ok {
				t.Fatal("gate refused a non-POST request")
			}
			if got := out.Header.Get(tc.header); got != tc.want {
				t.Fatalf("%s = %q, want %q", tc.header, got, tc.want)
			}
			if principal := transcode.PrincipalFromContext(out.Context()); principal != "" {
				t.Fatalf("a bypassed request gained principal %q", principal)
			}
		})
	}
}

// decodeJSON decodes one JSON document.
func decodeJSON(data []byte, value any) error {
	return json.Unmarshal(data, value)
}
