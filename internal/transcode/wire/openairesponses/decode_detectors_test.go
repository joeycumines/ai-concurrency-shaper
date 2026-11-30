package openairesponses

import (
	"encoding/json"
	"strings"
	"testing"
)

// A stream content part with a missing type must be rejected; the union
// decoder is the only place that enforces the strict tagged-union contract.
func TestDecodeStreamContentPartDetector(t *testing.T) {
	if _, err := decodeStreamContentPart([]byte(`{"text":"x"}`)); err == nil {
		t.Fatal("decodeStreamContentPart accepted a part without a type")
	}
	part, err := decodeStreamContentPart([]byte(`{"type":"output_text","text":"x","annotations":[]}`))
	if err != nil || part == nil {
		t.Fatalf("decodeStreamContentPart valid part = %v %v", part, err)
	}
}

// DecodeEvent must dispatch a known event to its concrete type, reject an
// unknown type, and reject an invalid event body.
func TestDecodeEventDetector(t *testing.T) {
	event, err := DecodeEvent([]byte(`{"type":"response.created","sequence_number":1,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"m","output":[],"parallel_tool_calls":false,"temperature":1,"tool_choice":"none","tools":[]}}`))
	if err != nil {
		t.Fatalf("DecodeEvent valid: %v", err)
	}
	if _, ok := event.(*CreatedEvent); !ok {
		t.Fatalf("DecodeEvent returned %T, want *CreatedEvent", event)
	}
	if _, err := DecodeEvent([]byte(`{"type":"unknown.event","sequence_number":1}`)); err == nil {
		t.Fatal("DecodeEvent accepted an unknown event type")
	}
	if _, err := DecodeEvent([]byte(`{"type":"response.created","sequence_number":-1,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"m","output":[],"parallel_tool_calls":false,"temperature":1,"tool_choice":"none","tools":[]}}`)); err == nil {
		t.Fatal("DecodeEvent accepted a negative sequence number")
	}
}

// The stream content-part union marker is the compile-time contract that
// keeps the part types inside the tagged union. Calling it directly makes a
// behavioral change in the marker observable.
func TestStreamContentPartMarkerDetector(t *testing.T) {
	var part StreamContentPart = &StreamOutputTextPart{}
	part.isStreamContentPart()
	if err := part.Validate(); err == nil {
		t.Fatal("stream output text part with no type was accepted")
	}
}

func TestInputUnionDetectors(t *testing.T) {
	var input Input
	if err := json.Unmarshal([]byte(`"hello"`), &input); err != nil || input.Text == nil || *input.Text != "hello" {
		t.Fatalf("string input = %+v, %v", input, err)
	}
	encoded, err := json.Marshal(input)
	if err != nil || string(encoded) != `"hello"` {
		t.Fatalf("string input re-encoded = %s, %v", encoded, err)
	}
	if _, err := json.Marshal(Input{}); err == nil {
		t.Fatal("an input without a selected variant was encoded")
	}
}

func TestItemUnionDispatchDetectors(t *testing.T) {
	const message = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"x","annotations":[]}]}`
	output, err := DecodeOutputItem([]byte(message))
	if _, ok := output.(*OutputMessage); err != nil || !ok {
		t.Fatalf("output message = %T, %v", output, err)
	}
	const withoutID = `{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"x","annotations":[]}]}`
	_, err = DecodeInputItem([]byte(withoutID))
	if err == nil || !strings.Contains(err.Error(), "previous output message") {
		t.Fatalf("assistant message with a status but no id = %v, want a previous output message error", err)
	}
}

func TestResponseMarshalDetector(t *testing.T) {
	var response Response
	const valid = `{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"m","output":[],"parallel_tool_calls":false,"temperature":1,"tool_choice":"none","tools":[]}`
	if err := json.Unmarshal([]byte(valid), &response); err != nil {
		t.Fatal(err)
	}
	if encoded, err := json.Marshal(response); err != nil || !strings.Contains(string(encoded), `"id":"resp_1"`) {
		t.Fatalf("response re-encoded = %s, %v", encoded, err)
	}
	if _, err := json.Marshal(Response{}); err == nil {
		t.Fatal("an invalid response was encoded")
	}
}
