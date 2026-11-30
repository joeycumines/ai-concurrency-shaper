package geminiinteractions

import "testing"

func TestInteractionsStrictRequestAndTolerantResponse(t *testing.T) {
	req, err := DecodeRequest([]byte(`{"model":"gemini-3.5-flash-lite","input":"hello","stream":true}`))
	if err != nil || req.Model != "gemini-3.5-flash-lite" {
		t.Fatalf("DecodeRequest: %+v %v", req, err)
	}
	if _, err := DecodeRequest([]byte(`{"model":"m","input":"hi","unknown_field":1}`)); err == nil {
		t.Fatal("expected strict client request decode to reject unknown_field")
	}

	resp, err := DecodeResponse([]byte(`{"id":"int_1","status":"completed","provider_extra":true,"steps":[{"type":"thought","text":"t","signature":"sig"},{"type":"model_output","text":"hi"}]}`))
	if err != nil || len(resp.Steps) != 2 {
		t.Fatalf("DecodeResponse: %+v %v", resp, err)
	}
	if _, err := DecodeResponse([]byte(`{"id":"int_1","steps":[{"type":"bogus_step"}]}`)); err == nil {
		t.Fatal("expected strict step union to reject bogus_step")
	}

	ev, err := DecodeStreamEvent([]byte(`{"event_type":"step.delta","step_index":0,"delta":{"type":"text","text":"hi"},"extra_ext":1}`))
	if err != nil || ev.EventType != "step.delta" || ev.Delta.Text != "hi" {
		t.Fatalf("DecodeStreamEvent: %+v %v", ev, err)
	}
	if _, err := DecodeStreamEvent([]byte(`{"event_type":"unknown.event"}`)); err == nil {
		t.Fatal("expected strict event_type union to reject unknown.event")
	}
}
