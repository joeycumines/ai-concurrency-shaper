package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/testcorpus"
)

// faultyReferenceStore is a shared store that honours cancellation as a network
// store does, and can be made to fail.
type faultyReferenceStore struct {
	*MemoryReferenceStore
	putErr, getErr error
}

func (s *faultyReferenceStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if err := errors.Join(ctx.Err(), s.putErr); err != nil {
		return err
	}
	return s.MemoryReferenceStore.Put(ctx, key, value, ttl)
}

func (s *faultyReferenceStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := errors.Join(ctx.Err(), s.getErr); err != nil {
		return nil, false, err
	}
	return s.MemoryReferenceStore.Get(ctx, key)
}

func captureTestLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &logged
}

// remoteContinuityHandler serves Responses clients from a chat upstream, with
// continuity in the given shared store. beforeEOF, when set, runs once the
// upstream reply is exhausted.
func remoteContinuityHandler(t *testing.T, shared ReasoningReferenceStore, beforeEOF func()) *TranscodeHandler {
	t.Helper()
	store := NewContinuityStore(ContinuityConfig{})
	store.EnableRedis(shared, time.Hour)
	mapping := responsesMapping(t)
	mapping.ModelMap = ModelMap{AllowIdentity: true}
	mapping.AllowedClientQuery = map[string]struct{}{}
	mapping.LossPolicy = allLossesPolicy()
	mapping.ReasoningCodec = testReasoningCodec(t, "key")
	return NewTranscodeHandler(
		HandlerConfig{
			Mapping:       mapping,
			Upstream:      mustParseURL(t, "https://upstream.example"),
			BodyLimits:    BodyLimits{AcceptedRequestBytes: 1 << 20, SuccessfulResponseBytes: 1 << 20},
			Continuity:    store,
			ContinuityKey: "route",
		},
		func(r *http.Request) (*http.Response, error) {
			sent, _ := io.ReadAll(r.Body)
			reply, contentType := `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, "application/json"
			if bytes.Contains(sent, []byte(`"stream":true`)) {
				reply, contentType = string(testcorpus.ChatCompletionsStreamSSE()), "text/event-stream"
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
				Body: io.NopCloser(io.MultiReader(strings.NewReader(reply), readerFunc(func([]byte) (int, error) {
					if beforeEOF != nil {
						beforeEOF()
					}
					return 0, io.EOF
				}))),
			}, nil
		}, nil)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestRemoteContinuityRecordOutlivesClient proves a client that leaves as its
// reply completes does not cancel the shared-store write of that conversation.
func TestRemoteContinuityRecordOutlivesClient(t *testing.T) {
	shared := &faultyReferenceStore{MemoryReferenceStore: NewMemoryReferenceStore(MemoryReferenceConfig{})}
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	h := remoteContinuityHandler(t, shared, leave)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"m","input":"q"}`)).WithContext(ctx))
	if ctx.Err() == nil {
		t.Fatal("the client never left")
	}
	if n := shared.Stats().Entries; n != 1 {
		t.Fatalf("the shared store holds %d chains, want 1", n)
	}
}

// TestRemoteContinuityFailuresAreLogged proves a shared store that cannot write
// or read a chain leaves the exchange successful and says why in the log.
func TestRemoteContinuityFailuresAreLogged(t *testing.T) {
	serve := func(h *TranscodeHandler, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
	}
	for name, body := range map[string]string{
		"batch write":  `{"model":"m","input":"private-question"}`,
		"stream write": `{"model":"m","input":"private-question","stream":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureTestLog(t)
			serve(remoteContinuityHandler(t, &faultyReferenceStore{
				MemoryReferenceStore: NewMemoryReferenceStore(MemoryReferenceConfig{}), putErr: errors.New("write refused"),
			}, nil), body)
			if !strings.Contains(logged.String(), "continuity store kept no history") || !strings.Contains(logged.String(), "write refused") {
				t.Fatalf("the failed write was not logged: %s", logged)
			}
			if strings.Contains(logged.String(), "private-question") {
				t.Fatalf("the log repeats the conversation: %s", logged)
			}
		})
	}
	const followUp = `{"model":"m","input":"q","previous_response_id":"resp_x"}`
	t.Run("read", func(t *testing.T) {
		logged := captureTestLog(t)
		serve(remoteContinuityHandler(t, &faultyReferenceStore{
			MemoryReferenceStore: NewMemoryReferenceStore(MemoryReferenceConfig{}), getErr: errors.New("read refused"),
		}, nil), followUp)
		if !strings.Contains(logged.String(), "could not resolve previous_response_id") || !strings.Contains(logged.String(), "read refused") {
			t.Fatalf("the failed read was not logged: %s", logged)
		}
	})
	t.Run("an unknown id is not a store failure", func(t *testing.T) {
		logged := captureTestLog(t)
		serve(remoteContinuityHandler(t, NewMemoryReferenceStore(MemoryReferenceConfig{}), nil), followUp)
		if strings.Contains(logged.String(), "could not resolve") {
			t.Fatalf("a clean miss was logged as a failure: %s", logged)
		}
	})
}
