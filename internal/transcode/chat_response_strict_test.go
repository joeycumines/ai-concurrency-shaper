package transcode

// Regression tests: the non-streaming Chat
// response decode is presence-aware and strict — the pinned required fields
// (object, one choice, choice index 0, finish_reason, message with role
// assistant, complete tool-call identity) must be explicitly present, never
// defaulted — and every violation is corrupt upstream wire. Streaming chunks
// reject a wrong object discriminator.

import (
	"errors"
	"strings"
	"testing"
)

// chatResponseBase is a minimal valid Chat response used to build the
// negative fixtures.
const chatResponseBase = `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"}}]}`

// TestChatResponseStrictPresenceMatrix proves every presence requirement of
// the pinned Chat response contract: each malformed variant is rejected with
// an UpstreamWireError, never defaulted into a successful assistant response.
func TestChatResponseStrictPresenceMatrix(t *testing.T) {
	tests := []struct {
		name string
		body string
		// wantUnsupported marks cases that are rejected as a
		// known-but-unsupported feature (local) rather than corrupt wire.
		wantUnsupported bool
		// wantAccept marks cases that must decode successfully.
		wantAccept bool
	}{
		{
			name: "missing finish reason",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "null finish reason",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":null,"message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "empty finish reason",
			// An empty string is present but not in the supported enum: it is
			// rejected like any unknown finish_reason value — a
			// known-but-unsupported feature (local), never defaulted to
			// stop.
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"","message":{"role":"assistant","content":"x"}}]}`,
			// wantUnsupported mirrors the pinned unknown-finish_reason
			// convention (kept local).
			wantUnsupported: true,
		},
		{
			name: "user role message",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"user","content":"x"}}]}`,
		},
		{
			name: "missing message role",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"content":"x"}}]}`,
		},
		{
			name: "assistant message with tool call id",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x","tool_call_id":"t1"}}]}`,
		},
		{
			name: "choice index one",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":1,"finish_reason":"stop","message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "choice index absent",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "object absent",
			body: `{"id":"c","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "object wrong",
			body: `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "message absent",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop"}]}`,
		},
		{
			name: "tool call empty name",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"","arguments":"{}"}}]}}]}`,
		},
		{
			name: "tool call missing name",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"arguments":"{}"}}]}}]}`,
		},
		{
			name: "tool call missing arguments",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f"}}]}}]}`,
		},
		// Empty and non-object model-generated arguments are PRESERVED
		// byte-exact, never rejected as corrupt wire;
		// the exact preservation is asserted in TestToolArgumentsFidelityAcrossTargets.
		{
			name:       "tool call empty arguments preserved",
			body:       `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":""}}]}}]}`,
			wantAccept: true,
		},
		{
			name:       "tool call non-object arguments preserved",
			body:       `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"[1,2]"}}]}}]}`,
			wantAccept: true,
		},
		{
			name: "tool call missing id",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`,
		},
		{
			name: "tool call wrong type",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"bogus","function":{"name":"f","arguments":"{}"}}]}}]}`,
		},
		{
			name: "tool call missing type",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","function":{"name":"f","arguments":"{}"}}]}}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := DecodeChatResponseWithPolicy([]byte(tt.body), ChatCapabilities{}, StrictLossPolicy(), nil)
			if tt.wantAccept {
				if err != nil {
					t.Fatalf("decode = %v, want acceptance", err)
				}
				return
			}
			if tt.wantUnsupported {
				if _, ok := errors.AsType[*UnsupportedFeatureError](err); !ok {
					t.Fatalf("err = %T %v, want *UnsupportedFeatureError", err, err)
				}
				if _, ok := errors.AsType[*UpstreamWireError](err); ok {
					t.Fatal("unsupported feature must not be wrapped as corrupt wire")
				}
				return
			}
			var wireErr *UpstreamWireError
			if !errors.As(err, &wireErr) {
				t.Fatalf("err = %T %v, want *UpstreamWireError", err, err)
			}
			if wireErr.Protocol != UpstreamChatCompletions {
				t.Fatalf("protocol = %v", wireErr.Protocol)
			}
		})
	}
}

// TestChatResponseNonStreamingCounterexampleIsRejected proves the exact
// counterexample — a single choice with index zero, a user-role message, and
// no finish_reason — is rejected as corrupt upstream wire and can never
// become a successful assistant response.
func TestChatResponseNonStreamingCounterexampleIsRejected(t *testing.T) {
	body := []byte(`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"user","content":"x"}}]}`)
	_, _, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{}, StrictLossPolicy(), nil)
	var wireErr *UpstreamWireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("err = %T %v, want *UpstreamWireError", err, err)
	}
	if !strings.Contains(wireErr.Error(), "finish_reason") {
		t.Fatalf("error = %q, want the finish_reason violation", wireErr.Error())
	}
}

// TestChatResponseOfficialShapesStillDecode proves the official-shaped
// fixtures decode under the strict presence requirements: stop, length,
// content_filter, refusal, and complete tool calls.
func TestChatResponseOfficialShapesStillDecode(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "stop",
			body: chatResponseBase,
		},
		{
			name: "length",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "content filter",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"content_filter","message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "function call legacy reason",
			// The legacy finish_reason value is in the supported enum. The
			// legacy message.function_call FIELD is not part of the modeled
			// surface (tolerated and discarded on the upstream envelope), so
			// it is not used here.
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"function_call","message":{"role":"assistant","content":"x"}}]}`,
		},
		{
			name: "refusal",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x","refusal":"no"}}]}`,
		},
		{
			name: "tool calls",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}}]}}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, _, err := DecodeChatResponseWithPolicy([]byte(tt.body), ChatCapabilities{}, StrictLossPolicy(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(response.Items) != 1 {
				t.Fatalf("response = %+v", response)
			}
			// A content-bearing response has one message item; a
			// tool-call-only response has one function-call item.
			switch item := response.Items[0].(type) {
			case *CanonicalMessageItem:
				if len(item.Parts) == 0 {
					t.Fatalf("response = %+v", response)
				}
			case *CanonicalFunctionCallItem:
			default:
				t.Fatalf("item = %T", response.Items[0])
			}
		})
	}
}

// TestChatStreamChunkObjectDiscriminator proves a wrong discriminator is
// corrupt wire, a missing one is absorbed only on a frame that carries a
// chunk's content, and a frame that carries none reports what it says.
func TestChatStreamChunkObjectDiscriminator(t *testing.T) {
	good := `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`
	if chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(good)}); err != nil || chunk.MissingObject {
		t.Fatalf("good chunk: %v, missing object %v", err, chunk.MissingObject)
	}

	for _, absent := range []string{
		`{"id":"c","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`,
		`{"id":"c","object":"","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`,
		`{"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
	} {
		if chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(absent)}); err != nil || !chunk.MissingObject {
			t.Fatalf("%s: %v, missing object %v", absent, err, chunk.MissingObject)
		}
	}

	for frame, want := range map[string]string{
		`{"code":429,"message":"provider is busy"}`: "provider is busy",
		`{"detail":"model overloaded"}`:             "model overloaded",
		`{"id":"x","choices":[]}`:                   "no object, choices or usage",
	} {
		_, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(frame)})
		conversion, ok := errors.AsType[*StreamConversionError](err)
		if !ok || conversion.Provenance != ProvenanceUpstreamBodyError || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %T %v", frame, err, err)
		}
	}

	wrong := `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`
	if _, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(wrong)}); err == nil {
		t.Fatal("wrong object discriminator accepted")
	} else {
		if _, ok := errors.AsType[*UpstreamWireError](err); !ok {
			t.Fatalf("err = %T %v, want *UpstreamWireError", err, err)
		}
	}
}

// TestChatResponseDecodesMatchedStopExtension proves the choice-level
// `matched_stop` provider extension (observed in the field 2026-08-24 on the
// yolo/qwen chat gateway) decodes on the strict non-streaming surface in both
// its string and null forms, while a genuinely unknown choice field is now
// TOLERATED — streaming/non-streaming parity of the opaque-extension surface.
func TestChatResponseDecodesMatchedStopExtension(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "string",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"},"matched_stop":"<|im_end|>"}]}`,
		},
		{
			name: "null",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"},"matched_stop":null}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, _, err := DecodeChatResponseWithPolicy([]byte(tt.body), ChatCapabilities{}, StrictLossPolicy(), nil)
			if err != nil {
				t.Fatalf("matched_stop response rejected: %v", err)
			}
			if len(response.Items) != 1 {
				t.Fatalf("response = %+v", response)
			}
		})
	}

	// Contract-role note (2026-09-06): a genuinely unknown choice-level
	// field on the upstream response envelope is a provider extension and is
	// now TOLERATED (never a failure), not rejected. The modeled
	// matched_stop extension above still decodes.
	bogus := `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"},"bogus_field":1}]}`
	if _, _, err := DecodeChatResponseWithPolicy([]byte(bogus), ChatCapabilities{}, StrictLossPolicy(), nil); err != nil {
		t.Fatalf("unknown choice field tolerated decode = %v, want success", err)
	}
}

// TestChatResponseDecodesMatchedStopMessageExtension pins the defensive
// message-level mirror of the choice-level matched_stop regression
// (2026-08-24): matched_stop is observed at choice level, but the captured
// error text ("unknown field \"matched_stop\"") is level-ambiguous between
// choice and message, so the message surface mirrors Choice's opaque
// extensions (token_ids/routed_experts/stop_reason are modeled at message
// level per the shadow-mirrors-wire pattern) to keep the strict decode from failing
// if a gateway also rides matched_stop there. The strict non-streaming
// decode surface must accept matched_stop inside choices[].message in both
// string and null forms, while a genuinely unknown message field stays
// rejected. Pre-fix this surface rejected matched_stop with unknown_field.
func TestChatResponseDecodesMatchedStopMessageExtension(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "string",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x","matched_stop":"<|im_end|>"}}]}`,
		},
		{
			name: "null",
			body: `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x","matched_stop":null}}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, _, err := DecodeChatResponseWithPolicy([]byte(tt.body), ChatCapabilities{}, StrictLossPolicy(), nil)
			if err != nil {
				t.Fatalf("message-level matched_stop response rejected: %v", err)
			}
			if len(response.Items) != 1 {
				t.Fatalf("response = %+v", response)
			}
		})
	}

	// Contract-role note (2026-09-06): a genuinely unknown message-level
	// field on the upstream response envelope is a provider extension and is
	// now TOLERATED (never a failure), not rejected.
	bogus := `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x","bogus_field":1}}]}`
	if _, _, err := DecodeChatResponseWithPolicy([]byte(bogus), ChatCapabilities{}, StrictLossPolicy(), nil); err != nil {
		t.Fatalf("unknown message field tolerated decode = %v, want success", err)
	}
}

// TestChatResponseUnknownFinishReasonRefused pins the unknown-finish_reason
// refusal set on both paths: an unknown chat finish_reason on the Chat
// directions stays a keyed refusal (never absorbed, never defaulted to stop),
// non-stream and stream alike.
func TestChatResponseUnknownFinishReasonRefused(t *testing.T) {
	body := []byte(`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"frobnicate","message":{"role":"assistant","content":"x"}}]}`)
	_, _, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{}, StrictLossPolicy(), nil)
	target := &UnsupportedFeatureError{}
	if !errors.As(err, &target) {
		t.Fatalf("err = %T: %v, want keyed refusal", err, err)
	}
	state := newChatResponsesStreamState(testStreamContext(), StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	_, err = state.Convert(chatChunk(t, ChatStreamDelta{}, new("frobnicate")))
	target = &UnsupportedFeatureError{}
	if !errors.As(err, &target) {
		t.Fatalf("stream err = %T: %v, want keyed refusal", err, err)
	}
}
