package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/circuitbreaker"
)

// continuationMapping builds an auto-continuing Messages-client mapping.
func continuationMapping(upstream UpstreamProtocol, path string) Mapping {
	return Mapping{
		ClientRoute:      RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
		ClientProtocol:   ClientMessages,
		UpstreamProtocol: upstream,
		UpstreamPath:     path,
		ModelMap:         ModelMap{AllowIdentity: true},
		LossPolicy:       allLossesPolicy(),
		Auth:             AuthPolicy{Mode: AuthNone},
		AutoContinue:     true,
		MaxContinuations: 4,
	}
}

// streamingBody is a response body holding a fixed prefix, after which Read
// blocks until the channel closes. It models an upstream that keeps a
// connection open after its terminal.
type streamingBody struct {
	reader *strings.Reader
	open   chan struct{}
}

func (b *streamingBody) Read(p []byte) (int, error) {
	if b.reader.Len() > 0 {
		return b.reader.Read(p)
	}
	<-b.open
	return 0, io.EOF
}

func (b *streamingBody) Close() error { return nil }

// TestAutoContinueFinalFrameAtEOFContinues proves a stream whose last frame
// arrives together with EOF (with no trailing blank line, or only one newline)
// still queues its continuation hop and completes it.
func TestAutoContinueFinalFrameAtEOFContinues(t *testing.T) {
	for name, ending := range map[string]string{"no newline": "", "one newline": "\n"} {
		t.Run(name, func(t *testing.T) {
			hop := 0
			handler := NewTranscodeHandler(
				HandlerConfig{Mapping: continuationMapping(UpstreamGemini, "/v1beta"), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
				func(*http.Request) (*http.Response, error) {
					hop++
					body := "data: " + geminiHopReply("hop-one ", "next-token") + ending
					if hop > 1 {
						body = "data: " + geminiHopReply("hop-two", "") + "\n\n"
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				},
				nil,
			)
			request := httptest.NewRequest(http.MethodPost, "/v1/messages",
				strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			request.Header.Set("Accept", "text/event-stream")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, request)
			if hop != 2 {
				t.Fatalf("hops = %d, want the continuation dialed: %s", hop, rec.Body)
			}
			body := rec.Body.String()
			if !strings.Contains(body, "hop-one") || !strings.Contains(body, "hop-two") || !strings.Contains(body, "event: message_stop") {
				t.Fatalf("stream is missing a hop or its terminal: %s", body)
			}
		})
	}
}

// TestAutoContinueLaterHop4xxIsNotUpstreamFailure proves a later hop's 4xx is
// recorded as the observed upstream status without feeding the circuit breaker,
// and that the upstream's own error message reaches the client.
func TestAutoContinueLaterHop4xxIsNotUpstreamFailure(t *testing.T) {
	hop := 0
	handler := NewTranscodeHandler(
		HandlerConfig{Mapping: continuationMapping(UpstreamGemini, "/v1beta"), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(*http.Request) (*http.Response, error) {
			hop++
			if hop == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("data: " + geminiHopReply("hop-one ", "next-token") + "\n\n")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"token expired","status":"INVALID_ARGUMENT"}}`)),
			}, nil
		},
		nil,
	)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Accept", "text/event-stream")
	ctx, sink := WithOutcomeSink(request.Context())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request.WithContext(ctx))
	outcome, ok := sink.Load()
	if !ok {
		t.Fatal("no outcome recorded")
	}
	if outcome.UpstreamFailure {
		t.Fatalf("a later hop 400 fed the breaker: %+v", outcome)
	}
	if !outcome.UpstreamAttempted || !outcome.UpstreamStatus.Set || outcome.UpstreamStatus.Value != http.StatusBadRequest {
		t.Fatalf("observed upstream status = attempted %v status %+v, want 400", outcome.UpstreamAttempted, outcome.UpstreamStatus)
	}
	if !strings.Contains(rec.Body.String(), "token expired") {
		t.Fatalf("the upstream's own message was lost: %s", rec.Body)
	}
}

// TestAutoContinueClientAbortDuringHopIsAborted proves a client leaving during
// a non-streaming continuation hop is an abort, never an upstream failure.
func TestAutoContinueClientAbortDuringHopIsAborted(t *testing.T) {
	hop2Entered := make(chan struct{})
	hop := 0
	handler := NewTranscodeHandler(
		HandlerConfig{Mapping: continuationMapping(UpstreamGemini, "/v1beta"), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(r *http.Request) (*http.Response, error) {
			hop++
			if hop == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(geminiHopReply("hop-one ", "next-token"))),
				}, nil
			}
			close(hop2Entered)
			<-r.Context().Done()
			return nil, r.Context().Err()
		},
		nil,
	)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, sink := WithOutcomeSink(ctx)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	select {
	case <-hop2Entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the second hop was never dialed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler outlived the client")
	}
	outcome, ok := sink.Load()
	if !ok || !outcome.ClientAborted || outcome.UpstreamFailure || outcome.Provenance != ProvenanceClientAbort {
		t.Fatalf("outcome = %+v, want a client abort", outcome)
	}
}

// TestAutoContinueCircuitOpenHopIsLocal proves a circuit-breaker refusal on a
// continuation hop is a local refusal: the batch path answers 503
// circuit_open, the stream path records a local failure, and neither feeds the
// breaker.
func TestAutoContinueCircuitOpenHopIsLocal(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "batch", true: "stream"}[streaming], func(t *testing.T) {
			hop := 0
			handler := NewTranscodeHandler(
				HandlerConfig{Mapping: continuationMapping(UpstreamGemini, "/v1beta"), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
				func(*http.Request) (*http.Response, error) {
					hop++
					if hop == 1 {
						if streaming {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"text/event-stream"}},
								Body:       io.NopCloser(strings.NewReader("data: " + geminiHopReply("hop-one ", "next-token") + "\n\n")),
							}, nil
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(geminiHopReply("hop-one ", "next-token"))),
						}, nil
					}
					return nil, circuitbreaker.ErrCircuitOpen
				},
				nil,
			)
			body := `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
			if streaming {
				body = `{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			if streaming {
				request.Header.Set("Accept", "text/event-stream")
			}
			ctx, sink := WithOutcomeSink(request.Context())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, request.WithContext(ctx))
			outcome, ok := sink.Load()
			if !ok {
				t.Fatal("no outcome recorded")
			}
			if !outcome.CircuitRejected || !outcome.LocalFailure || outcome.UpstreamFailure {
				t.Fatalf("outcome = %+v, want a local circuit refusal", outcome)
			}
			if !streaming {
				if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "circuit open") {
					t.Fatalf("status = %d body = %s, want the 503 circuit refusal", rec.Code, rec.Body)
				}
			}
		})
	}
}

// TestAutoContinueCarriesOpencodeHeadersOnEveryHop proves the first-party
// preset headers are applied on every continuation hop, not only the first
// request, and that the session stays the same across the exchange.
func TestAutoContinueCarriesOpencodeHeadersOnEveryHop(t *testing.T) {
	mapping := continuationMapping(UpstreamGemini, "/v1beta")
	mapping.Opencode = OpencodePreset{Enabled: true, Provider: "zen"}
	var agents, sessions []string
	hop := 0
	handler := NewTranscodeHandler(
		HandlerConfig{Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(r *http.Request) (*http.Response, error) {
			hop++
			agents = append(agents, r.Header.Get("User-Agent"))
			sessions = append(sessions, r.Header.Get(HeaderOpencodeSession))
			reply := geminiHopReply("hop-one ", "next-token")
			if hop > 1 {
				reply = geminiHopReply("hop-two", "")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		},
		nil,
	)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK || hop != 2 {
		t.Fatalf("status = %d hops = %d: %s", rec.Code, hop, rec.Body)
	}
	for i := range agents {
		if agents[i] != DefaultOpencodeUserAgent {
			t.Errorf("hop %d User-Agent = %q, want the first-party value", i+1, agents[i])
		}
		if sessions[i] == "" {
			t.Errorf("hop %d carries no opencode session", i+1)
		}
	}
	if sessions[0] != sessions[1] {
		t.Errorf("hop sessions = %v, want one session for the exchange", sessions)
	}
}

// TestAutoContinueDONEAdvancesWithoutBodyEOF proves the [DONE] sentinel ends a
// hop immediately: a pending continuation hop is dialed without waiting for the
// upstream body to close.
func TestAutoContinueDONEAdvancesWithoutBodyEOF(t *testing.T) {
	open := make(chan struct{})
	t.Cleanup(func() { close(open) })
	first := "event: interaction.created\n" +
		`data: {"event_type":"interaction.created","interaction":{"id":"first","status":"in_progress"}}` + "\n\n" +
		"event: interaction.completed\n" +
		`data: {"event_type":"interaction.completed","interaction":{"id":"first","model":"m","status":"requires_continuation","continuation_token":"next-hop","steps":[{"type":"model_output","content":[{"type":"text","text":"one "}]}],"usage":{"total_input_tokens":8,"total_output_tokens":2,"total_tokens":10}}}` + "\n\n" +
		"data: [DONE]\n\n"
	second := "event: interaction.created\n" +
		`data: {"event_type":"interaction.created","interaction":{"id":"second","status":"in_progress"}}` + "\n\n" +
		"event: interaction.completed\n" +
		`data: {"event_type":"interaction.completed","interaction":{"id":"second","model":"m","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"two"}]}],"usage":{"total_input_tokens":8,"total_output_tokens":2,"total_tokens":10}}}` + "\n\n" +
		"data: [DONE]\n\n"
	hop := 0
	handler := NewTranscodeHandler(
		HandlerConfig{Mapping: continuationMapping(UpstreamInteractions, "/v1beta/interactions"), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(*http.Request) (*http.Response, error) {
			hop++
			if hop == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       &streamingBody{reader: strings.NewReader(first), open: open},
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(second)),
			}, nil
		},
		nil,
	)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, request)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler waited for the first hop's body to close after [DONE]")
	}
	if hop != 2 {
		t.Fatalf("hops = %d, want the continuation dialed after [DONE]", hop)
	}
	if body := rec.Body.String(); !strings.Contains(body, "one ") || !strings.Contains(body, "two") || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("merged stream is incomplete: %s", body)
	}
}

// trackedCloseBody records whether it was closed.
type trackedCloseBody struct {
	reader io.Reader
	closed atomic.Bool
}

func (b *trackedCloseBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *trackedCloseBody) Close() error {
	b.closed.Store(true)
	return nil
}

// TestContinuationReaderCloseDuringHopSwitch proves Close racing a hop that is
// still being opened leaves no open body behind and returns the closed pipe
// error rather than letting the reader continue on a closed stream.
func TestContinuationReaderCloseDuringHopSwitch(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	nextBody := &trackedCloseBody{reader: strings.NewReader("late hop body")}
	handle := &continuationHandle{pending: "next", ready: true}
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	reader := newContinuationReader(request, handle, io.NopCloser(strings.NewReader("")), func(*http.Request) (io.ReadCloser, error) {
		close(entered)
		<-release
		handle.takePending()
		return nextBody, nil
	})
	done := make(chan error, 1)
	go func() {
		buffer := make([]byte, 32)
		for {
			if _, err := reader.Read(buffer); err != nil {
				done <- err
				return
			}
		}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the reader never dialed the next hop")
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Read = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Read did not return after Close")
	}
	if !nextBody.closed.Load() {
		t.Fatal("the late hop body was never closed")
	}
}
