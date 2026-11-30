package transcode

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
		FeatureUsageUnknown:           {},
		FeatureUsageCacheReadUnknown:  {},
		FeatureUsageCacheWriteUnknown: {},
		FeatureUsageReasoningUnknown:  {},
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

	// 3. MR-S stream-vs-batch agreement: assembling the streamed response must
	// match the non-streaming response on text, tool calls, and stop reason.
	t.Run("mrs_stream_batch_agreement", func(t *testing.T) {
		batchJSON := `{"id":"c1","object":"chat.completion","created":1700000000,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"日本語 \"ok\"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`
		reqBody := `{"model":"m","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"go"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`
		handler := NewTranscodeHandler(
			HandlerConfig{
				Mapping: Mapping{
					ClientProtocol:     ClientMessages,
					UpstreamProtocol:   UpstreamChatCompletions,
					ClientRoute:        RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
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
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(batchJSON)),
				}, nil
			},
			nil,
		)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(reqBody)))
		if rec.Code != http.StatusOK {
			t.Fatalf("batch status=%d body=%s", rec.Code, rec.Body.String())
		}
		var batchMsg struct {
			StopReason string `json:"stop_reason"`
			Content    []struct {
				Type  string          `json:"type"`
				Text  string          `json:"text"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &batchMsg); err != nil {
			t.Fatalf("unmarshal batch: %v", err)
		}
		streamOut := runWithChunks(ClientMessages, "/v1/messages", strings.Replace(reqBody, `"stream":false`, `"stream":true`, 1), sse, []int{11})
		acc := accumulateMessages(t, streamOut)
		if !acc.finished || acc.stop != batchMsg.StopReason {
			t.Fatalf("MR-S stop mismatch: stream=%q batch=%q", acc.stop, batchMsg.StopReason)
		}
		var batchText string
		for _, b := range batchMsg.Content {
			if b.Type == "text" {
				batchText += b.Text
			}
			if b.Type == "tool_use" && acc.tools[b.Name] != string(b.Input) {
				t.Fatalf("MR-S tool %q mismatch: stream=%s batch=%s", b.Name, acc.tools[b.Name], string(b.Input))
			}
		}
		if acc.text != batchText {
			t.Fatalf("MR-S text mismatch: stream=%q batch=%q", acc.text, batchText)
		}
	})

	// 4. Anthropic ping keepalive fires during silent upstream pause after message_start
	// and never after message_stop.
	t.Run("anthropic_ping_keepalive_during_silence", func(t *testing.T) {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = pw.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"))
			time.Sleep(60 * time.Millisecond)
			_, _ = pw.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
			_, _ = pw.Write([]byte("data: [DONE]\n\n"))
		}()
		handler := NewTranscodeHandler(
			HandlerConfig{
				Mapping: Mapping{
					ClientProtocol:        ClientMessages,
					UpstreamProtocol:      UpstreamChatCompletions,
					ClientRoute:           RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
					UpstreamPath:          "/v1/chat/completions",
					ModelMap:              ModelMap{AllowIdentity: true},
					Auth:                  AuthPolicy{Mode: AuthNone},
					AllowedClientQuery:    map[string]struct{}{},
					LossPolicy:            policy,
					AnthropicPingInterval: 15 * time.Millisecond,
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
					Body:       pr,
				}, nil
			},
			nil,
		)
		rec := httptest.NewRecorder()
		reqBody := `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"go"}]}`
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(reqBody)))
		body := rec.Body.String()
		startIdx := strings.Index(body, "event: message_start")
		pingIdx := strings.Index(body, "event: ping")
		stopIdx := strings.Index(body, "event: message_stop")
		if startIdx < 0 || pingIdx < 0 || stopIdx < 0 {
			t.Fatalf("missing expected events (start=%d ping=%d stop=%d):\n%s", startIdx, pingIdx, stopIdx, body)
		}
		if !(startIdx < pingIdx && pingIdx < stopIdx) {
			t.Fatalf("ping out of lifecycle bounds (start=%d ping=%d stop=%d)", startIdx, pingIdx, stopIdx)
		}
		if strings.LastIndex(body, "event: ping") > stopIdx {
			t.Fatalf("ping emitted after message_stop:\n%s", body)
		}
	})
}
