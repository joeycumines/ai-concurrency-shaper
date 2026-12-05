package transcode

import (
	"strings"
	"testing"
)

// TestTerminalRejectsOpenThinkingBlock applies the published bracket-balance
// invariant — a success terminal may only follow a state whose open brackets
// equal its closed brackets — to the Responses-to-Messages render state.
//
// An upstream that opens a reasoning summary part, streams text, then sends
// output_item.done and response.completed WITHOUT reasoning_summary_part.done
// is corrupt wire. Emitting message_stop in that state would hand the client a
// final message whose thinking block has no signature_delta/content_block_stop;
// official provider docs show such a block is accepted at assembly time but
// rejected with HTTP 400 when replayed in a tool-use turn. The exchange must
// therefore fail closed instead of reporting a successful completion.
func TestTerminalRejectsOpenThinkingBlock(t *testing.T) {
	// reasoningLifecycleState drives created -> reasoning item added -> summary
	// part added -> text delta -> text done, leaving the thinking block open.
	state := reasoningLifecycleState(t)
	if state.reasoningBlockIndex == nil {
		t.Fatal("precondition: the thinking block must be open")
	}
	// The done item deliberately omits the part.done that would close it.
	if _, err := state.Convert(ResponseOutputItemDoneEvent{
		Type:           "response.output_item.done",
		SequenceNumber: 5,
		OutputIndex:    0,
		Item: &ResponsesReasoningOutputItem{
			ID: "rs_1", Type: "reasoning", Status: ResponsesItemCompleted,
			Summary: []ResponsesReasoningSummary{{Type: "summary_text", Text: "think"}},
		},
	}); err != nil {
		t.Fatalf("item done: %v", err)
	}

	envelope := ResponseEnvelope{
		ID: "resp_1", Object: "response", CreatedAt: 1, Status: "completed", Model: "m",
		Output: []ResponsesOutputItem{
			&ResponsesReasoningOutputItem{
				ID: "rs_1", Type: "reasoning", Status: ResponsesItemCompleted,
				Summary: []ResponsesReasoningSummary{{Type: "summary_text", Text: "think"}},
			},
		},
		Usage: &ResponsesUsage{
			InputTokens: 0, OutputTokens: 0, TotalTokens: 0,
			InputTokensDetails:  &UsageInputTokensDetails{CachedTokens: 0},
			OutputTokensDetails: &UsageOutputTokensDetails{ReasoningTokens: 0},
		},
	}
	events, err := state.Convert(ResponseCompletedEvent{
		Type: "response.completed", SequenceNumber: 6, Response: envelope,
	})
	if err == nil {
		for _, event := range events {
			if event.Type == AnthropicStreamEventTypeMessageStop {
				t.Fatalf("success terminal emitted while the thinking block is open: %+v", events)
			}
		}
		t.Fatal("terminal with an open thinking block was accepted without an error")
	}
	var wireErr *UpstreamWireError
	if _, ok := asUpstreamWire(err, &wireErr); !ok {
		t.Fatalf("err = %T %v, want *UpstreamWireError", err, err)
	}
	// The shared FSM and the render gate are defense-in-depth for this trace:
	// either may detect the open reasoning bracket. The invariant is that the
	// exchange fails closed with a typed upstream wire error, never a success
	// terminal, and that rejection does not silently seal the block.
	if !strings.Contains(err.Error(), "open") {
		t.Fatalf("err = %q, want it to name the open item or block", err.Error())
	}
	if state.reasoningBlockIndex == nil {
		t.Fatal("a rejected terminal must not silently close the thinking block")
	}
}
