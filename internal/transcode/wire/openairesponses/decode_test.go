package openairesponses

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInputUnion(t *testing.T) {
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

func TestItemUnionDispatch(t *testing.T) {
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

func TestResponseMarshal(t *testing.T) {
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
