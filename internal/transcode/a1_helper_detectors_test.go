package transcode

import (
	"encoding/json"
	"testing"
)

// Narrow behavioral detectors for A1 helper functions. These observe the
// helper output directly so a production mutation of that helper cannot hide
// behind a coarse end-to-end test.

func TestA1StreamItemHelpers(t *testing.T) {
	message := &ResponsesOutputMessage{ID: "msg_1", Type: "message"}
	call := &ResponsesFunctionCallOutputItem{ID: "fc_1", Type: "function_call", CallID: "call_1"}
	reasoning := &ResponsesReasoningOutputItem{ID: "rs_1", Type: "reasoning"}

	if !(&openResponsesItem{item: message}).isMessage() {
		t.Fatal("message item not recognized")
	}
	if (&openResponsesItem{item: call}).isMessage() || (&openResponsesItem{item: reasoning}).isMessage() {
		t.Fatal("non-message item recognized as message")
	}
	for _, tc := range []struct {
		item ResponsesOutputItem
		id   string
		name string
	}{
		{message, "msg_1", "message"},
		{call, "fc_1", "function_call"},
		{reasoning, "rs_1", "reasoning"},
	} {
		if got := responsesOutputItemID(tc.item); got != tc.id {
			t.Fatalf("responsesOutputItemID = %q, want %q", got, tc.id)
		}
		if got := itemTypeName(tc.item); got != tc.name {
			t.Fatalf("itemTypeName = %q, want %q", got, tc.name)
		}
	}
	text := &ResponsesOutputText{Type: "output_text", Text: "x"}
	refusal := &ResponsesOutputRefusal{Type: "refusal", Refusal: "no"}
	if got := outputPartTypeName(text); got != "output_text" {
		t.Fatalf("outputPartTypeName = %q", got)
	}
	if got := outputPartTypeName(refusal); got != "refusal" {
		t.Fatalf("outputPartTypeName = %q", got)
	}
	streamText := &ResponsesStreamOutputTextPart{Type: "output_text", Text: "x"}
	streamRefusal := &ResponsesStreamRefusalPart{Type: "refusal", Refusal: "no"}
	if got := partTypeName(streamText); got != "output_text" {
		t.Fatalf("partTypeName = %q", got)
	}
	if got := partTypeName(streamRefusal); got != "refusal" {
		t.Fatalf("partTypeName = %q", got)
	}
}

func TestA1ChatStateHelpers(t *testing.T) {
	policy := permissiveLossPolicy()
	policy.Allowed[FeatureLogprobs] = struct{}{}
	policy.Allowed[FeatureUsageCacheReadUnknown] = struct{}{}
	state := newChatResponsesStreamState(
		testStreamContext(), policy, ChatCapabilities{},
		"resp_h", "m", 1, nil,
	)
	if state == nil || state.ctx == nil || false {
		t.Fatal("constructor left required state fields nil")
	}
	chunk := chatChunk(t, ChatStreamDelta{Content: new("x")}, nil)
	_ = chunk

	if err := state.chargeIdentity(1); err != nil {
		t.Fatalf("chargeIdentity: %v", err)
	}
	if state.totalAccumulated != 1 {
		t.Fatalf("totalAccumulated = %d, want 1", state.totalAccumulated)
	}
	if !state.isReasoningItem(&openResponsesItem{item: &ResponsesReasoningOutputItem{ID: "rs"}}) {
		t.Fatal("reasoning item not recognized")
	}
	if state.isReasoningItem(&openResponsesItem{item: &ResponsesOutputMessage{ID: "msg"}}) {
		t.Fatal("message item recognized as reasoning")
	}
	if err := state.loseLogprobsOnce(); err != nil {
		t.Fatalf("loseLogprobsOnce: %v", err)
	}
	if err := state.loseLogprobsOnce(); err != nil {
		t.Fatalf("second loseLogprobsOnce: %v", err)
	}
	count := 0
	for _, loss := range state.report.Losses {
		if loss.Feature == FeatureLogprobs {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("logprobs loss recorded %d times, want 1", count)
	}
	if err := state.loseUnknownUsageComponentsOnce(&ChatLLMUsage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}); err != nil {
		t.Fatalf("loseUnknownUsageComponentsOnce: %v", err)
	}
	if !reportHasAny(&state.report, FeatureUsageCacheReadUnknown) {
		t.Fatal("unknown usage components loss was not recorded")
	}
	_ = json.Number("") // keep encoding/json referenced for future wire assertions
}
