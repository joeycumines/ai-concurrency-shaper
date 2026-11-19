package transcode

import (
	"testing"
)

// TestGeminiTerminalRejectsOpenItems applies the shared Responses FSM's
// validation class 14 — a success terminal may not follow an open output item —
// to the Gemini render, which the FSM relies on to enforce that class at an
// incomplete terminal. An upstream that cuts a stream before output_item.done
// must be rejected as corrupt wire rather than reported as a clean completion:
// emitting a finishReason chunk would tell the client the response ended
// normally while the open item's content was silently discarded.
func TestGeminiTerminalRejectsOpenItems(t *testing.T) {
	frames := []SSEEvent{
		oracleResponsesEvent("response.created", 0, "in_progress", "null"),
		{Event: "response.output_item.added", Data: []byte(`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_o","type":"message","status":"in_progress","role":"assistant","content":[]}}`)},
		{Event: "response.incomplete", Data: []byte(`{"type":"response.incomplete","sequence_number":2,"response":{"id":"resp_o","object":"response","created_at":1710000000,"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"error":null,"model":"m","output":[],"usage":null}}`)},
	}
	conv := oracleConverterWithCapabilities(t, oracleDirectionForName("gemini_responses"), ChatCapabilities{})
	for i, frame := range frames {
		batch, err := conv.Convert(frame)
		if err == nil {
			if batch.Terminal {
				t.Fatalf("frame %d: terminal emitted while an output item is still open", i)
			}
			continue
		}
		var wireErr *UpstreamWireError
		if _, ok := asUpstreamWire(err, &wireErr); !ok {
			t.Fatalf("frame %d: err = %T %v, want *UpstreamWireError", i, err, err)
		}
		return
	}
	t.Fatal("no terminal frame and no error: the open item was silently ignored")
}

// TestGeminiUnterminatedReasoningIsObservable records the contract ruling that
// an unterminated reasoning summary is NOT an open-item bracket defect: the
// render machine drops the reasoning under a named loss. Reasoning items
// auto-register as itemPhaseDone at their first summary event, so checking
// itemPhase alone is the correct bracket rule; tightening it to the reasoning
// phase would reject legitimate streams whose provider omitted a part.done.
func TestGeminiUnterminatedReasoningIsObservable(t *testing.T) {
	frames := []SSEEvent{
		oracleResponsesEvent("response.created", 0, "in_progress", "null"),
		{Event: "response.reasoning_summary_part.added", Data: []byte(`{"type":"response.reasoning_summary_part.added","sequence_number":1,"item_id":"rs_1","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)},
		{Event: "response.reasoning_summary_text.delta", Data: []byte(`{"type":"response.reasoning_summary_text.delta","sequence_number":2,"item_id":"rs_1","output_index":0,"summary_index":0,"delta":"think"}`)},
		oracleResponsesEvent("response.completed", 3, "completed", "null"),
	}
	conv := oracleConverterWithCapabilities(t, oracleDirectionForName("gemini_responses"), ChatCapabilities{})
	var terminal bool
	for _, frame := range frames {
		batch, err := conv.Convert(frame)
		if err != nil {
			t.Fatalf("reasoning drop must stay observable, not reject: %v", err)
		}
		terminal = terminal || batch.Terminal
	}
	if !terminal {
		t.Fatal("expected the completed terminal after a reasoning drop")
	}
	var found bool
	for _, loss := range conv.ConversionReport().Losses {
		if loss.Feature == FeatureReasoningSummary || loss.Feature == FeatureProviderReasoningText {
			found = true
		}
	}
	if !found {
		t.Fatalf("unterminated reasoning was silently dropped: %+v", conv.ConversionReport().Losses)
	}
}
