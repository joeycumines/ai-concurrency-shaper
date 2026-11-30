package transcode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type chunkedReader struct {
	data  []byte
	pos   int
	sizes []int
	idx   int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	sz := r.sizes[r.idx%len(r.sizes)]
	r.idx++
	if sz > len(p) {
		sz = len(p)
	}
	rem := len(r.data) - r.pos
	if sz > rem {
		sz = rem
	}
	copy(p[:sz], r.data[r.pos:r.pos+sz])
	r.pos += sz
	return sz, nil
}

func TestStreamAlgebraChunkInvarianceAndTruncationSafety(t *testing.T) {
	// Stream includes multibyte UTF-8 ("日本語"), JSON escape ("\"ok\""), and a tool call.
	sse := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"日本語 \\\"ok\\\"\"},\"finish_reason\":null}]}\r\n\r\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"f\",\"arguments\":\"{\\\"x\\\":1}\"}}]},\"finish_reason\":null}]}\r\n\r\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":3,\"total_tokens\":7,\"prompt_tokens_details\":{\"cached_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":0}}}\r\n\r\n" +
		"data: [DONE]\r\n\r\n"

	policy := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureUsageUnknown:          {},
		FeatureUsageCacheReadUnknown: {},
		FeatureUsageCacheWriteUnknown: {},
		FeatureUsageReasoningUnknown: {},
	}}

	runWithChunks := func(clientProto ClientProtocol, path, reqBody string, raw string, sizes []int) string {
		clientPath := path
		if clientProto == ClientGemini {
			clientPath = "/v1beta/models/{model}:generateContent"
		}
		handler := NewTranscodeHandler(
			HandlerConfig{
				Mapping: Mapping{
					ClientProtocol:     clientProto,
					UpstreamProtocol:   UpstreamChatCompletions,
					ClientRoute:        RouteKey{Method: http.MethodPost, Path: clientPath},
					UpstreamPath:       "/v1/chat/completions",
					ModelMap:           ModelMap{AllowIdentity: true},
					Auth:               AuthPolicy{Mode: AuthNone},
					AllowedClientQuery: map[string]struct{}{},
					LossPolicy:         policy,
				},
				Upstream: mustParseURL(t, "https://upstream.example"),
				BodyLimits: BodyLimits{
					AcceptedRequestBytes:    1 << 20,
					SuccessfulResponseBytes: 1 << 20,
				},
			},
			func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(&chunkedReader{data: []byte(raw), sizes: sizes}),
				}, nil
			},
			nil,
		)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(reqBody))
		handler.ServeHTTP(rec, req)
		return rec.Body.String()
	}

	// 1. Chunk invariance: 1-byte, 3-byte, 7-byte, and whole-buffer reads must yield identical bytes
	// (normalizing only generated response/message IDs if any).
	t.Run("chunk_invariance_messages", func(t *testing.T) {
		reqBody := `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"go"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`
		whole := runWithChunks(ClientMessages, "/v1/messages", reqBody, sse, []int{len(sse)})
		want := accumulateMessages(t, whole)
		if !want.finished || want.text != `日本語 "ok"` || want.tools["f"] != `{"x":1}` {
			t.Fatalf("baseline failed: %+v", want)
		}
		for _, sizes := range [][]int{{1}, {2}, {3, 5, 1, 7}, {13, 2, 19}} {
			got := accumulateMessages(t, runWithChunks(ClientMessages, "/v1/messages", reqBody, sse, sizes))
			if got.finished != want.finished || got.text != want.text || got.tools["f"] != want.tools["f"] || got.stop != want.stop {
				t.Fatalf("chunking %v diverged: got %+v want %+v", sizes, got, want)
			}
		}
	})

	// 2. Truncation safety: cutting the upstream before finish_reason must NEVER report success.
	t.Run("truncation_never_reports_success", func(t *testing.T) {
		reqBody := `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"go"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`
		frames := strings.Split(strings.TrimSpace(sse), "\r\n\r\n")
		for cut := 1; cut < len(frames)-1; cut++ {
			truncated := strings.Join(frames[:cut], "\r\n\r\n") + "\r\n\r\n"
			out := runWithChunks(ClientMessages, "/v1/messages", reqBody, truncated, []int{17})
			got := accumulateMessages(t, out)
			if got.finished {
				t.Fatalf("truncated stream at frame %d reported message_stop:\n%s", cut, out)
			}
			if got.failed == "" {
				t.Fatalf("truncated stream at frame %d emitted no error event:\n%s", cut, out)
			}
		}
	})
}
