package transcode

import (
	"errors"
	"strings"
	"testing"
)

// TestChatStreamWireErrorProtocolClass is a named behavioral detector for the
// production mutation that changes chatResponsesStreamState.wireError's
// upstream protocol/status classification. The exchange must classify corrupt
// Chat wire as an UPSTREAM Chat failure at status 200, never as a Responses
// protocol failure or a local conversion error.
func TestChatStreamWireErrorProtocolClass(t *testing.T) {
	state := newChatResponsesStreamState(
		testStreamContext(),
		StrictLossPolicy(),
		ChatCapabilities{},
		"resp_1", "m", 1, nil,
	)
	err := state.wireError(errors.New("corrupt"))
	var wireErr *UpstreamWireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("wireError returned %T, want *UpstreamWireError", err)
	}
	if wireErr.Protocol != UpstreamChatCompletions {
		t.Fatalf("wireError protocol = %s, want %s", wireErr.Protocol, UpstreamChatCompletions)
	}
	if wireErr.Status != 200 {
		t.Fatalf("wireError status = %d, want 200", wireErr.Status)
	}
	if !strings.Contains(wireErr.Error(), "corrupt") {
		t.Fatalf("wireError lost the source error text: %v", wireErr)
	}
}

// TestChatStreamErrorLatchesOnSecondConvert is a named behavioral detector for
// chatResponsesStreamState.Convert's streamError latch. Once a conversion
// fails, every later Convert must propagate the same error and never emit
// events, so a corrupt stream cannot be washed out by a later good chunk.
func TestChatStreamErrorLatchesOnSecondConvert(t *testing.T) {
	state := newChatResponsesStreamState(
		testStreamContext(), StrictLossPolicy(), ChatCapabilities{},
		"resp_1", "m", 1, nil,
	)
	// A typed chunk that passes wire decode but fails in the state machine:
	// multiple choices are a structural violation at Convert time.
	bad := chatChunk(t, ChatStreamDelta{}, nil)
	bad.Choices = append(bad.Choices, ChatChoice{Index: 1, Delta: &ChatStreamDelta{}})
	_, first := state.Convert(bad)
	if first == nil {
		t.Fatal("first invalid chunk was accepted")
	}
	good := chatChunk(t, ChatStreamDelta{Content: new("ok")}, nil)
	events, second := state.Convert(good)
	if second != first {
		t.Fatalf("second Convert error = %v, want the latched error %v", second, first)
	}
	if len(events) != 0 {
		t.Fatalf("second Convert emitted %d events after a latched error", len(events))
	}
}

// TestChatStreamRepeatedTerminalRequiresEmptyDelta pins isRepeatedTerminalChunk's
// guard: a chunk carrying content after finish_reason is NOT a benign accounting
// repeat and must be rejected rather than merged.
func TestChatStreamRepeatedTerminalRequiresEmptyDelta(t *testing.T) {
	state := newChatResponsesStreamState(
		testStreamContext(), permissiveLossPolicy(), ChatCapabilities{},
		"resp_r", "m", 1, nil,
	)
	finish := chatChunk(t, ChatStreamDelta{Content: new("hi")}, new("stop"))
	if _, err := state.Convert(finish); err != nil {
		t.Fatalf("finish: %v", err)
	}
	repeat := chatChunk(t, ChatStreamDelta{Content: new("after finish")}, new("stop"))
	if _, err := state.Convert(repeat); err == nil {
		t.Fatal("content-bearing chunk after finish was accepted as an accounting repeat")
	}
}

// TestChatStreamLegacyFunctionCallWithoutContentRejected pins the branch that
// rejects a legacy function_call fragment carrying neither name nor arguments.
func TestChatStreamLegacyFunctionCallWithoutContentRejected(t *testing.T) {
	_, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(
		`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","function_call":{}},"finish_reason":null}]}`,
	)})
	if err == nil {
		t.Fatal("legacy function_call with neither name nor arguments was accepted")
	}
	if !strings.Contains(err.Error(), "neither name nor arguments") {
		t.Fatalf("legacy fragment error = %v, want the named rejection", err)
	}
}

// TestChatStreamUnstartedToolNeverClosed pins closePendingToolCalls' skip of
// unstarted tool fragments: a tool that never received an identity must be
// rejected at finish, never emitted as a completed call.
func TestChatStreamUnstartedToolNeverClosed(t *testing.T) {
	state := newChatResponsesStreamState(
		testStreamContext(), permissiveLossPolicy(), ChatCapabilities{},
		"resp_u", "m", 1, nil,
	)
	chunk := chatChunk(t, ChatStreamDelta{ToolCalls: []ChatToolCallDelta{{
		Index: new(0), Function: ChatToolCallFunction{Arguments: `{}`},
	}}}, nil)
	if _, err := state.Convert(chunk); err != nil {
		t.Fatalf("unstarted tool chunk: %v", err)
	}
	_, err := state.Convert(chatChunk(t, ChatStreamDelta{}, new("stop")))
	if err == nil {
		t.Fatal("finish accepted an unstarted tool call")
	}
}
