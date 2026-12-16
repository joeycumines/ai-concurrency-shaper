package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestPassthroughStalledQueueBoundedByQueueTimeout covers the
// servePassthrough global-limiter queue path: with the single global slot
// occupied by a request whose upstream is slow, a second passthrough
// request must be turned away at the queue timeout with a 504 (not pinned
// indefinitely), must not contact the upstream, and must count a timeout.
// The registered pattern deliberately does NOT match the request path: a
// matching pattern (limited or unlimited) would dispatch serveLimited (or
// exempt the request), never this branch.
func TestPassthroughStalledQueueBoundedByQueueTimeout(t *testing.T) {
	var upstreamHits atomic.Int64
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if upstreamHits.Add(1) == 1 {
			// The occupier holds the global slot until released.
			<-release
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	pat, _ := route.Parse("POST /limited-only:1")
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

	// Occupy the single global slot with a full-body request whose
	// upstream handler blocks on release.
	occupierDone := make(chan struct{})
	go func() {
		defer close(occupierDone)
		resp, err := http.Post(srv.URL+"/other", "application/json", strings.NewReader(`{"occupy":true}`))
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	// Unblock and join the occupier before the deferred server close runs:
	// on any earlier failure the server would otherwise wait forever.
	defer func() {
		close(release)
		<-occupierDone
	}()
	// Wait until the occupier is inside the upstream handler.
	deadline := time.Now().Add(5 * time.Second)
	for upstreamHits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if upstreamHits.Load() == 0 {
		t.Fatal("occupier never reached the upstream")
	}

	start := time.Now()
	resp, err := http.Post(srv.URL+"/other", "application/json", strings.NewReader(`{"second":true}`))
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d body = %s, want 504 queue timeout", resp.StatusCode, body)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("second request took %v, want a prompt 504 at the 300ms queue timeout", elapsed)
	}
	if got := upstreamHits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want exactly 1 (the occupier); the queued request must never reach upstream", got)
	}
	if met.Snapshot().TotalTimeout < 1 {
		t.Fatalf("TotalTimeout = %d, want >= 1 for the queue-timed-out request", met.Snapshot().TotalTimeout)
	}
}

// TestPassthroughStalledUploadBoundedByAdmissionDeadline proves the
// passthrough admission stamp reaches the handler-phase body read: a
// passthrough request (no registered pattern matches) with a partial
// upload must be cut at the queue timeout with a 504, promptly. Removing
// the servePassthrough stamp leaves the read unbounded and this test times
// out waiting for the outcome.
func TestPassthroughStalledUploadBoundedByAdmissionDeadline(t *testing.T) {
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
	pat, _ := route.Parse("POST /limited-only:1")
	met := metrics.NewCollector()
	nr := nativeRoute(t, transcode.NativeChat, "/v1/chat/completions")
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithGlobalLimiter(queue.NewLimiterWithCooldown(4, 0)),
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
			t.Fatalf("stalled passthrough upload = %d (%s), want 504 queue timeout", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled passthrough upload was not interrupted at the admission deadline")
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

// TestPassthroughUnlimitedUploadNotBoundedByQueueTimeout pins the admission
// class: an :unlimited route never queues, so -queue-timeout must not bound
// its handler-phase body read. A partial upload that completes after the
// queue timeout must still be served.
func TestPassthroughUnlimitedUploadNotBoundedByQueueTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	pat, _ := route.Parse("POST /v1/chat/completions:unlimited")
	met := metrics.NewCollector()
	nr := nativeRoute(t, transcode.NativeChat, "/v1/chat/completions")
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithGlobalLimiter(queue.NewLimiterWithCooldown(4, 0)),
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
	// Past the queue timeout: a stamped read would already have been cut.
	time.Sleep(900 * time.Millisecond)
	if _, err := pipeWriter.Write([]byte(`{"role":"user","content":"hi"}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := pipeWriter.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.status != http.StatusOK {
			t.Fatalf("unlimited passthrough upload = %d (%s), want 200", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unlimited passthrough upload did not complete")
	}
}

// TestDispatcherProbeTimeoutRecordsQueueTimedOut pins the probe read's
// timeout outcome on a multi-mapping route: the 504 must carry the
// QueueTimedOut fact so the proxy counts it (serveTranscodeHandler
// increments TotalTimeout only for that field), exactly like a handler's
// own queue-timeout write.
func TestDispatcherProbeTimeoutRecordsQueueTimedOut(t *testing.T) {
	routeKey := transcode.RouteKey{Method: http.MethodPost, Path: "/v1/messages"}
	stub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a stalled probe must not dispatch a handler")
		w.WriteHeader(http.StatusTeapot)
	})
	targets := []targetTranscodeHandler{
		{
			mapping: &TranscodeMapping{
				ClientRoute:      routeKey,
				ClientProtocol:   transcode.ClientMessages,
				UpstreamProtocol: transcode.UpstreamChatCompletions,
				ModelMap:         identityMap(),
			},
			handler: stub,
		},
		{
			mapping: &TranscodeMapping{
				ClientRoute:      routeKey,
				ClientProtocol:   transcode.ClientMessages,
				UpstreamProtocol: transcode.UpstreamResponses,
				ModelMap:         identityMap(),
			},
			handler: stub,
		},
	}
	d, err := newMultiTranscodeDispatcher(routeKey, targets)
	if err != nil {
		t.Fatalf("newMultiTranscodeDispatcher: %v", err)
	}
	pipeReader, pipeWriter := io.Pipe()
	defer pipeWriter.Close()
	req := httptest.NewRequest(http.MethodPost, routeKey.Path, pipeReader)
	req = req.WithContext(transcode.WithAdmissionDeadline(req.Context(), time.Now().Add(150*time.Millisecond)))
	ctx, sink := transcode.WithOutcomeSink(req.Context())
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, req)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504; body: %s", rec.Code, rec.Body.String())
	}
	outcome, ok := sink.Load()
	if !ok {
		t.Fatal("dispatcher probe timeout recorded no outcome")
	}
	if !outcome.QueueTimedOut {
		t.Fatalf("outcome = %+v, want QueueTimedOut", outcome)
	}
}

// failingReadBody replays some bytes and then a non-deadline transport
// error, like a body the upstream connection dropped mid-read.
type failingReadBody struct {
	rest []byte
	err  error
}

func (b *failingReadBody) Read(p []byte) (int, error) {
	if len(b.rest) > 0 {
		n := copy(p, b.rest)
		b.rest = b.rest[n:]
		return n, nil
	}
	return 0, b.err
}

func (b *failingReadBody) Close() error { return nil }

// deadlineCallRecorder records every SetReadDeadline the handler arms.
type deadlineCallRecorder struct {
	http.ResponseWriter
	mu    sync.Mutex
	calls []time.Time
}

func (d *deadlineCallRecorder) SetReadDeadline(deadline time.Time) error {
	d.mu.Lock()
	d.calls = append(d.calls, deadline)
	d.mu.Unlock()
	return http.NewResponseController(d.ResponseWriter).SetReadDeadline(deadline)
}

func (d *deadlineCallRecorder) deadlineCalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.calls)
}

// TestDispatcherReplayClearsExpiredAdmissionDeadline pins the buffered-body
// handoff: once the probe has consumed the body, the admission deadline is
// cleared, so a replayed non-deadline read error reaching the transcode
// handler after the stamp expired is a plain 400 local conversion failure —
// never a 504 queue timeout — and the in-memory read arms no socket deadline.
func TestDispatcherReplayClearsExpiredAdmissionDeadline(t *testing.T) {
	routeKey := transcode.RouteKey{Method: http.MethodPost, Path: "/v1/messages"}
	var replayed *http.Request
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		replayed = r
		w.WriteHeader(http.StatusNoContent)
	})
	targets := []targetTranscodeHandler{
		{
			mapping: &TranscodeMapping{
				ClientRoute:      routeKey,
				ClientProtocol:   transcode.ClientMessages,
				UpstreamProtocol: transcode.UpstreamChatCompletions,
				ModelMap:         identityMap(),
			},
			handler: stub,
		},
		{
			mapping: &TranscodeMapping{
				ClientRoute:      routeKey,
				ClientProtocol:   transcode.ClientMessages,
				UpstreamProtocol: transcode.UpstreamResponses,
				ModelMap:         identityMap(),
			},
			handler: stub,
		},
	}
	d, err := newMultiTranscodeDispatcher(routeKey, targets)
	if err != nil {
		t.Fatalf("newMultiTranscodeDispatcher: %v", err)
	}
	bodyErr := errors.New("upstream connection reset")
	req := httptest.NewRequest(http.MethodPost, routeKey.Path, nil)
	req.Header.Set("Content-Type", "application/json")
	req.Body = &failingReadBody{rest: []byte(`{"model":`), err: bodyErr}
	req.ContentLength = -1
	req = req.WithContext(transcode.WithAdmissionDeadline(req.Context(), time.Now().Add(150*time.Millisecond)))
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, req)
	if replayed == nil {
		t.Fatalf("no target dispatched; status %d body %s", rec.Code, rec.Body.String())
	}
	carried := transcode.AdmissionDeadlineFromContext(replayed.Context())
	if !carried.IsZero() {
		// Let the carried stamp expire so the classification under test is
		// actually exercised (the assertion below still fails for it).
		time.Sleep(time.Until(carried) + 20*time.Millisecond)
	}

	handler := transcode.NewTranscodeHandler(transcode.HandlerConfig{
		Mapping: transcode.Mapping{
			ClientRoute:      routeKey,
			ClientProtocol:   transcode.ClientMessages,
			UpstreamProtocol: transcode.UpstreamChatCompletions,
			UpstreamPath:     "/v1/chat/completions",
			LossPolicy:       transcode.StrictLossPolicy(),
			ModelMap:         identityMap(),
			Auth:             transcode.AuthPolicy{Mode: transcode.AuthNone},
		},
		Upstream: &url.URL{Scheme: "http", Host: "127.0.0.1:1"},
	}, func(*http.Request) (*http.Response, error) {
		t.Error("the replayed read error must stop the exchange before the upstream")
		return nil, bodyErr
	}, func(transcode.Outcome) {})

	deadlineRec := &deadlineCallRecorder{ResponseWriter: httptest.NewRecorder()}
	handler.ServeHTTP(deadlineRec, replayed)
	if code := deadlineRec.ResponseWriter.(*httptest.ResponseRecorder).Code; code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: an expired stamp must not classify a replayed non-deadline error as 504; body %s",
			code, deadlineRec.ResponseWriter.(*httptest.ResponseRecorder).Body.String())
	}
	if calls := deadlineRec.deadlineCalls(); calls != 0 {
		t.Fatalf("SetReadDeadline called %d times for an in-memory replay, want 0", calls)
	}
	if !carried.IsZero() {
		t.Fatalf("handed-off request still carries admission deadline %v", carried)
	}
}

// TestPassthroughWithoutGlobalLimiterNotBoundedByQueueTimeout proves that
// when no global limiter is configured, a passthrough request never queues
// and holds no concurrency slot, so -queue-timeout must not cut off a slow
// upload with 504 "queue timeout".
func TestPassthroughWithoutGlobalLimiterNotBoundedByQueueTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	pat, _ := route.Parse("POST /limited-only:1")
	met := metrics.NewCollector()
	nr := nativeRoute(t, transcode.NativeChat, "/v1/chat/completions")
	p, err := New(
		WithUpstream(upstreamURL),
		WithMatcher(route.NewMatcher([]route.Pattern{pat})),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(met),
		WithQueueTimeout(250*time.Millisecond),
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
	// Past -queue-timeout: without a global limiter this request never queued.
	time.Sleep(600 * time.Millisecond)
	if _, err := pipeWriter.Write([]byte(`{"role":"user","content":"hi"}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := pipeWriter.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.status != http.StatusOK {
			t.Fatalf("non-queued passthrough upload = %d (%s), want 200", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("non-queued passthrough upload did not complete")
	}
	if snap := met.Snapshot(); snap.TotalTimeout != 0 {
		t.Fatalf("TotalTimeout = %d, want 0", snap.TotalTimeout)
	}
}

// TestShorterParentDeadlineThanAdmissionStampNotQueueTimeout proves that when
// a request already carries a parent context deadline shorter than
// -queue-timeout, the parent's expiry interrupts the stalled read as a local
// 400 rather than misattributing it to a 504 queue timeout.
func TestShorterParentDeadlineThanAdmissionStampNotQueueTimeout(t *testing.T) {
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
		WithQueueTimeout(5*time.Second),
		WithNativeRoutes(nr),
	)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			t.Fatalf("shorter parent deadline = %d (%s), want 400 (never 504 queue timeout)", got.status, got.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shorter parent deadline read was not interrupted")
	}
	if snap := met.Snapshot(); snap.TotalTimeout != 0 {
		t.Fatalf("TotalTimeout = %d, want 0: shorter parent deadline is not a queue timeout", snap.TotalTimeout)
	}
}

// TestBodyBlocksStreamCommitClearsAdmissionDeadlineWhenBuffered verifies that
// once bodyBlocksStreamCommit buffers a request body (or records a read error),
// the returned request clears any stamped admission deadline so a subsequent
// handler read after the original stamp expires never arms SetReadDeadline
// against HTTP/1.1 backgroundRead() or turns a replayed error into a 504.
// When unread bytes remain beyond the 10 MiB probe cap, the stamp is preserved.
func TestBodyBlocksStreamCommitClearsAdmissionDeadlineWhenBuffered(t *testing.T) {
	deadline := time.Now().Add(time.Minute)

	// 1. Small body read to EOF: stamp must be cleared.
	smallReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","stream":true}`))
	smallReq = smallReq.WithContext(transcode.WithAdmissionDeadline(smallReq.Context(), deadline))
	out, blocked := bodyBlocksStreamCommit(httptest.NewRecorder(), smallReq, smallReq.Context())
	if blocked {
		t.Fatal("streaming body unexpectedly blocked stream commit")
	}
	if got := transcode.AdmissionDeadlineFromContext(out.Context()); !got.IsZero() {
		t.Fatalf("buffered body still carries admission deadline %v, want zero", got)
	}

	// 2. Non-deadline read error: stamp must be cleared so downstream replay
	// classifies as 400 rather than 504 queue timeout.
	errReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	errReq.ContentLength = -1
	errReq.Body = &failingReadBody{rest: []byte(`{"model":`), err: errors.New("connection reset")}
	errReq = errReq.WithContext(transcode.WithAdmissionDeadline(errReq.Context(), deadline))
	outErr, blockedErr := bodyBlocksStreamCommit(httptest.NewRecorder(), errReq, errReq.Context())
	if !blockedErr {
		t.Fatal("errored body must block stream commit")
	}
	if got := transcode.AdmissionDeadlineFromContext(outErr.Context()); !got.IsZero() {
		t.Fatalf("errored body still carries admission deadline %v, want zero", got)
	}

	// 3. Oversize (>10 MiB) body with unknown length: unread bytes remain, so
	// the admission deadline stamp must be preserved.
	large := `{"padding":"` + strings.Repeat("x", (10<<20)+16) + `"}`
	largeReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	largeReq.ContentLength = -1
	largeReq.Body = io.NopCloser(strings.NewReader(large))
	largeReq = largeReq.WithContext(transcode.WithAdmissionDeadline(largeReq.Context(), deadline))
	outLarge, blockedLarge := bodyBlocksStreamCommit(httptest.NewRecorder(), largeReq, largeReq.Context())
	if !blockedLarge {
		t.Fatal("oversize body must block stream commit")
	}
	if got := transcode.AdmissionDeadlineFromContext(outLarge.Context()); !got.Equal(deadline) {
		t.Fatalf("oversize body admission deadline = %v, want preserved %v", got, deadline)
	}
}
