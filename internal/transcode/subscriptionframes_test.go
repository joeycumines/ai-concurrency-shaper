package transcode

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSubscriptionMetadataRejectsMalformedAndOutOfOrderEvents(t *testing.T) {
	for _, event := range []SSEEvent{
		{Event: "response.metadata", Data: []byte(`{"type":"response.metadata","metadata":{"x":1,"x":2}}`)},
		{Event: "response.metadata", Data: []byte(`{"type":"response.metadata","sequence_number":"bad","metadata":{}}`)},
		{Event: "response.metadata", Data: []byte(`{"type":"response.metadata","sequence_number":null,"metadata":{}}`)},
		{Event: "response.metadata", Data: []byte(`{"type":"response.metadata","metadata":"bad"}`)},
		{Event: "response.metadata", Data: []byte(`{"type":"response.other","metadata":{}}`)},
	} {
		state := &subscriptionFrameState{onMetadata: func() error { return nil }}
		if _, err := state.process(event); err == nil {
			t.Errorf("malformed event accepted: %s", event.Data)
		}
	}
	state := &subscriptionFrameState{onMetadata: func() error { return nil }}
	for _, raw := range []string{
		`{"type":"response.created","sequence_number":0}`,
		`{"type":"response.metadata","sequence_number":1,"metadata":{}}`,
	} {
		if _, err := state.process(SSEEvent{Data: []byte(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := state.process(SSEEvent{Data: []byte(`{"type":"response.completed","sequence_number":1}`)}); err == nil {
		t.Fatal("an event following metadata reused its sequence number")
	}
}

// TestSubscriptionFrameStateObservesRateLimits proves an in-band
// codex.rate_limits frame is consumed - it is transport telemetry, never a
// client-visible Responses event - while its payload reaches the observer, and
// that the error-status hook stays independent of the telemetry hook.
func TestSubscriptionFrameStateObservesRateLimits(t *testing.T) {
	raw := []byte(`{"type":"codex.rate_limits","plan_type":"plus","rate_limits":{"primary":{"used_percent":25}}}`)
	var observed [][]byte
	state := &subscriptionFrameState{onRateLimits: func(frame []byte) {
		observed = append(observed, frame)
	}}
	frame, err := state.process(SSEEvent{Event: "codex.rate_limits", Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	if len(frame.Data) != 0 {
		t.Fatalf("the telemetry frame reached the client: %q", frame.Data)
	}
	if len(observed) != 1 || string(observed[0]) != string(raw) {
		t.Fatalf("observed = %q, want the frame payload", observed)
	}

	status := 0
	state = &subscriptionFrameState{onErrorStatus: func(code int) { status = code }}
	if _, err := state.process(SSEEvent{Event: "error", Data: []byte(`{"type":"error","status":429}`)}); err != nil {
		t.Fatal(err)
	}
	if status != 429 {
		t.Fatalf("error status = %d, want 429", status)
	}
}

// TestSubscriptionFrameStateRebuildsOmittedOutput proves a terminal event whose
// output is empty, null or absent gets the completed item snapshots.
func TestSubscriptionFrameStateRebuildsOmittedOutput(t *testing.T) {
	for name, response := range map[string]string{
		"empty":  `{"id":"r","output":[]}`,
		"null":   `{"id":"r","output":null}`,
		"absent": `{"id":"r"}`,
	} {
		t.Run(name, func(t *testing.T) {
			state := &subscriptionFrameState{}
			if _, err := state.process(SSEEvent{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1"}}`)}); err != nil {
				t.Fatal(err)
			}
			frame, err := state.process(SSEEvent{Data: []byte(`{"type":"response.completed","response":` + response + `}`)})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(frame.Data), `"output":[{"id":"msg_1"}]`) {
				t.Fatalf("terminal = %s, want the recorded item", frame.Data)
			}
		})
	}
}

// TestSubscriptionFrameStateErrorShape proves a nested error reaches the event
// decoder with the upstream's own code and message and a sequence number the
// stream accepts, while a frame that is already flat or is corrupt is unchanged.
func TestSubscriptionFrameStateErrorShape(t *testing.T) {
	state := &subscriptionFrameState{}
	if _, err := state.process(SSEEvent{Data: []byte(`{"type":"response.in_progress","sequence_number":7}`)}); err != nil {
		t.Fatal(err)
	}
	frame, err := state.process(SSEEvent{Event: "error", Data: []byte(`{"type":"error","status":429,"error":{"type":"usage_limit_reached","code":null,"message":"usage limit reached"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	event, err := decodeResponsesSSEEvent(frame.Data)
	if err != nil {
		t.Fatalf("decode %s: %v", frame.Data, err)
	}
	got, ok := event.(ResponseErrorEvent)
	if !ok || got.Message != "usage limit reached" || got.Code != "usage_limit_reached" || got.SequenceNumber != 8 {
		t.Fatalf("event = %+v, want the upstream error at sequence 8", event)
	}
	for _, raw := range []string{
		`{"type":"error","sequence_number":9,"code":"x","message":"flat","param":null}`,
		`{"type":"error","error":{"message":"a","message":"b"}}`,
		`{"type":"error","status":500}`,
	} {
		frame, err := (&subscriptionFrameState{}).process(SSEEvent{Data: json.RawMessage(raw)})
		if err != nil {
			t.Fatal(err)
		}
		if string(frame.Data) != raw {
			t.Errorf("frame %s was rewritten to %s", raw, frame.Data)
		}
	}
}
