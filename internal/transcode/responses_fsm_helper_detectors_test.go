package transcode

import (
	"strings"
	"testing"
)

// Narrow behavioral detectors for Responses FSM helper classes that coarse
// lifecycle tests do not isolate: class 6 (non-message item), class 8
// (delta/part kind mismatch) and class 13 (arguments after item done).

func TestResponsesFSMHelperClasses(t *testing.T) {
	fsm := newResponsesStreamFSM()
	mustValidateFSM(t, fsm, fsmCreated(0), fsmCallAdded(1, 0, "fc_1", "call_1"))

	// Class 6: a content part event targeting a function-call item.
	err := fsm.Validate(fsmTextPartAdded(2, 0, 0, "fc_1"))
	if err == nil || !strings.Contains(err.Error(), "non-message item") {
		t.Fatalf("class 6 error = %v, want non-message item rejection", err)
	}

	fsm2 := newResponsesStreamFSM()
	mustValidateFSM(t, fsm2, fsmCreated(0), fsmMessageAdded(1, 0, "m1"), fsmTextPartAdded(2, 0, 0, "m1"))
	// Class 8: a refusal delta targeting a text part.
	err = fsm2.Validate(ResponseRefusalDeltaEvent{
		Type: "response.refusal.delta", SequenceNumber: 3,
		ItemID: "m1", OutputIndex: 0, ContentIndex: 0, Delta: "no",
	})
	if err == nil || !strings.Contains(err.Error(), "targets a") {
		t.Fatalf("class 8 error = %v, want kind mismatch rejection", err)
	}

	// Class 13: arguments delta after output_item.done.
	fsm3 := newResponsesStreamFSM()
	mustValidateFSM(t, fsm3, fsmCreated(0), fsmCallAdded(1, 0, "fc_2", "call_2"))
	mustValidateFSM(t, fsm3, ResponseFunctionCallArgumentsDoneEvent{
		Type: "response.function_call_arguments.done", SequenceNumber: 2,
		ItemID: "fc_2", OutputIndex: 0, Arguments: `{}`,
	})
	mustValidateFSM(t, fsm3, ResponseOutputItemDoneEvent{
		Type: "response.output_item.done", SequenceNumber: 3, OutputIndex: 0,
		Item: &ResponsesFunctionCallOutputItem{
			ID: "fc_2", Type: "function_call", Status: ResponsesItemCompleted,
			CallID: "call_2", Name: "f", Arguments: `{}`,
		},
	})
	err = fsm3.Validate(ResponseFunctionCallArgumentsDeltaEvent{
		Type: "response.function_call_arguments.delta", SequenceNumber: 4,
		ItemID: "fc_2", OutputIndex: 0, Delta: `{"x":1}`,
	})
	if err == nil {
		t.Fatal("class 13: arguments delta after item done was accepted")
	}
}

// With several items open, the reported item is the lowest output index on
// every call, not whichever one map iteration yields.
func TestResponsesFSMFirstOpenItemIsDeterministic(t *testing.T) {
	fsm := newResponsesStreamFSM()
	mustValidateFSM(t, fsm, fsmCreated(0),
		fsmCallAdded(1, 3, "fc_d", "call_d"), fsmCallAdded(2, 1, "fc_b", "call_b"),
		fsmCallAdded(3, 0, "fc_z", "call_z"), fsmCallAdded(4, 2, "fc_a", "call_a"))
	for range 64 {
		if got := fsm.firstOpenItem(); got != "fc_z" {
			t.Fatalf("firstOpenItem = %q, want the lowest output index fc_z", got)
		}
	}
}
