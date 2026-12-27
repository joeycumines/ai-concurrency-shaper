package transcode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

const signedCallStream = `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"c1","name":"f","args":{}},"thoughtSignature":"c2ln"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}` + "\n\n"

// terminalWriter calls onTerminal before a write that carries the terminal
// frame, and fails that write with the error it returns.
type terminalWriter struct {
	*httptest.ResponseRecorder
	onTerminal func() error
}

func (w terminalWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("event: message_stop\n")) {
		if err := w.onTerminal(); err != nil {
			return 0, err
		}
	}
	return w.ResponseRecorder.Write(p)
}

// serveSignedCall streams reply from a Gemini upstream to a Messages client.
func serveSignedCall(store *GeminiSignatureStore, reply string, onTerminal func() error) Outcome {
	h := NewTranscodeHandler(HandlerConfig{
		Mapping: Mapping{
			ClientRoute: RouteKey{Method: http.MethodPost, Path: "/v1/messages"}, ClientProtocol: ClientMessages,
			UpstreamProtocol: UpstreamGemini, UpstreamPath: "/v1beta", ModelMap: ModelMap{AllowIdentity: true},
			Auth: AuthPolicy{Mode: AuthNone}, LossPolicy: allLossesPolicy(),
		},
		Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}, GeminiSignatures: store, GeminiSignatureScope: "p",
	}, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}, nil)
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`))
	ctx, sink := WithOutcomeSink(r.Context())
	h.ServeHTTP(terminalWriter{httptest.NewRecorder(), onTerminal}, r.WithContext(ctx))
	outcome, _ := sink.Load()
	return outcome
}

// TestStreamedSignatureReadyWithTerminal proves a streamed call's signature is
// in the store before the client can read the terminal frame, since the client's
// next request may arrive at once.
func TestStreamedSignatureReadyWithTerminal(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{})
	atTerminal := -1
	outcome := serveSignedCall(store, signedCallStream, func() error { atTerminal = store.Len(); return nil })
	if atTerminal != 1 || store.Len() != 1 {
		t.Fatalf("signatures at the terminal = %d and afterwards = %d, want 1 and 1", atTerminal, store.Len())
	}
	if outcome.StreamOutcome != streamOutcomeSuccess || !outcome.DownstreamComplete {
		t.Fatalf("outcome = %+v, want a completed success", outcome)
	}
}

// TestStreamedSignatureWithdrawnOnFailure proves an unsuccessful stream leaves
// the store as it found it: a truncated stream writes nothing, and one whose
// terminal cannot be delivered withdraws only its own write.
func TestStreamedSignatureWithdrawnOnFailure(t *testing.T) {
	refuse := func() error { return io.ErrClosedPipe }
	accept := func() error { return nil }
	truncated := strings.Replace(signedCallStream, `,"finishReason":"STOP"`, "", 1)

	for name, tc := range map[string]struct {
		reply      string
		onTerminal func() error
		want       streamOutcome
	}{
		"truncated":              {truncated, accept, streamOutcomeUpstreamFailure},
		"terminal write failure": {signedCallStream, refuse, streamOutcomeDownstreamFailure},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewGeminiSignatureStore(GeminiSignatureConfig{})
			var commits []string
			store.SetObserver(func(op, outcome string) {
				if op == "commit" {
					commits = append(commits, outcome)
				}
			})
			outcome := serveSignedCall(store, tc.reply, tc.onTerminal)
			if outcome.StreamOutcome != tc.want || (tc.want == streamOutcomeDownstreamFailure && outcome.DownstreamComplete) {
				t.Fatalf("outcome = %+v, want %v", outcome, tc.want)
			}
			if store.Len() != 0 {
				t.Fatalf("the store holds %d signatures, want 0", store.Len())
			}
			if !slices.Equal(commits, []string{"rollback"}) {
				t.Fatalf("commit outcomes = %v, want one rollback", commits)
			}
		})
	}

	t.Run("an earlier exchange keeps its signature", func(t *testing.T) {
		store := NewGeminiSignatureStore(GeminiSignatureConfig{})
		serveSignedCall(store, signedCallStream, accept)
		serveSignedCall(store, signedCallStream, refuse)
		serveSignedCall(store, strings.Replace(signedCallStream, "c2ln", "b3RoZXI", 1), refuse)
		if len(store.entries) != 1 {
			t.Fatalf("the store holds %d signatures, want 1", len(store.entries))
		}
		for key := range store.entries {
			if got, ok := store.Get(key); !ok || got != "c2ln" {
				t.Fatalf("signature = %q, %v; want the one the first exchange delivered", got, ok)
			}
		}
	})
}
