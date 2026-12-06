package transcode

import (
	"errors"
	"strings"
	"testing"
)

// A conversion failure inside a batch must surface: a swallowed error would
// report a partial batch as a successful conversion.
func TestStreamBatchConversionError(t *testing.T) {
	orphan := []ResponsesSSEEvent{ResponseTextDeltaEvent{
		Type: "response.output_text.delta", SequenceNumber: 1, ItemID: "absent", Delta: "x",
	}}
	newGemini := func() *geminiStreamClientState {
		return newGeminiStreamClientState(&ExchangeContext{}, UpstreamChatCompletions, StrictLossPolicy(), "resp_1", "m")
	}
	if _, err := convertGeminiEvents(newGemini(), orphan); err == nil {
		t.Fatal("convertGeminiEvents accepted a delta for an unknown item")
	}
	if _, err := newChatToGeminiConverter(nil, newGemini()).convertResponsesEvents(orphan); err == nil {
		t.Fatal("chatToGeminiConverter.convertResponsesEvents accepted a delta for an unknown item")
	}
	anthropic := newAnthropicResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "msg_1", "m", 1)
	if _, err := newChatToAnthropicConverter(nil, anthropic).convertResponsesEvents(orphan); err == nil {
		t.Fatal("chatToAnthropicConverter.convertResponsesEvents accepted a delta for an unknown item")
	}

	oversize := strings.Repeat("<", maxGeneratedSSEFrameBytes/6+1)
	_, err := marshalGeminiChunks([]geminiResponse{{ResponseID: oversize}})
	if _, ok := errors.AsType[*SSEBoundError](err); !ok {
		t.Fatalf("marshalGeminiChunks oversize error = %v, want SSEBoundError", err)
	}
}

// The done snapshot is reconciled by the state itself, independently of the
// lifecycle validator that runs before it.
func TestAnthropicPartDoneReconciliation(t *testing.T) {
	key := responsePartKey{ItemID: "item_1"}
	newState := func(partType string) *anthropicResponsesStreamState {
		s := newAnthropicResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "msg_1", "m", 1)
		s.addedItems[key.ItemID] = anthropicAddedItem{itemType: "message"}
		s.partBlocks[key] = 0
		s.partsSeen[key] = partType
		return s
	}
	if _, err := newState("output_text").textDone(ResponseTextDoneEvent{ItemID: "item_1", Text: "unseen"}); err == nil {
		t.Fatal("textDone accepted text that was never streamed")
	}
	if _, err := newState("refusal").refusalDone(ResponseRefusalDoneEvent{ItemID: "item_1", Refusal: "unseen"}); err == nil {
		t.Fatal("refusalDone accepted a refusal that was never streamed")
	}
}

func TestStreamFailureLatch(t *testing.T) {
	failure := errors.New("latched")
	chat := newChatResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	chat.streamError = failure
	gemini := newGeminiStreamClientState(&ExchangeContext{}, UpstreamChatCompletions, StrictLossPolicy(), "resp_1", "m")
	if _, err := newChatToGeminiConverter(chat, gemini).finalizeEOF(); !errors.Is(err, failure) {
		t.Fatalf("finalizeEOF error = %v, want the latched chat failure", err)
	}

	state := newGeminiResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	state.terminalDone = true
	turns := []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}}
	converter := newGeminiToResponsesConverter(state)
	if _, _, _, _, ok := converter.continuityTurns(turns, 0); !ok {
		t.Fatal("a completed stream recorded no continuity")
	}
	converter.streamError = failure
	if _, _, _, _, ok := converter.continuityTurns(turns, 0); ok {
		t.Fatal("a failed stream recorded continuity")
	}

	strict := newGeminiResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	if err := strict.loseThought("parts[0]"); err == nil {
		t.Fatal("loseThought dropped a thought under the strict policy")
	}
	if strict.thoughtLossNoted {
		t.Fatal("a refused thought loss was recorded as noted")
	}
}

// An unknown reasoning item registers itself, so the rejected identity is one
// that collides with an item already at the same output index.
func TestResponsesFSMReasoningIdentity(t *testing.T) {
	fsm := newResponsesStreamFSM()
	mustValidateFSM(t, fsm, fsmCreated(0), fsmMessageAdded(1, 0, "m1"))
	if err := fsm.reasoningDelta(ResponseReasoningSummaryTextDeltaEvent{ItemID: "rs_1"}); err == nil || !strings.Contains(err.Error(), "duplicate output index") {
		t.Fatalf("reasoningDelta error = %v, want duplicate output index", err)
	}
	if err := fsm.reasoningDone(ResponseReasoningSummaryPartDoneEvent{ItemID: "rs_1"}); err == nil || !strings.Contains(err.Error(), "duplicate output index") {
		t.Fatalf("reasoningDone error = %v, want duplicate output index", err)
	}
}
