package transcode

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// geminiMessagesStreamHandler serves a streamGenerateContent exchange over an
// Anthropic Messages upstream with the given SSE body. The upstream request
// body is stored in captured when it is non-nil, and allowed lists the losses
// the policy approves.
func geminiMessagesStreamHandler(t *testing.T, sse string, captured *string, allowed ...Feature) http.Handler {
	t.Helper()
	key, err := NewRouteKey(http.MethodPost, "/v1beta/models/{model}:generateContent")
	if err != nil {
		t.Fatal(err)
	}
	// The usage approvals match the chat-upstream harness: the Messages
	// upstream carries no reasoning breakdown unless the provider sends one.
	policy := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureUsageUnknown:           {},
		FeatureUsageCacheReadUnknown:  {},
		FeatureUsageCacheWriteUnknown: {},
		FeatureUsageReasoningUnknown:  {},
	}}
	for _, feature := range allowed {
		policy.Allowed[feature] = struct{}{}
	}
	mapping := Mapping{
		ClientRoute:      key,
		ClientProtocol:   ClientGemini,
		UpstreamProtocol: UpstreamMessages,
		UpstreamPath:     "/v1/messages",
		ModelMap:         ModelMap{AllowIdentity: true},
		Auth:             AuthPolicy{Mode: AuthNone},
		LossPolicy:       policy,
	}
	return NewTranscodeHandler(
		HandlerConfig{
			Mapping:  mapping,
			Upstream: mustParseURL(t, "https://upstream.example"),
			BodyLimits: BodyLimits{
				AcceptedRequestBytes:    1 << 20,
				SuccessfulResponseBytes: 1 << 20,
			},
		},
		func(req *http.Request) (*http.Response, error) {
			if captured != nil {
				data, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				*captured = string(data)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		},
		nil,
	)
}

const geminiMessagesStreamTarget = "/v1beta/models/claude-x:streamGenerateContent?alt=sse"

// anthropicStartSSE opens a message with the given input token count.
const anthropicStartSSE = "" +
	"event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-x","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":1}}}` + "\n\n"

// anthropicTextBlockSSE is one text block made of two deltas, with a ping in
// between that carries no content.
const anthropicTextBlockSSE = "" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: ping\n" +
	`data: {"type":"ping"}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hel"}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}` + "\n\n" +
	"event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":0}` + "\n\n"

func anthropicStopSSE(stopReason string) string {
	return "" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"` + stopReason + `","stop_sequence":null},"usage":{"output_tokens":2}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

func TestGeminiStreamMessagesTextAndTerminal(t *testing.T) {
	sse := anthropicStartSSE + anthropicTextBlockSSE + anthropicStopSSE("end_turn")
	var captured string
	rec := serveGeminiStreamBody(t,
		geminiMessagesStreamHandler(t, sse, &captured),
		geminiMessagesStreamTarget,
		geminiMessagesBody,
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(captured, `"stream":true`) || !strings.Contains(captured, `"max_tokens":64`) {
		t.Fatalf("upstream body %s", captured)
	}
	frames := geminiStreamFrames(t, rec.Body.String())
	assertSingleTerminal(t, frames)
	if got := geminiFrameText(frames); got != "hello" {
		t.Fatalf("text %q, want hello", got)
	}
	if finish := geminiFrameFinish(frames[len(frames)-1]); finish != "STOP" {
		t.Fatalf("finish %q, want STOP; body %s", finish, rec.Body.String())
	}
}

func TestGeminiStreamMessagesToolCall(t *testing.T) {
	sse := anthropicStartSSE +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"x\"}"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		anthropicStopSSE("tool_use")
	rec := serveGeminiStreamBody(t,
		geminiMessagesStreamHandler(t, sse, nil),
		geminiMessagesStreamTarget,
		geminiMessagesBody,
	)
	frames := geminiStreamFrames(t, rec.Body.String())
	assertSingleTerminal(t, frames)
	body := rec.Body.String()
	if !strings.Contains(body, `"functionCall"`) || !strings.Contains(body, `"name":"lookup"`) {
		t.Fatalf("no function call in stream: %s", body)
	}
	if !strings.Contains(body, `"q":"x"`) {
		t.Fatalf("arguments not carried through: %s", body)
	}
}

// anthropicThinkingSSE is a thinking block followed by an answer block.
const anthropicThinkingSSE = "" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}` + "\n\n" +
	"event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":0}` + "\n\n" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}` + "\n\n" +
	"event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":1}` + "\n\n"

// TestGeminiStreamMessagesMCPToolCall proves a streamed mcp_tool_use block
// becomes a function call downstream: the client-side call under a server
// spelling maps 1:1 across the stream start and stop arms alike.
func TestGeminiStreamMessagesMCPToolCall(t *testing.T) {
	sse := anthropicStartSSE +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"mcp_tool_use","id":"mcp_tool_1","server_name":"calendar","name":"create_event","input":{}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"title\":\"x\"}"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		anthropicStopSSE("tool_use")
	rec := serveGeminiStreamBody(t,
		geminiMessagesStreamHandler(t, sse, nil),
		geminiMessagesStreamTarget,
		geminiMessagesBody,
	)
	frames := geminiStreamFrames(t, rec.Body.String())
	assertSingleTerminal(t, frames)
	body := rec.Body.String()
	if !strings.Contains(body, `"functionCall"`) || !strings.Contains(body, `"name":"create_event"`) {
		t.Fatalf("no function call in stream: %s", body)
	}
	if !strings.Contains(body, `"title":"x"`) {
		t.Fatalf("arguments not carried through: %s", body)
	}
}

// TestGeminiStreamMessagesResultBlockFails proves a streamed
// mcp_tool_result block on the response surface fails the exchange
// instead of being absorbed.
func TestGeminiStreamMessagesResultBlockFails(t *testing.T) {
	sse := anthropicStartSSE +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"mcp_tool_result","tool_use_id":"mcp_tool_1","content":"done"}}` + "\n\n" +
		anthropicStopSSE("end_turn")
	rec := serveGeminiStreamBody(t,
		geminiMessagesStreamHandler(t, sse, nil, FeatureAnthropicServerToolOutput),
		geminiMessagesStreamTarget,
		geminiMessagesBody,
	)
	frames := geminiStreamFrames(t, rec.Body.String())
	for _, frame := range frames {
		if geminiFrameFinish(frame) != "" {
			t.Fatalf("a request-only result block reported success: %v", frame)
		}
	}
	if _, ok := frames[len(frames)-1]["error"]; !ok {
		t.Fatalf("result block did not end in an error frame: %v", frames)
	}
}

func TestGeminiStreamMessagesThinkingNeedsApproval(t *testing.T) {
	t.Run("refused when the loss is not approved", func(t *testing.T) {
		sse := anthropicStartSSE + anthropicThinkingSSE + anthropicStopSSE("end_turn")
		rec := serveGeminiStreamBody(t,
			geminiMessagesStreamHandler(t, sse, nil),
			geminiMessagesStreamTarget,
			geminiMessagesBody,
		)
		frames := geminiStreamFrames(t, rec.Body.String())
		for _, frame := range frames {
			if geminiFrameFinish(frame) != "" {
				t.Fatalf("unapproved thinking reported success: %v", frame)
			}
		}
		if _, ok := frames[len(frames)-1]["error"]; !ok {
			t.Fatalf("unapproved thinking did not end in an error frame: %v", frames)
		}
	})

	t.Run("approved loss drops the thinking and keeps the answer", func(t *testing.T) {
		sse := anthropicStartSSE + anthropicThinkingSSE + anthropicStopSSE("end_turn")
		rec := serveGeminiStreamBody(t,
			geminiMessagesStreamHandler(t, sse, nil, FeatureAuthenticatedThinking),
			geminiMessagesStreamTarget,
			geminiMessagesBody,
		)
		frames := geminiStreamFrames(t, rec.Body.String())
		assertSingleTerminal(t, frames)
		if got := geminiFrameText(frames); got != "answer" {
			t.Fatalf("text %q, want answer", got)
		}
		if strings.Contains(rec.Body.String(), "hmm") {
			t.Fatalf("thinking text reached the client: %s", rec.Body.String())
		}
	})
}

func TestGeminiStreamMessagesMaxTokensIsIncomplete(t *testing.T) {
	sse := anthropicStartSSE + anthropicTextBlockSSE + anthropicStopSSE("max_tokens")
	rec := serveGeminiStreamBody(t,
		geminiMessagesStreamHandler(t, sse, nil),
		geminiMessagesStreamTarget,
		geminiMessagesBody,
	)
	frames := geminiStreamFrames(t, rec.Body.String())
	assertSingleTerminal(t, frames)
	if finish := geminiFrameFinish(frames[len(frames)-1]); finish != "MAX_TOKENS" {
		t.Fatalf("finish %q, want MAX_TOKENS; body %s", finish, rec.Body.String())
	}
}

// TestGeminiStreamMessagesUnclosedBlockErrorIsStable proves the diagnostic
// names the earliest unclosed block regardless of Go's map iteration order.
func TestGeminiStreamMessagesUnclosedBlockErrorIsStable(t *testing.T) {
	sse := anthropicStartSSE +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n" +
		anthropicStopSSE("end_turn")
	for range 20 {
		rec := serveGeminiStreamBody(t,
			geminiMessagesStreamHandler(t, sse, nil),
			geminiMessagesStreamTarget,
			geminiMessagesBody,
		)
		frames := geminiStreamFrames(t, rec.Body.String())
		if len(frames) == 0 {
			t.Fatalf("no frames; body %q", rec.Body.String())
		}
		last := frames[len(frames)-1]
		if _, ok := last["error"]; !ok {
			t.Fatalf("two unclosed blocks did not fail the stream: %v", last)
		}
		if message, _ := last["error"].(map[string]any)["message"].(string); !strings.Contains(message, "content block 0 stopped") {
			t.Fatalf("unclosed-block diagnostic is not stable: %v", last["error"])
		}
	}
}

func TestGeminiStreamMessagesFailuresNeverSucceed(t *testing.T) {
	tests := []struct {
		name string
		sse  string
	}{
		{
			name: "truncated before message_stop",
			sse:  anthropicStartSSE + anthropicTextBlockSSE,
		},
		{
			name: "upstream error event",
			sse: anthropicStartSSE + anthropicTextBlockSSE +
				"event: error\n" +
				`data: {"type":"error","error":{"type":"overloaded_error","message":"busy"}}` + "\n\n",
		},
		{
			name: "malformed frame",
			sse:  anthropicStartSSE + "event: content_block_start\ndata: {\"type\": oops\n\n",
		},
		{
			name: "event name disagrees with the JSON type",
			sse:  anthropicStartSSE + "event: ping\n" + `data: {"type":"message_stop"}` + "\n\n",
		},
		{
			name: "message_stop with an open block",
			sse: anthropicStartSSE +
				"event: content_block_start\n" +
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
				anthropicStopSSE("end_turn"),
		},
		{
			name: "contradictory second stop reason",
			sse: anthropicStartSSE + anthropicTextBlockSSE +
				"event: message_delta\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null},"usage":{"output_tokens":2}}` + "\n\n" +
				anthropicStopSSE("end_turn"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := serveGeminiStreamBody(t,
				geminiMessagesStreamHandler(t, tt.sse, nil),
				geminiMessagesStreamTarget,
				geminiMessagesBody,
			)
			frames := geminiStreamFrames(t, rec.Body.String())
			if len(frames) == 0 {
				t.Fatalf("no frames; body %q", rec.Body.String())
			}
			for _, frame := range frames {
				if geminiFrameFinish(frame) != "" {
					t.Fatalf("failed stream reported success: %v", frame)
				}
			}
			if _, ok := frames[len(frames)-1]["error"]; !ok {
				t.Fatalf("failed stream did not end in an error frame: %v", frames)
			}
		})
	}
}

func TestGeminiStreamMessagesToleratesEnvelopeExtensions(t *testing.T) {
	start := "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-x","stop_reason":null,"stop_sequence":null,"container":null,"usage":{"input_tokens":3,"output_tokens":1,"service_tier":"standard","cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"server_tool_use":{"web_search_requests":0}}}}` + "\n\n"
	stop := "" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null,"stop_details":null},"usage":{"output_tokens":2,"server_tool_use":{"web_search_requests":0}}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
	rec := serveGeminiStreamBody(t,
		geminiMessagesStreamHandler(t, start+anthropicTextBlockSSE+stop, nil),
		geminiMessagesStreamTarget,
		geminiMessagesBody,
	)
	frames := geminiStreamFrames(t, rec.Body.String())
	assertSingleTerminal(t, frames)
	if got := geminiFrameText(frames); got != "hello" {
		t.Fatalf("text %q, want hello; body %s", got, rec.Body.String())
	}
	if finish := geminiFrameFinish(frames[len(frames)-1]); finish != "STOP" {
		t.Fatalf("finish %q, want STOP; body %s", finish, rec.Body.String())
	}
}

func TestDecodeAnthropicStreamFrameContentStaysStrict(t *testing.T) {
	_, err := decodeAnthropicStreamFrame(SSEEvent{
		Event: "content_block_delta",
		Data:  []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x","surprise":1}}`),
	})
	if _, ok := errors.AsType[*UpstreamWireError](err); !ok {
		t.Fatalf("unknown field on a content delta: err = %T %v, want *UpstreamWireError", err, err)
	}
	_, err = decodeAnthropicStreamFrame(SSEEvent{
		Event: "content_block_start",
		Data:  []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","surprise":1}}`),
	})
	if err == nil {
		t.Fatal("unknown field on a content block: nil error, want rejection")
	}
}

func TestAnthropicUpstreamStreamBudgetIsUpstreamFault(t *testing.T) {
	s := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", LossPolicy{})
	s.budget.events = s.budget.eventsBudget
	_, err := s.Convert(anthropicmessages.StreamEvent{Type: anthropicmessages.StreamEventTypePing})
	if !isUpstreamConversionError(err) {
		t.Fatalf("event budget: err = %T %v, want an upstream conversion error", err, err)
	}
}

func TestGeminiStreamMessagesErrorEventLatchesFailure(t *testing.T) {
	// The upstream error event is a failure terminal: the composed converter
	// and the upstream state must keep reporting it, never a clean terminal.
	upstream := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", usageOnlyPolicy())
	gemini := newGeminiStreamClientState(
		testStreamContext(), UpstreamMessages, usageOnlyPolicy(), "resp_1", "claude-x",
	)
	converter := newMessagesToGeminiConverter(upstream, gemini)

	if _, err := converter.Convert(SSEEvent{
		Event: "message_start",
		Data:  []byte(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-x","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}}`),
	}); err != nil {
		t.Fatalf("message_start: %v", err)
	}
	if _, err := converter.Convert(SSEEvent{
		Event: "error",
		Data:  []byte(`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`),
	}); err == nil || !isUpstreamConversionError(err) {
		t.Fatalf("error event: err = %T %v, want an upstream conversion error", err, err)
	}
	latched := upstream.streamError
	if latched == nil || !strings.Contains(latched.Error(), "busy") {
		t.Fatalf("upstream failure not latched: %v", latched)
	}
	if _, err := upstream.Convert(anthropicmessages.StreamEvent{
		Type: anthropicmessages.StreamEventTypePing,
	}); !errors.Is(err, latched) {
		t.Fatalf("event after error: err = %v, want the latched %v", err, latched)
	}
	batch, err := converter.FinalizeEOF()
	if !errors.Is(err, latched) {
		t.Fatalf("FinalizeEOF after error event: err = %v, want the latched %v", err, latched)
	}
	if batch.Terminal || len(batch.Events) != 0 {
		t.Fatalf("FinalizeEOF after error event released %+v", batch)
	}

	// An error event with no message still names the failure type, so the
	// latched failure and the client-facing event are not blank.
	blank := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", usageOnlyPolicy())
	if _, err := blank.Convert(anthropicmessages.StreamEvent{
		Type: anthropicmessages.StreamEventTypeError,
		Error: &anthropicmessages.StreamError{
			Type: "overloaded_error",
		},
	}); err != nil {
		t.Fatalf("blank error event: %v", err)
	}
	if blank.streamError == nil || !strings.Contains(blank.streamError.Error(), "overloaded_error") {
		t.Fatalf("blank error event latched %v, want a message naming the type", blank.streamError)
	}
}

func TestGeminiStreamMessagesStopFailuresLatch(t *testing.T) {
	// A message_stop that fails — an unrepresentable stop reason, an unknown
	// one, or a terminal the Gemini state refuses — is a stream failure:
	// FinalizeEOF must return it, never a clean terminal, and the usage note
	// must not be recorded for a stop that never committed.
	newConverter := func() (*messagesToGeminiConverter, *anthropicUpstreamResponsesStreamState) {
		upstream := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", usageOnlyPolicy())
		gemini := newGeminiStreamClientState(
			testStreamContext(), UpstreamMessages, usageOnlyPolicy(), "resp_1", "claude-x",
		)
		return newMessagesToGeminiConverter(upstream, gemini), upstream
	}
	start := func(t *testing.T, c *messagesToGeminiConverter) {
		t.Helper()
		if _, err := c.Convert(SSEEvent{
			Event: "message_start",
			Data:  []byte(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-x","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":1}}}`),
		}); err != nil {
			t.Fatalf("message_start: %v", err)
		}
	}
	messageDelta := func(t *testing.T, c *messagesToGeminiConverter, stopReason string) {
		t.Helper()
		if _, err := c.Convert(SSEEvent{
			Event: "message_delta",
			Data:  []byte(`{"type":"message_delta","delta":{"stop_reason":"` + stopReason + `","stop_sequence":null},"usage":{"output_tokens":2}}`),
		}); err != nil {
			t.Fatalf("message_delta(%s): %v", stopReason, err)
		}
	}
	messageStop := func(t *testing.T, c *messagesToGeminiConverter) error {
		t.Helper()
		_, err := c.Convert(SSEEvent{
			Event: "message_stop",
			Data:  []byte(`{"type":"message_stop"}`),
		})
		return err
	}

	t.Run("pause_turn", func(t *testing.T) {
		c, upstream := newConverter()
		start(t, c)
		messageDelta(t, c, "pause_turn")
		err := messageStop(t, c)
		if _, ok := errors.AsType[*UnrepresentableError](err); !ok {
			t.Fatalf("message_stop(pause_turn): err = %T %v, want *UnrepresentableError", err, err)
		}
		if n := countReportFeature(upstream.report, FeatureUsageTotalDerived); n != 0 {
			t.Fatalf("usage note recorded for a refused stop: %+v", upstream.report.Losses)
		}
		batch, finalize := c.FinalizeEOF()
		if !errors.Is(finalize, err) {
			t.Fatalf("FinalizeEOF after pause_turn: err = %v, want the latched %v", finalize, err)
		}
		if batch.Terminal || len(batch.Events) != 0 {
			t.Fatalf("FinalizeEOF after pause_turn released %+v", batch)
		}
	})

	t.Run("unknown stop reason", func(t *testing.T) {
		c, upstream := newConverter()
		start(t, c)
		messageDelta(t, c, "because")
		err := messageStop(t, c)
		if err == nil || !isUpstreamConversionError(err) {
			t.Fatalf("message_stop(unknown): err = %T %v, want an upstream conversion error", err, err)
		}
		if n := countReportFeature(upstream.report, FeatureUsageTotalDerived); n != 0 {
			t.Fatalf("usage note recorded for a refused stop: %+v", upstream.report.Losses)
		}
		batch, finalize := c.FinalizeEOF()
		if !errors.Is(finalize, err) {
			t.Fatalf("FinalizeEOF after an unknown stop reason: err = %v, want the latched %v", finalize, err)
		}
		if batch.Terminal || len(batch.Events) != 0 {
			t.Fatalf("FinalizeEOF after an unknown stop reason released %+v", batch)
		}
	})

	t.Run("terminal conversion refusal", func(t *testing.T) {
		// The message_stop itself is valid, but the Gemini client state
		// refuses the terminal: strict policy rejects the absent usage (this
		// delta carries no usage object, so the whole usage is unknown). The
		// composition must stay failed, never report a clean terminal.
		ctx := testStreamContext()
		ctx.LossPolicy = StrictLossPolicy()
		upstream := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", usageOnlyPolicy())
		gemini := newGeminiStreamClientState(ctx, UpstreamMessages, StrictLossPolicy(), "resp_1", "claude-x")
		c := newMessagesToGeminiConverter(upstream, gemini)
		start(t, c)
		if _, err := c.Convert(SSEEvent{
			Event: "message_delta",
			Data:  []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`),
		}); err != nil {
			t.Fatalf("message_delta without usage: %v", err)
		}
		err := messageStop(t, c)
		var unsupported *UnsupportedFeatureError
		if !errors.As(err, &unsupported) || unsupported.Feature != string(FeatureUsageUnknown) {
			t.Fatalf("message_stop with an unknown-usage terminal: err = %T %v, want UnsupportedFeatureError(%s)", err, err, FeatureUsageUnknown)
		}
		batch, finalize := c.FinalizeEOF()
		if !errors.Is(finalize, err) {
			t.Fatalf("FinalizeEOF after a refused terminal: err = %v, want the latched %v", finalize, err)
		}
		if batch.Terminal || len(batch.Events) != 0 {
			t.Fatalf("FinalizeEOF after a refused terminal released %+v", batch)
		}
	})

	t.Run("a normal stop still completes and notes the derived total", func(t *testing.T) {
		ctx := testStreamContext()
		ctx.LossPolicy = usageOnlyPolicy()
		upstream := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", usageOnlyPolicy())
		gemini := newGeminiStreamClientState(ctx, UpstreamMessages, usageOnlyPolicy(), "resp_1", "claude-x")
		c := newMessagesToGeminiConverter(upstream, gemini)
		start(t, c)
		messageDelta(t, c, "end_turn")
		batch, err := c.Convert(SSEEvent{
			Event: "message_stop",
			Data:  []byte(`{"type":"message_stop"}`),
		})
		if err != nil {
			t.Fatalf("message_stop(end_turn): %v", err)
		}
		if !batch.Terminal {
			t.Fatalf("normal message_stop produced no terminal: %+v", batch)
		}
		if n := countReportFeature(upstream.report, FeatureUsageTotalDerived); n != 1 {
			t.Fatalf("usage note for a normal stop recorded %d times, want 1: %+v", n, upstream.report.Losses)
		}
		final, err := c.FinalizeEOF()
		if err != nil {
			t.Fatalf("FinalizeEOF after a normal stop: %v", err)
		}
		if !final.Terminal {
			t.Fatalf("FinalizeEOF after a normal stop: %+v", final)
		}
	})
}

func TestAnthropicUpstreamIgnoredBlockLossesAreGated(t *testing.T) {
	policy := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureAuthenticatedThinking:     {},
		FeatureAnthropicServerToolOutput: {},
	}}
	newState := func(t *testing.T) *anthropicUpstreamResponsesStreamState {
		t.Helper()
		s := newAnthropicUpstreamResponsesStreamState("resp_1", "claude-x", policy)
		if _, err := s.Convert(anthropicmessages.StreamEvent{
			Type:    anthropicmessages.StreamEventTypeMessageStart,
			Message: &anthropicmessages.Response{},
		}); err != nil {
			t.Fatalf("message_start: %v", err)
		}
		return s
	}
	blockStart := func(index int, kind anthropicmessages.ContentBlockType) anthropicmessages.StreamEvent {
		return anthropicmessages.StreamEvent{
			Type:         anthropicmessages.StreamEventTypeContentBlockStart,
			Index:        new(index),
			ContentBlock: &anthropicmessages.ContentBlock{Type: kind},
		}
	}

	// Repeated ignored blocks record one loss per stream, not one per block.
	s := newState(t)
	for index, kind := range []anthropicmessages.ContentBlockType{
		anthropicmessages.ContentBlockTypeThinking,
		anthropicmessages.ContentBlockTypeRedactedThinking,
	} {
		if _, err := s.Convert(blockStart(index, kind)); err != nil {
			t.Fatalf("thinking block %d: %v", index, err)
		}
	}
	if n := countReportFeature(s.report, FeatureAuthenticatedThinking); n != 1 {
		t.Fatalf("thinking loss recorded %d times, want 1: %+v", n, s.report.Losses)
	}

	s = newState(t)
	for index, kind := range []anthropicmessages.ContentBlockType{
		anthropicmessages.ContentBlockTypeServerToolUse,
		anthropicmessages.ContentBlockTypeWebSearchToolResult,
	} {
		if _, err := s.Convert(blockStart(index, kind)); err != nil {
			t.Fatalf("server tool block %d: %v", index, err)
		}
	}
	if n := countReportFeature(s.report, FeatureAnthropicServerToolOutput); n != 1 {
		t.Fatalf("server-tool loss recorded %d times, want 1: %+v", n, s.report.Losses)
	}

	// A block rejected by the state-entry budget records no loss.
	s = newState(t)
	s.budget.stateEntries = s.budget.stateEntriesBudget
	if _, err := s.Convert(blockStart(0, anthropicmessages.ContentBlockTypeThinking)); err == nil {
		t.Fatal("thinking block over the state-entry budget: nil error")
	}
	if reportHasFeature(s.report, FeatureAuthenticatedThinking) {
		t.Fatalf("thinking loss recorded for a rejected block: %+v", s.report.Losses)
	}
	s = newState(t)
	s.budget.stateEntries = s.budget.stateEntriesBudget
	if _, err := s.Convert(blockStart(0, anthropicmessages.ContentBlockTypeServerToolUse)); err == nil {
		t.Fatal("server tool block over the state-entry budget: nil error")
	}
	if reportHasFeature(s.report, FeatureAnthropicServerToolOutput) {
		t.Fatalf("server-tool loss recorded for a rejected block: %+v", s.report.Losses)
	}
}

// TestGeminiStreamMessagesInputTransformations proves the STREAM path records
// the upstream input_transformations extension exactly like the batch path:
// one metric increment per entry, with unknown reasons folded into "other".
func TestGeminiStreamMessagesInputTransformations(t *testing.T) {
	collector := metrics.NewCollector()
	sse := "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-x","stop_reason":null,"stop_sequence":null,"input_transformations":[{"reason":"prefix_binding_mismatch"},{"reason":"brand_new"},{"note":"no reason"}],"usage":{"input_tokens":3,"output_tokens":1}}}` + "\n\n" +
		anthropicStopSSE("end_turn")
	key, err := NewRouteKey(http.MethodPost, "/v1beta/models/{model}:generateContent")
	if err != nil {
		t.Fatal(err)
	}
	policy := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureUsageUnknown:           {},
		FeatureUsageCacheReadUnknown:  {},
		FeatureUsageCacheWriteUnknown: {},
		FeatureUsageReasoningUnknown:  {},
	}}
	handler := NewTranscodeHandler(
		HandlerConfig{
			Mapping: Mapping{
				ClientRoute:      key,
				ClientProtocol:   ClientGemini,
				UpstreamProtocol: UpstreamMessages,
				UpstreamPath:     "/v1/messages",
				ModelMap:         ModelMap{AllowIdentity: true},
				Auth:             AuthPolicy{Mode: AuthNone},
				LossPolicy:       policy,
			},
			Upstream:               mustParseURL(t, "https://upstream.example"),
			TransformationObserver: collector.IncReasoningTransformation,
		},
		func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		},
		nil,
	)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, geminiMessagesStreamTarget,
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":64}}`)))
	counts := collector.Snapshot().ReasoningTransformations
	if counts["messages\x00prefix_binding_mismatch"] != 1 || counts["messages\x00other"] != 2 {
		t.Fatalf("transformations = %+v, want one known and two other", counts)
	}
}
