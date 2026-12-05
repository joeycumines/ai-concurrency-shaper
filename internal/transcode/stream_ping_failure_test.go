package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A middleware or embedded writer may fail without canceling the request.
type pingFailureWriter struct {
	header        http.Header
	failFlush     bool
	lastPing      bool
	failed        chan struct{}
	failureOnce   sync.Once
	beforeFailure func()
}

func (w *pingFailureWriter) Header() http.Header { return w.header }
func (w *pingFailureWriter) WriteHeader(int)     {}
func (w *pingFailureWriter) fail() error {
	w.failureOnce.Do(func() {
		if w.beforeFailure != nil {
			w.beforeFailure()
		}
		close(w.failed)
	})
	return io.ErrClosedPipe
}
func (w *pingFailureWriter) Write(p []byte) (int, error) {
	w.lastPing = strings.HasPrefix(string(p), "event: ping\n")
	if w.lastPing && !w.failFlush {
		return 0, w.fail()
	}
	return len(p), nil
}
func (w *pingFailureWriter) FlushError() error {
	if w.lastPing && w.failFlush {
		return w.fail()
	}
	return nil
}

type pingFailureBody struct {
	*io.PipeReader
	closed    chan struct{}
	readError chan struct{}
	closeOnce sync.Once
	errorOnce sync.Once
}

func (b *pingFailureBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return b.PipeReader.Close()
}

func (b *pingFailureBody) Read(p []byte) (int, error) {
	n, err := b.PipeReader.Read(p)
	if err != nil && b.readError != nil {
		b.errorOnce.Do(func() { close(b.readError) })
	}
	return n, err
}

func TestPingFailureStopsSilentUpstream(t *testing.T) {
	for _, failFlush := range []bool{false, true} {
		name := "write"
		if failFlush {
			name = "flush"
		}
		t.Run(name, func(t *testing.T) {
			pr, pw := io.Pipe()
			body := &pingFailureBody{PipeReader: pr, closed: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			defer func() {
				cancel()
				_ = pr.Close()
				_ = pw.Close()
				<-done
			}()
			var outcome Outcome
			h := NewTranscodeHandler(HandlerConfig{
				Mapping: Mapping{
					ClientProtocol: ClientMessages, UpstreamProtocol: UpstreamChatCompletions,
					ClientRoute: RouteKey{Method: http.MethodPost, Path: "/v1/messages"}, UpstreamPath: "/v1/chat/completions",
					ModelMap: ModelMap{AllowIdentity: true}, Auth: AuthPolicy{Mode: AuthNone}, LossPolicy: permissiveLossPolicy(),
					AnthropicPingInterval: time.Millisecond,
				}, Upstream: mustParseURL(t, "https://upstream.example"),
			}, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}, nil
			}, func(o Outcome) { outcome = o })
			w := &pingFailureWriter{header: http.Header{}, failed: make(chan struct{}), failFlush: failFlush}
			r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"go"}]}`)).WithContext(ctx)
			go func() { defer close(done); h.ServeHTTP(w, r) }()
			if _, err := io.WriteString(pw, sseChatContent("hi")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-w.failed:
			case <-time.After(2 * time.Second):
				t.Fatal("no ping attempted")
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("handler remained blocked on the silent upstream after the ping failed")
			}
			if ctx.Err() != nil {
				t.Fatalf("the test's client context was canceled: %v", ctx.Err())
			}
			select {
			case <-body.closed:
			default:
				t.Fatal("upstream body was not closed")
			}
			if outcome.Provenance != ProvenanceDownstreamWriteError || outcome.UpstreamFailure || outcome.ClientAborted || outcome.DownstreamComplete {
				t.Fatalf("failed ping classified as %+v", outcome)
			}
		})
	}
}

func TestPingShutdownPreservesOutcomeProvenance(t *testing.T) {
	for _, tc := range []struct {
		name string
		obs  streamObservation
		want streamOutcome
	}{
		{"shutdown read error", streamObservation{DownstreamCanceled: true, WriterErr: io.ErrClosedPipe, ReaderErr: io.ErrClosedPipe, UpstreamBodyError: true, SawErrorEvent: true}, streamOutcomeDownstreamFailure},
		{"prior upstream read error", streamObservation{DownstreamCanceled: true, ReaderFailedBeforeClose: true, WriterErr: io.ErrClosedPipe, ReaderErr: io.ErrUnexpectedEOF, UpstreamBodyError: true, SawErrorEvent: true}, streamOutcomeUpstreamFailure},
		{"client cancellation", streamObservation{DownstreamCanceled: true, WriterErr: io.ErrClosedPipe, ClientContextErr: context.Canceled}, streamOutcomeClientAbort},
		{"definitive upstream failure", streamObservation{DownstreamCanceled: true, WriterErr: io.ErrClosedPipe, SawUpstreamErrorFrame: true, ReaderErr: errors.New("provider failed")}, streamOutcomeUpstreamFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyStreamObservation(tc.obs); got != tc.want {
				t.Fatalf("outcome = %s, want %s", got, tc.want)
			}
		})
	}
}

// pausedErrorConverter holds client error serialization until the handler
// closes the body, after an independent upstream failure has been observed.
type pausedErrorConverter struct {
	frameConverter
	entered chan struct{}
	release <-chan struct{}
}

func (c *pausedErrorConverter) ErrorEvent(err error) (frameEvent, bool) {
	close(c.entered)
	<-c.release
	return c.frameConverter.ErrorEvent(err)
}

func TestPingFailureKeepsPreviouslyObservedUpstreamFailure(t *testing.T) {
	readFailure := errors.New("upstream connection reset")
	for _, tc := range []struct {
		name               string
		sourceErr          error
		wantErr            error
		pauseSerialization bool
	}{
		{name: "read error", sourceErr: readFailure, wantErr: readFailure},
		{name: "truncated EOF", wantErr: errStreamTruncated},
		{name: "pending upstream error event", sourceErr: readFailure, wantErr: readFailure, pauseSerialization: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			defer pr.Close()
			defer pw.Close()
			body := &pingFailureBody{PipeReader: pr, closed: make(chan struct{}), readError: make(chan struct{})}
			policy := permissiveLossPolicy()
			exchange := testStreamContext()
			var converter frameConverter = newChatToAnthropicConverter(
				newChatResponsesStreamState(exchange, policy, ChatCapabilities{}, "resp_1", "m", 1, nil),
				newAnthropicResponsesStreamState(exchange, policy, ChatCapabilities{}, "msg_1", "m", 1),
			)
			var paused *pausedErrorConverter
			if tc.pauseSerialization {
				paused = &pausedErrorConverter{frameConverter: converter, entered: make(chan struct{}), release: body.closed}
				converter = paused
			}
			reader := newConvertingReaderWithLimits(NewSSEReaderWithLimits(body, 0, 0), converter, 0, 0, 0)
			published := make(chan error, 1)
			w := &pingFailureWriter{
				header: http.Header{}, failed: make(chan struct{}),
				beforeFailure: func() {
					// Hold the ping write while an independent upstream failure
					// reaches the reader. Err waits for that Read to finish, so
					// the error is published before the ping can fail and cancel.
					_ = pw.CloseWithError(tc.sourceErr)
					<-body.readError
					if paused != nil {
						<-paused.entered
						return
					}
					published <- reader.Err()
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			sent := make(chan struct{})
			go func() {
				defer close(sent)
				_, _ = io.WriteString(pw, sseChatContent("hi"))
			}()
			observation := runTranslatedStream(ctx, w, body, reader, time.Millisecond)
			<-sent
			if paused == nil {
				select {
				case err := <-published:
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("reader failure before ping failed = %v, want %v", err, tc.wantErr)
					}
				default:
					t.Fatal("the ping did not fail after observing the upstream failure")
				}
			}
			if !errors.Is(observation.ReaderErr, tc.wantErr) {
				t.Fatalf("reader failure = %v, want %v", observation.ReaderErr, tc.wantErr)
			}
			if got := classifyStreamObservation(observation); got != streamOutcomeUpstreamFailure {
				t.Fatalf("outcome = %s, want upstream failure; observation = %+v", got, observation)
			}
		})
	}
}
