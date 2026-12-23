package transcode

import "testing"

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
